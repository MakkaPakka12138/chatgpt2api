package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
	chatgpt "github.com/basketikun/chatgpt2api/internal/upstream"
)

const codexClientID = "app_EMoamEEZ73f0CkXaXp7hrann"

type AccountService struct {
	repo               *repository.Repository
	proxy              *ProxyService
	refs               *ReferenceCache
	logs               *LogService
	uploadMu           sync.Mutex
	uploadReservations map[string]int
	// uploadHolds 是已选中账号、还没传完的参考图：账号 → 参考图摘要 → 持有的生成数。
	// 选号时就为要上传的参考图预留上传次数，避免几个任务同时选中同一个新号、一起把上传次数用光。
	uploadHolds map[string]map[string]int
	recoverMu   sync.Mutex
}

func NewAccountService(repo *repository.Repository, proxy *ProxyService) *AccountService {
	return &AccountService{repo: repo, proxy: proxy, refs: NewReferenceCache(), uploadReservations: map[string]int{}, uploadHolds: map[string]map[string]int{}}
}

func (s *AccountService) List(ctx context.Context, page int, pageSize int, query string, accountType string, status string) ([]repository.Account, int64, []string, error) {
	return s.repo.AccountPage(ctx, page, pageSize, query, accountType, status)
}

func (s *AccountService) Add(ctx context.Context, items []repository.Account) (int, int, int, []map[string]string, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	deduped := make(map[string]repository.Account, len(items))
	for _, item := range items {
		if err := applyTokenClaims(&item); err != nil {
			return 0, 0, 0, nil, err
		}
		current, err := s.repo.AccountByEmail(ctx, *item.Email)
		if err == nil {
			item = mergeImportedAccount(current, item)
		} else if !errors.Is(err, repository.ErrNotFound) {
			return 0, 0, 0, nil, err
		}
		if item.CreatedAt == "" {
			item.CreatedAt = now
		}
		if item.Status == "" {
			item.Status = "正常"
		}
		if item.Type == "" {
			item.Type = "free"
		}
		deduped[*item.Email] = item
	}
	items = items[:0]
	for _, item := range deduped {
		items = append(items, item)
	}
	added, skipped, err := s.repo.SaveAccounts(ctx, items)
	if err != nil {
		return 0, 0, 0, nil, err
	}
	refreshed, refreshErrors := s.Refresh(ctx, itemTokens(items))
	return added, skipped, refreshed, refreshErrors, nil
}

func (s *AccountService) Delete(ctx context.Context, tokens []string) (int64, error) {
	emails := make([]string, 0, len(tokens))
	for _, token := range tokens {
		emails = append(emails, tokenEmail(token))
	}
	removed, err := s.repo.DeleteAccounts(ctx, emails)
	if err == nil {
		s.forget(ctx, emails)
	}
	return removed, err
}

func (s *AccountService) forget(ctx context.Context, emails []string) {
	s.proxy.pool.Drop(ctx, emails)
	for _, email := range emails {
		s.refs.Invalidate(email, nil)
	}
}

// AbnormalAccounts 返回异常账号页数据：已隔离账号和号池中标为异常的账号。
// 不返回刷新 token、身份 token 和密码等凭据。
func (s *AccountService) AbnormalAccounts(ctx context.Context) ([]map[string]any, error) {
	items, err := s.repo.AbnormalAccounts(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]map[string]any, 0, len(items))
	for _, item := range items {
		source := "web"
		if item.IsCodex {
			source = "codex"
		}
		result = append(result, map[string]any{"access_token": item.AccessToken, "email": item.Email, "type": item.Type, "source_type": source, "status": item.Status, "quota": item.Quota, "created_at": item.CreatedAt, "quarantined_at": item.QuarantinedAt, "quarantine_event": item.QuarantineEvent, "quarantine_reason": item.QuarantineReason, "last_error": item.LastError, "last_refresh_at": item.LastRefreshAt})
	}
	sort.SliceStable(result, func(i, j int) bool {
		return abnormalSortKey(result[i]) > abnormalSortKey(result[j])
	})
	return result, nil
}

func abnormalSortKey(item map[string]any) string {
	if value, _ := item["quarantined_at"].(*string); value != nil {
		return *value
	}
	if value, _ := item["last_refresh_at"].(*string); value != nil {
		return *value
	}
	return ""
}

// DeleteAbnormal 明确删除仍处于异常或隔离状态的记录；已恢复的账号不受影响。
func (s *AccountService) DeleteAbnormal(ctx context.Context, tokens []string) (int64, error) {
	emails := make([]string, 0, len(tokens))
	for _, token := range tokens {
		emails = append(emails, tokenEmail(token))
	}
	removed, err := s.repo.DeleteAbnormalAccounts(ctx, emails)
	if err == nil && removed > 0 {
		current, _ := s.repo.AbnormalAccounts(ctx)
		remaining := map[string]bool{}
		for _, item := range current {
			remaining[*item.Email] = true
		}
		deleted := []string{}
		for _, email := range emails {
			if !remaining[email] {
				if _, err := s.repo.AccountByEmail(ctx, email); errors.Is(err, repository.ErrNotFound) {
					deleted = append(deleted, email)
				}
			}
		}
		s.forget(ctx, deleted)
		s.accountLog(ctx, "删除异常账号记录", map[string]any{"removed": removed})
	}
	return removed, err
}

// ErrRecoveryBusy 表示已有异常账号正在验证。
var ErrRecoveryBusy = errors.New("已有异常账号正在验证，请稍后重试")

// RecoverAbnormal 使用现有 token 刷新与远端验证逻辑恢复账号；验证期间账号保持异常，
// 不参与调度，验证通过才恢复，未通过的资料继续保留在异常列表。
func (s *AccountService) RecoverAbnormal(ctx context.Context, tokens []string) (int, []map[string]string, error) {
	if !s.recoverMu.TryLock() {
		return 0, nil, ErrRecoveryBusy
	}
	defer s.recoverMu.Unlock()
	restored, failures := 0, []map[string]string{}
	seen := map[string]bool{}
	for _, token := range tokens {
		email := tokenEmail(token)
		if seen[email] {
			continue
		}
		seen[email] = true
		account, err := s.repo.AccountByEmail(ctx, email)
		if err != nil || account.QuarantinedAt == nil && account.Status != repository.StatusAbnormal {
			failures = append(failures, map[string]string{"token": tokenID(token), "error": "账号不存在或已恢复"})
			continue
		}
		if err := s.repo.ClearQuarantine(ctx, email, map[string]any{"status": repository.StatusAbnormal}); err != nil {
			failures = append(failures, map[string]string{"token": tokenID(token), "error": err.Error()})
			continue
		}
		current, err := s.remoteInfo(ctx, account.AccessToken)
		if err == nil && current.Status != repository.StatusAbnormal && current.Status != repository.StatusDisabled {
			if latest, latestErr := s.repo.AccountByEmail(ctx, email); latestErr == nil && latest.QuarantinedAt == nil {
				restored++
				s.accountLog(ctx, "验证恢复异常账号", map[string]any{"token": tokenID(token), "account_email": email})
				continue
			}
			err = errors.New("账号仍处于自动隔离状态")
		}
		if err == nil {
			err = errors.New("账号仍不可用，已保留在异常列表")
		}
		message := redactDiagnostic(err.Error(), 500, account.AccessToken)
		// 验证前为了重新校验清掉了隔离标记；验证失败时放回原隔离时间，保留首次异常时间
		quarantinedAt := time.Now().UTC().Format(time.RFC3339)
		if account.QuarantinedAt != nil {
			quarantinedAt = *account.QuarantinedAt
		}
		s.repo.UpdateAccount(ctx, email, map[string]any{
			"last_error": message, "status": repository.StatusAbnormal, "quota": 0, "image_inflight": 0,
			"quarantined_at": quarantinedAt, "quarantine_event": "recover_abnormal_account_failed", "quarantine_reason": message,
		})
		failures = append(failures, map[string]string{"token": tokenID(token), "error": message})
	}
	return restored, failures, nil
}

func (s *AccountService) Update(ctx context.Context, token string, values map[string]any) (repository.Account, error) {
	return s.repo.UpdateAccount(ctx, tokenEmail(token), values)
}

func (s *AccountService) Summary(ctx context.Context) (map[string]int64, error) {
	result, err := s.repo.AccountSummary(ctx)
	if err != nil {
		return nil, err
	}
	return result, nil
}
func (s *AccountService) Account(ctx context.Context, token string) (repository.Account, error) {
	return s.repo.AccountByEmail(ctx, tokenEmail(token))
}

func (s *AccountService) MarkTextUsed(ctx context.Context, token string) error {
	err := s.repo.MarkTextUsed(ctx, tokenEmail(token), time.Now().UTC().Format(time.RFC3339))
	if errors.Is(err, repository.ErrNotFound) {
		return nil
	}
	return err
}

func (s *AccountService) TextTokenForModel(ctx context.Context, excluded map[string]bool, accountTypes map[string]bool, model string) (string, error) {
	var types []string
	if accountTypes != nil {
		types = make([]string, 0, len(accountTypes))
		for accountType, allowed := range accountTypes {
			if allowed {
				types = append(types, accountType)
			}
		}
	}
	emails := make([]string, 0, len(excluded))
	for token := range excluded {
		emails = append(emails, tokenEmail(token))
	}
	candidates, err := s.repo.TextCandidates(ctx, types, emails, s.sequential())
	if err != nil {
		return "", err
	}
	// 优先有对话额度的账号，其次额度未知的账号；额度用尽的账号不再调度
	now := time.Now()
	var unknown *repository.Account
	for index := range candidates {
		// 入池静置期内的新号不接对话；都在静置时返回无可用账号，请求会等待
		if s.accountWarming(candidates[index], now) {
			continue
		}
		switch TextQuotaState(candidates[index], now) {
		case TextQuotaReady:
			return s.refreshToken(ctx, candidates[index], false)
		case TextQuotaUnknown:
			if unknown == nil {
				unknown = &candidates[index]
			}
		}
	}
	if unknown != nil {
		return s.refreshToken(ctx, *unknown, false)
	}
	if len(candidates) > 0 || model == "auto" && s.proxy.config.Registration.Normalized().TextEnabled {
		return "", ErrNoTextAccount
	}
	return "", fmt.Errorf("model %q is not available to any active account", model)
}

func (s *AccountService) RefreshToken(ctx context.Context, token string, force bool) (string, error) {
	item, err := s.repo.AccountByEmail(ctx, tokenEmail(token))
	if err != nil {
		return "", err
	}
	return s.refreshToken(ctx, item, force)
}

func (s *AccountService) RefreshQuota(ctx context.Context, token string) (repository.Account, error) {
	return s.remoteInfo(ctx, token)
}

func (s *AccountService) RecordTextError(ctx context.Context, token string, err error) {
	s.recordRefreshError(ctx, token, err.Error())
}

// ImageSelection 描述一次生图选号：路线、套餐、参考图摘要（仅网页端需要上传）、
// 本次需排除的账号和优先复用的账号（均按邮箱）。
type ImageSelection struct {
	Routes    []string
	Plans     []string
	Digests   []string
	Excluded  map[string]bool
	Preferred string
}

// ImageGrant 是选中的账号；LastResort 表示这是上传余量不足以覆盖本次新参考图的最后兜底。
type ImageGrant struct {
	Token      string
	Email      string
	LastResort bool
	// releaseUploads 释放选号时为参考图预留的上传次数；生成结束时调用
	releaseUploads func()
}

// Release 释放本次选号预留的上传次数（可重复调用）。
func (g ImageGrant) Release() {
	if g.releaseUploads != nil {
		g.releaseUploads()
	}
}

func (s *AccountService) sequential() bool {
	return s.proxy.config.Account.Scheduling() == config.SchedulingSequential
}

// needsWebUpload 判断该账号处理本次请求时是否走网页端上传（Codex 直接提交图片内容）。
func needsWebUpload(account repository.Account, routes []string) bool {
	return !(account.IsCodex && slices.Contains(routes, "codex"))
}

// canUploadReferences 账号能否上传本次全部未缓存参考图：没有上传冷却，且余量未知或足够。
func (s *AccountService) canUploadReferences(account repository.Account, selection ImageSelection, now time.Time) bool {
	s.uploadMu.Lock()
	defer s.uploadMu.Unlock()
	return s.canUploadReferencesLocked(account, selection, now)
}

// canUploadReferencesLocked 判断账号还能否传完本次缺的参考图：剩余上传次数要先扣掉其他已选中、
// 还没传完的参考图；别人已预留的同一张参考图会被复用，不重复计算。调用方持有 uploadMu。
func (s *AccountService) canUploadReferencesLocked(account repository.Account, selection ImageSelection, now time.Time) bool {
	if len(selection.Digests) == 0 || !needsWebUpload(account, selection.Routes) {
		return true
	}
	email := *account.Email
	held := s.uploadHolds[email]
	own := []string{}
	for _, digest := range selection.Digests {
		if held[digest] == 0 {
			own = append(own, digest)
		}
	}
	needed := s.refs.Missing(email, own)
	if needed == 0 {
		return true
	}
	if _, blocked := uploadBlocked(account, now); blocked {
		return false
	}
	remaining := uploadRemaining(account, now)
	return remaining == nil || *remaining-s.outstandingHoldsLocked(email) >= needed
}

// outstandingHoldsLocked 是账号上已预留、还没开始上传的参考图张数（已缓存或正在上传的已从剩余次数里扣过）。
func (s *AccountService) outstandingHoldsLocked(email string) int {
	held := s.uploadHolds[email]
	if len(held) == 0 {
		return 0
	}
	digests := make([]string, 0, len(held))
	for digest := range held {
		digests = append(digests, digest)
	}
	return s.refs.Missing(email, digests)
}

// holdReferenceUploads 原子地检查并预留本次要上传的参考图；返回释放函数。
func (s *AccountService) holdReferenceUploads(account repository.Account, selection ImageSelection, now time.Time) (bool, func()) {
	if len(selection.Digests) == 0 || !needsWebUpload(account, selection.Routes) {
		return true, func() {}
	}
	email := *account.Email
	s.uploadMu.Lock()
	defer s.uploadMu.Unlock()
	if !s.canUploadReferencesLocked(account, selection, now) {
		return false, nil
	}
	digests := uniqueDigests(selection.Digests)
	held := s.uploadHolds[email]
	if held == nil {
		held = map[string]int{}
		s.uploadHolds[email] = held
	}
	for _, digest := range digests {
		held[digest]++
	}
	var once sync.Once
	return true, func() {
		once.Do(func() {
			s.uploadMu.Lock()
			defer s.uploadMu.Unlock()
			held := s.uploadHolds[email]
			for _, digest := range digests {
				if held[digest] <= 1 {
					delete(held, digest)
				} else {
					held[digest]--
				}
			}
			if len(held) == 0 {
				delete(s.uploadHolds, email)
			}
		})
	}
}

// preferredUploadQuota 低上传余量只是降低优先级，不是硬性排除。
func (s *AccountService) preferredUploadQuota(account repository.Account, selection ImageSelection, now time.Time) bool {
	if len(selection.Digests) == 0 || !needsWebUpload(account, selection.Routes) {
		return true
	}
	needed := s.refs.Missing(*account.Email, selection.Digests)
	if needed == 0 {
		return true
	}
	remaining := uploadRemaining(account, now)
	return remaining == nil || *remaining >= max(uploadSwitchThreshold, needed)
}

// canAttemptLastResort 仅在没有任何账号能覆盖本次上传时使用，且至少还剩 3 次上传。
func (s *AccountService) canAttemptLastResort(account repository.Account, selection ImageSelection, now time.Time) bool {
	if len(selection.Digests) == 0 || !needsWebUpload(account, selection.Routes) {
		return true
	}
	// 开启图片补号时不走"裁剪参考图兜底"：裁掉参考图会降低出图质量，还会和其他已选中该号的任务
	// 抢上传次数（几个任务各传几张、谁都传不全）。没有能传完整参考图的账号时回队列等补号。
	if settings := s.proxy.config.Registration.Normalized(); settings.DemandEnabled || settings.PatrolEnabled {
		return false
	}
	if _, blocked := uploadBlocked(account, now); blocked {
		return false
	}
	remaining := uploadRemaining(account, now)
	if remaining == nil {
		return false
	}
	s.uploadMu.Lock()
	available := *remaining - s.outstandingHoldsLocked(*account.Email)
	s.uploadMu.Unlock()
	return available >= lastResortMinUploads
}

// ReferenceKeepCount 返回该账号现在能使用的前几张参考图：已缓存的不消耗额度，
// 每张新图消耗一次已知余量；余量未知时全部保留。
func (s *AccountService) ReferenceKeepCount(ctx context.Context, email string, digests []string) int {
	if len(digests) == 0 {
		return 0
	}
	account, err := s.repo.AccountByEmail(ctx, email)
	if err != nil {
		return len(digests)
	}
	now := time.Now()
	remaining := uploadRemaining(account, now)
	if remaining == nil {
		return len(digests)
	}
	if _, blocked := uploadBlocked(account, now); blocked {
		return 0
	}
	covered := s.refs.Covered(email, digests)
	budget := *remaining
	uploaded := map[string]bool{}
	for index, digest := range digests {
		if covered[digest] || uploaded[digest] {
			continue
		}
		if budget <= 0 {
			return index
		}
		uploaded[digest] = true
		budget--
	}
	return len(digests)
}

// ImageToken 选一个生图账号并占用并发槽位。正常候选按“上传余量≥20 的优先账号、
// 低余量备用账号”分层；没有任何账号能覆盖本次新参考图时，才尝试余量≥3 的最后兜底。
// 选中后验证账号（网络层失败按配置指数退避重试），验证失败的诊断会保留下来，
// 避免把网络问题误报成额度耗尽。
func (s *AccountService) ImageToken(ctx context.Context, selection ImageSelection) (ImageGrant, error) {
	attempted := map[string]bool{}
	for email := range selection.Excluded {
		attempted[email] = true
	}
	failures := []map[string]any{}
	resilience := s.proxy.config.Resilience.Normalized()
	attempts := 0
	filter := strings.Join(selection.Plans, "/")
	for attempts < 20 {
		selected, lastResort, err := s.claimImageAccount(ctx, selection, attempted)
		if err != nil {
			var selectionErr *AccountSelectionError
			if errors.As(err, &selectionErr) && selectionErr.Code == "insufficient_quota" {
				if len(failures) > 0 && !onlyInvalidatedAccounts(failures) {
					return ImageGrant{}, validationSelectionError(attempts, failures)
				}
				if len(failures) > 0 {
					s.accountLog(ctx, "验证时发现的失效账号已移除，剩余账号接不了本次任务，按无可用账号处理", map[string]any{"source": "image_token", "invalidated": len(failures)})
				}
				return ImageGrant{}, noAvailableImageAccount(len(selection.Digests) > 0, filter)
			}
			return ImageGrant{}, err
		}
		email := *selected.Email
		attempts++
		attempted[email] = true
		if lastResort {
			s.logUploadLastResort(ctx, selected, selection)
		}
		started := time.Now()
		retries := 0
		var account repository.Account
		for {
			account, err = s.remoteInfo(ctx, selected.AccessToken)
			if err == nil || !resilience.Enabled || retries >= resilience.RetryAttempts || !chatgpt.IsTransportError(err) {
				break
			}
			wait := backoffDelay(retries, resilience.RetryBaseDelaySecs, resilience.RetryMaxDelaySecs)
			retries++
			log.Printf(`{"event":"image_account_validation_retry","attempt":%d,"retry":%d,"max_retries":%d,"wait_secs":%.3f}`, attempts, retries, resilience.RetryAttempts, wait.Seconds())
			select {
			case <-ctx.Done():
				s.releaseImageAccount(ctx, selected)
				return ImageGrant{}, ctx.Err()
			case <-time.After(wait):
			}
		}
		if err != nil {
			s.releaseImageAccount(ctx, selected)
			diagnostic := validationDiagnostic(err, selected.AccessToken)
			diagnostic["attempt"], diagnostic["account_email"], diagnostic["token"] = attempts, email, tokenID(selected.AccessToken)
			diagnostic["duration_ms"], diagnostic["network_retries"] = time.Since(started).Milliseconds(), retries
			failures = append(failures, diagnostic)
			s.accountLog(ctx, "生图前账号验证失败", map[string]any{"source": "image_token", "diagnostic": diagnostic})
			continue
		}
		now := time.Now()
		if account.Status == repository.StatusNormal && account.Quota > 0 && !imageBlocked(account, now) && !s.accountWarming(account, now) && (account.IsCodex || slices.Contains(selection.Routes, "web")) && (len(selection.Plans) == 0 || slices.Contains(selection.Plans, account.Type)) {
			if lastResort {
				return ImageGrant{Token: account.AccessToken, Email: email, LastResort: true}, nil
			}
			// 选中时就预留要上传的参考图次数：并发选号的其他任务看到的是扣掉预留后的余量
			if ok, release := s.holdReferenceUploads(account, selection, now); ok {
				return ImageGrant{Token: account.AccessToken, Email: email, releaseUploads: release}, nil
			}
		}
		s.releaseImageAccount(ctx, selected)
	}
	if len(failures) > 0 && !onlyInvalidatedAccounts(failures) {
		return ImageGrant{}, validationSelectionError(attempts, failures)
	}
	if candidates, err := s.repo.ImageCandidates(ctx, selection.Routes, selection.Plans, sortedEmails(attempted), false); err == nil {
		now := time.Now()
		for _, candidate := range candidates {
			if !imageBlocked(candidate, now) && !s.accountWarming(candidate, now) && s.canUploadReferences(candidate, selection, now) {
				return ImageGrant{}, selectionExhausted(attempts)
			}
		}
	}
	return ImageGrant{}, noAvailableImageAccount(len(selection.Digests) > 0, filter)
}

// claimImageAccount 等待并占用一个候选账号；返回 insufficient_quota 选择错误表示没有候选。
func (s *AccountService) claimImageAccount(ctx context.Context, selection ImageSelection, attempted map[string]bool) (repository.Account, bool, error) {
	for {
		concurrency := max(1, s.proxy.config.Image.AccountConcurrency)
		candidates, err := s.repo.ImageCandidates(ctx, selection.Routes, selection.Plans, sortedEmails(attempted), s.sequential())
		if err != nil {
			return repository.Account{}, false, err
		}
		now := time.Now()
		ready, lastResort := []repository.Account{}, []repository.Account{}
		for _, candidate := range candidates {
			// 生图被上游限流的账号即使缓存了参考图也不再派单，暂停期过后自动恢复；入池静置期内的新号也不派单
			if imageBlocked(candidate, now) || s.accountWarming(candidate, now) {
				continue
			}
			if s.canUploadReferences(candidate, selection, now) {
				ready = append(ready, candidate)
			} else if s.canAttemptLastResort(candidate, selection, now) {
				lastResort = append(lastResort, candidate)
			}
		}
		if len(ready) > 0 {
			primary, fallback := []repository.Account{}, []repository.Account{}
			for _, candidate := range ready {
				if candidate.ImageInflight >= concurrency {
					continue
				}
				if s.preferredUploadQuota(candidate, selection, now) {
					primary = append(primary, candidate)
				} else {
					fallback = append(fallback, candidate)
				}
			}
			for _, tier := range [][]repository.Account{primary, fallback} {
				for _, candidate := range s.orderTier(tier, selection) {
					if account, ok := s.tryClaim(ctx, candidate, selection, concurrency); ok {
						return account, false, nil
					}
				}
			}
		} else {
			if len(lastResort) == 0 {
				return repository.Account{}, false, noAvailableImageAccount(len(selection.Digests) > 0, strings.Join(selection.Plans, "/"))
			}
			ordered := []repository.Account{}
			for _, candidate := range lastResort {
				if candidate.ImageInflight >= concurrency {
					continue
				}
				if *candidate.Email == selection.Preferred {
					ordered = append([]repository.Account{candidate}, ordered...)
				} else {
					ordered = append(ordered, candidate)
				}
			}
			for _, candidate := range ordered {
				if account, ok := s.tryClaim(ctx, candidate, selection, concurrency); ok {
					return account, true, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return repository.Account{}, false, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// orderTier 在同一额度层内排序：优先复用的账号在前；轮询模式下已缓存全部参考图的账号在前。
// 顺序模式保持存储顺序。
func (s *AccountService) orderTier(tier []repository.Account, selection ImageSelection) []repository.Account {
	preferred, cached, rest := []repository.Account{}, []repository.Account{}, []repository.Account{}
	for _, candidate := range tier {
		switch {
		case selection.Preferred != "" && *candidate.Email == selection.Preferred:
			preferred = append(preferred, candidate)
		case len(selection.Digests) > 0 && !s.sequential() && s.refs.Missing(*candidate.Email, selection.Digests) == 0:
			cached = append(cached, candidate)
		default:
			rest = append(rest, candidate)
		}
	}
	return append(append(preferred, cached...), rest...)
}

func (s *AccountService) tryClaim(ctx context.Context, candidate repository.Account, selection ImageSelection, concurrency int) (repository.Account, bool) {
	if !s.proxy.pool.Reserve(ctx, candidate) {
		return repository.Account{}, false
	}
	account, ok, err := s.repo.ClaimImageAccount(ctx, candidate.ID, selection.Routes, selection.Plans, concurrency)
	if err != nil || !ok {
		s.proxy.pool.Release(*candidate.Email)
		return repository.Account{}, false
	}
	return account, true
}

func (s *AccountService) releaseImageAccount(ctx context.Context, account repository.Account) {
	s.repo.ReleaseImageAccountByID(ctx, account.ID)
	s.proxy.pool.Release(*account.Email)
}

func (s *AccountService) logUploadLastResort(ctx context.Context, account repository.Account, selection ImageSelection) {
	detail := map[string]any{"source": "image_token", "token": tokenID(account.AccessToken), "account_email": *account.Email, "upload_remaining": uploadRemaining(account, time.Now()), "missing_uploads": s.refs.Missing(*account.Email, selection.Digests), "reference_count": len(selection.Digests)}
	log.Printf(`{"event":"image_account_upload_last_resort","missing_uploads":%v,"reference_count":%d}`, detail["missing_uploads"], len(selection.Digests))
	s.accountLog(ctx, "低上传额度账号最后兜底", detail)
}

func (s *AccountService) ReleaseImageToken(ctx context.Context, token string, success bool) {
	email := tokenEmail(token)
	s.repo.ReleaseImageAccount(ctx, email, success, time.Now().UTC().Format(time.RFC3339))
	s.proxy.pool.Release(email)
}

// backoffDelay 指数退避：base × 2^retry，不超过 maxDelay。
func backoffDelay(retry int, base float64, maxDelay float64) time.Duration {
	delay := base * math.Pow(2, float64(retry))
	if delay > maxDelay {
		delay = maxDelay
	}
	return time.Duration(delay * float64(time.Second))
}

// ReserveUpload 原子地预占一次已知上传额度，避免并发任务同时花掉最后一次额度。
// 上传冷却中或已知余量为 0 时返回上传上限错误；余量未知时不预占。
func (s *AccountService) ReserveUpload(ctx context.Context, email string) (bool, error) {
	account, err := s.repo.AccountByEmail(ctx, email)
	if err != nil {
		return false, nil
	}
	now := time.Now()
	blockedUntil, blocked := uploadBlocked(account, now)
	remaining := uploadRemaining(account, now)
	if blocked || remaining != nil && *remaining == 0 {
		until := blockedUntil
		if !blocked {
			if reset, ok := parseAccountTime(account.UploadResetAt); ok {
				until = reset
			} else {
				until = now.Add(time.Hour)
			}
		}
		return false, &chatgpt.UploadLimitError{Message: "该账号文件上传额度已耗尽", RetryAfter: max(1, int(time.Until(until).Seconds()))}
	}
	if remaining == nil {
		return false, nil
	}
	reserved, err := s.repo.ReserveUpload(ctx, email)
	if err != nil || !reserved {
		return false, err
	}
	s.uploadMu.Lock()
	s.uploadReservations[email]++
	s.uploadMu.Unlock()
	return true, nil
}

// FinishUpload 结束预占；没有实际创建文件时归还额度（上传冷却中不归还）。
func (s *AccountService) FinishUpload(ctx context.Context, email string, reserved bool, consumed bool) {
	if !reserved {
		return
	}
	s.uploadMu.Lock()
	if s.uploadReservations[email] <= 1 {
		delete(s.uploadReservations, email)
	} else {
		s.uploadReservations[email]--
	}
	s.uploadMu.Unlock()
	if consumed {
		return
	}
	if account, err := s.repo.AccountByEmail(ctx, email); err == nil {
		if _, blocked := uploadBlocked(account, time.Now()); !blocked {
			s.repo.RestoreUpload(ctx, email)
		}
	}
}

// MarkUploadLimited 设置独立的上传冷却，不禁用账号也不清空生图额度。
func (s *AccountService) MarkUploadLimited(ctx context.Context, email string, message string, retryAfter int) {
	until := time.Now().Add(time.Duration(max(1, retryAfter)) * time.Second).UTC().Format(time.RFC3339)
	if len(message) > 500 {
		message = message[:500]
	}
	s.repo.UpdateAccount(ctx, email, map[string]any{"upload_remaining": 0, "upload_reset_at": until, "upload_blocked_until": until, "upload_last_error": message})
}

func (s *AccountService) uploadReserved(email string) int {
	s.uploadMu.Lock()
	defer s.uploadMu.Unlock()
	return s.uploadReservations[email]
}

// ImageCapacity 是当前可生图账号的容量汇总。
type ImageCapacity struct {
	EligibleAccounts int `json:"eligible_accounts"`
	ReadyAccounts    int `json:"ready_accounts"`
	RemainingTotal   int `json:"remaining_total"`
	Inflight         int `json:"inflight"`
	FreeSlots        int `json:"free_slots"`
}

// ImageCapacitySnapshot 统计能处理本次参考图的可用账号。requireUpload 且没有具体参考图时，
// 按能上传 4 张新参考图估算（空闲储备）；ready 表示剩余额度不少于 minQuota。
func (s *AccountService) ImageCapacitySnapshot(ctx context.Context, routes []string, plans []string, digests []string, minQuota int, requireUpload bool) (ImageCapacity, error) {
	if len(routes) == 0 {
		routes = []string{"web"}
	}
	candidates, err := s.repo.ImageCandidates(ctx, routes, plans, nil, false)
	if err != nil {
		return ImageCapacity{}, err
	}
	now := time.Now()
	concurrency := max(1, s.proxy.config.Image.AccountConcurrency)
	selection := ImageSelection{Routes: routes, Plans: plans, Digests: digests}
	result := ImageCapacity{}
	for _, account := range candidates {
		// 生图限流中、入池静置期内的账号不算当前可用容量，派单据此等待
		if imageBlocked(account, now) || s.accountWarming(account, now) {
			continue
		}
		if requireUpload && len(digests) == 0 && needsWebUpload(account, routes) {
			if _, blocked := uploadBlocked(account, now); blocked {
				continue
			}
			if remaining := uploadRemaining(account, now); remaining != nil && *remaining < 4 {
				continue
			}
		}
		if !s.canUploadReferences(account, selection, now) {
			continue
		}
		result.EligibleAccounts++
		if account.Quota >= minQuota {
			result.ReadyAccounts++
		}
		result.RemainingTotal += account.Quota
		result.Inflight += account.ImageInflight
		result.FreeSlots += max(0, min(account.Quota, concurrency)-account.ImageInflight)
	}
	return result, nil
}

// AccountByRegistration 找到托管注册导入的账号。
func (s *AccountService) AccountByRegistration(ctx context.Context, requestID string) (repository.Account, error) {
	return s.repo.AccountByRegistration(ctx, requestID)
}

// References 返回账号级参考图上传缓存。
func (s *AccountService) References() *ReferenceCache { return s.refs }

// SetLogs 接入账号类日志（隔离、验证失败、最后兜底）。
func (s *AccountService) SetLogs(logs *LogService) { s.logs = logs }

// accountLog 写入账号维护类日志。与调用日志共用日志表，因此补齐日志页需要的
// 状态、阶段、事件等字段。
func (s *AccountService) accountLog(ctx context.Context, summary string, detail map[string]any) {
	if s.logs == nil {
		return
	}
	status := "success"
	if strings.Contains(summary, "失败") || strings.Contains(summary, "隔离") {
		status = "failed"
	}
	stamp := logStamp(time.Now())
	detail["type"], detail["key_name"], detail["endpoint"], detail["status"], detail["stage"] = "account", "系统", "账号维护", status, summary
	detail["started_at"], detail["updated_at"], detail["duration_ms"], detail["events"] = stamp, stamp, int64(0), []map[string]any{{"time": stamp, "elapsed_ms": int64(0), "message": summary}}
	s.logs.Create(context.WithoutCancel(ctx), summary, detail)
}

func (s *AccountService) Refresh(ctx context.Context, tokens []string) (int, []map[string]string) {
	refreshed, failures := 0, []map[string]string{}
	var mu sync.Mutex
	var wait sync.WaitGroup
	slots := make(chan struct{}, 8)
	for _, token := range tokens {
		slots <- struct{}{}
		wait.Add(1)
		go func(token string) {
			defer wait.Done()
			defer func() { <-slots }()
			item, err := s.remoteInfo(ctx, token)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failures = append(failures, map[string]string{"token": tokenID(token), "error": err.Error()})
			} else if item.AccessToken != "" {
				refreshed++
			}
		}(token)
	}
	wait.Wait()
	return refreshed, failures
}

func (s *AccountService) RefreshAll(ctx context.Context) (int, []map[string]string, error) {
	items, err := s.repo.Accounts(ctx)
	if err != nil {
		return 0, nil, err
	}
	refreshed, failures := s.Refresh(ctx, itemTokens(items))
	return refreshed, failures, nil
}

func (s *AccountService) RefreshScheduled(ctx context.Context) error {
	items, err := s.repo.Accounts(ctx)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	checks, keepalive, expiring := []string{}, []repository.Account{}, map[string]bool{}
	for _, item := range items {
		if item.Status == "正常" || item.Status == "限流" {
			checks = append(checks, item.AccessToken)
			if tokenNeedsRefresh(item.AccessToken) && item.RefreshToken != "" {
				expiring[item.AccessToken] = true
			}
		}
		if item.RefreshToken != "" && item.Status != "禁用" && refreshKeepaliveDue(item, now) {
			keepalive = append(keepalive, item)
		}
	}
	if len(checks) > 0 {
		s.Refresh(ctx, checks)
	}
	sort.Slice(keepalive, func(i int, j int) bool {
		return refreshKeepaliveAnchor(keepalive[i]).Before(refreshKeepaliveAnchor(keepalive[j]))
	})
	count := 0
	for _, item := range keepalive {
		if count == 3 {
			break
		}
		if expiring[item.AccessToken] {
			continue
		}
		s.refreshToken(ctx, item, true)
		count++
	}
	return nil
}

func (s *AccountService) refreshToken(ctx context.Context, item repository.Account, force bool) (string, error) {
	current, err := s.repo.AccountByEmail(ctx, *item.Email)
	if err != nil {
		return item.AccessToken, nil
	}
	item = current
	claims := tokenClaims(item.AccessToken)
	expiry, _ := claims["exp"].(float64)
	if item.RefreshToken == "" || !force && (expiry == 0 || time.Until(time.Unix(int64(expiry), 0)) > 24*time.Hour) {
		return item.AccessToken, nil
	}
	clientID, _ := claims["client_id"].(string)
	if clientID == "" {
		s.recordRefreshError(ctx, item.AccessToken, "refresh token failed: missing client_id")
		return item.AccessToken, nil
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {item.RefreshToken}, "client_id": {clientID}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, openAIAuthBase+"/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", openAIUserAgent)
	response, err := s.proxy.Client(s.proxy.AccountProxy(item), false, false).Do(req)
	if err != nil {
		s.recordRefreshError(ctx, item.AccessToken, err.Error())
		return item.AccessToken, nil
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		s.recordRefreshError(ctx, item.AccessToken, err.Error())
		return item.AccessToken, nil
	}
	result := map[string]any{}
	json.Unmarshal(body, &result)
	newToken, _ := result["access_token"].(string)
	if response.StatusCode != http.StatusOK || newToken == "" {
		detail, _ := result["error_description"].(string)
		if detail == "" {
			detail, _ = result["error"].(string)
		}
		if detail == "" {
			detail, _ = result["message"].(string)
		}
		if detail == "" {
			detail = string(body)
		}
		if len(detail) > 300 {
			detail = detail[:300]
		}
		s.recordRefreshError(ctx, item.AccessToken, fmt.Sprintf("oauth_refresh_http_%d: %s", response.StatusCode, detail))
		return item.AccessToken, nil
	}
	updated := item
	updated.AccessToken = newToken
	if value, _ := result["refresh_token"].(string); value != "" {
		updated.RefreshToken = value
	}
	if value, _ := result["id_token"].(string); value != "" {
		updated.IDToken = value
	}
	updated.LastRefreshAt = stringPointer(time.Now().UTC().Format(time.RFC3339))
	updated.LastError = nil
	if _, err := s.repo.ReplaceAccountToken(ctx, *item.Email, updated); err != nil {
		s.recordRefreshError(ctx, item.AccessToken, err.Error())
		return item.AccessToken, err
	}
	return newToken, nil
}

func (s *AccountService) remoteInfo(ctx context.Context, token string) (repository.Account, error) {
	email := tokenEmail(token)
	item, err := s.repo.AccountByEmail(ctx, email)
	if err != nil {
		return repository.Account{}, err
	}
	active, _ := s.refreshToken(ctx, item, false)
	item, err = s.repo.AccountByEmail(ctx, email)
	if err != nil {
		return repository.Account{}, err
	}
	usageAtRefresh := item.TextUsageTotal
	limits, err := chatgpt.NewOpenAIBackendAPI(active, s.proxy.AccountProxy(item), s.proxy, s.proxy.config).WithAccountID(item.AccountID).Limits(ctx)
	if err != nil && invalidTokenError(err) {
		refreshed, _ := s.refreshToken(ctx, item, true)
		if refreshed != active {
			item, err = s.repo.AccountByEmail(ctx, email)
			if err != nil {
				return repository.Account{}, err
			}
			limits, err = chatgpt.NewOpenAIBackendAPI(refreshed, s.proxy.AccountProxy(item), s.proxy, s.proxy.config).WithAccountID(item.AccountID).Limits(ctx)
			active = refreshed
		}
	}
	if err != nil {
		if invalidTokenError(err) {
			s.recordRefreshError(ctx, active, err.Error())
			s.RemoveInvalid(ctx, active, "remote_info", err.Error())
		}
		return repository.Account{}, err
	}
	remaining := limits.ImageRemaining
	item.Quota, item.Remaining, item.ResetAfter = remaining, remaining, stringPointer(limits.ImageResetAfter)
	if remaining == 0 {
		item.Status = "限流"
	} else {
		item.Status = "正常"
	}
	item.LastError = nil
	values := map[string]any{"quota": item.Quota, "remaining": item.Remaining, "reset_after": item.ResetAfter, "status": item.Status, "last_error": nil, "upload_remaining": nil, "upload_reset_at": limits.UploadResetAt}
	// 额度以上游为准；刷新期间完成的对话仍按本地次数扣减，避免被远程结果覆盖
	values["text_usage_at_refresh"] = usageAtRefresh
	// map 更新不会经过 GORM 的 JSON 序列化器，先编码再写入
	if encoded, err := json.Marshal(limits.Items); err == nil && limits.Items != nil {
		values["limits_progress"] = string(encoded)
	}
	// 已知上传余量要扣除仍在进行中的预占，避免刷新把正在用掉的额度加回来。
	if limits.UploadRemaining != nil {
		values["upload_remaining"] = max(0, *limits.UploadRemaining-s.uploadReserved(email))
	}
	return s.repo.UpdateAccount(ctx, email, values)
}

func itemTokens(items []repository.Account) []string {
	result := make([]string, 0, len(items))
	for _, item := range items {
		result = append(result, item.AccessToken)
	}
	return result
}
func tokenClaims(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return map[string]any{}
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return map[string]any{}
	}
	result := map[string]any{}
	json.Unmarshal(data, &result)
	return result
}
func tokenEmail(token string) string {
	profile, _ := tokenClaims(token)["https://api.openai.com/profile"].(map[string]any)
	email, _ := profile["email"].(string)
	return email
}
func tokenID(token string) string {
	if len(token) < 12 {
		return "token"
	}
	return token[:6] + "..." + token[len(token)-4:]
}
func stringPointer(value string) *string { return &value }

func (s *AccountService) recordRefreshError(ctx context.Context, token string, message string) {
	s.repo.UpdateAccount(ctx, tokenEmail(token), map[string]any{"last_error": message})
}

// RemoveInvalid 处理登录失效的账号。开启“自动移除异常账号”时不再直接删除，而是移出
// 调度池保存到异常列表（保留凭据，可验证恢复）；未开启时标为异常留在号池。
func (s *AccountService) RemoveInvalid(ctx context.Context, token string, event string, reason string) {
	email := tokenEmail(token)
	reason = redactDiagnostic(reason, 500, token)
	if s.proxy.config.Account.AutoRemoveInvalid {
		if moved, _ := s.repo.QuarantineAccount(ctx, email, event, reason, time.Now().UTC().Format(time.RFC3339)); moved {
			s.proxy.pool.Release(email)
			s.accountLog(ctx, "异常账号移入隔离列表", map[string]any{"source": event, "token": tokenID(token), "account_email": email})
		}
		return
	}
	values := map[string]any{"status": "异常", "quota": 0}
	if reason != "" {
		values["last_error"] = reason
	}
	s.repo.UpdateAccount(ctx, email, values)
}

func invalidTokenError(err error) bool {
	if err == nil {
		return false
	}
	var upstreamError *chatgpt.UpstreamHTTPError
	return errors.Is(err, chatgpt.ErrTokenInvalidated) || errors.As(err, &upstreamError) && upstreamError.StatusCode == http.StatusUnauthorized
}

func tokenNeedsRefresh(token string) bool {
	expiry, _ := tokenClaims(token)["exp"].(float64)
	return expiry > 0 && time.Until(time.Unix(int64(expiry), 0)) <= 24*time.Hour
}

func refreshKeepaliveAnchor(item repository.Account) time.Time {
	if item.LastRefreshAt != nil {
		if parsed, err := accountTime(*item.LastRefreshAt); err == nil {
			return parsed
		}
	}
	issued, _ := tokenClaims(item.AccessToken)["iat"].(float64)
	if issued > 0 {
		return time.Unix(int64(issued), 0)
	}
	if parsed, err := accountTime(item.CreatedAt); err == nil {
		return parsed
	}
	return time.Time{}
}

func accountTime(value string) (time.Time, error) {
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return parsed, nil
	}
	return time.Parse("2006-01-02 15:04:05", value)
}

func refreshKeepaliveDue(item repository.Account, now time.Time) bool {
	anchor := refreshKeepaliveAnchor(item)
	return anchor.IsZero() || !anchor.Add(3*24*time.Hour).After(now)
}

func mergeImportedAccount(current repository.Account, incoming repository.Account) repository.Account {
	if incoming.RefreshToken == "" {
		incoming.RefreshToken = current.RefreshToken
	}
	if incoming.IDToken == "" {
		incoming.IDToken = current.IDToken
	}
	if incoming.Email == nil {
		incoming.Email = current.Email
	}
	if incoming.UserID == nil {
		incoming.UserID = current.UserID
	}
	if incoming.AccountID == "" {
		incoming.AccountID = current.AccountID
	}
	if incoming.Type == "" {
		incoming.Type = current.Type
	}
	if incoming.Status == "" {
		incoming.Status = current.Status
	}
	if incoming.Quota == 0 {
		incoming.Quota = current.Quota
	}
	if incoming.Proxy == "" {
		incoming.Proxy = current.Proxy
	}
	if incoming.Remaining == 0 {
		incoming.Remaining = current.Remaining
	}
	if incoming.ResetAfter == nil {
		incoming.ResetAfter = current.ResetAfter
	}
	if incoming.Success == 0 {
		incoming.Success = current.Success
	}
	if incoming.Fail == 0 {
		incoming.Fail = current.Fail
	}
	if incoming.LastUsedAt == nil {
		incoming.LastUsedAt = current.LastUsedAt
	}
	if incoming.LastRefreshAt == nil {
		incoming.LastRefreshAt = current.LastRefreshAt
	}
	if incoming.LastError == nil {
		incoming.LastError = current.LastError
	}
	if incoming.ImageInflight == 0 {
		incoming.ImageInflight = current.ImageInflight
	}
	if incoming.CreatedAt == "" {
		incoming.CreatedAt = current.CreatedAt
	}
	if incoming.UploadRemaining == nil {
		incoming.UploadRemaining, incoming.UploadResetAt = current.UploadRemaining, current.UploadResetAt
	}
	if incoming.UploadBlockedUntil == nil {
		incoming.UploadBlockedUntil, incoming.UploadLastError = current.UploadBlockedUntil, current.UploadLastError
	}
	if incoming.RegistrationRequestID == nil {
		incoming.RegistrationRequestID = current.RegistrationRequestID
	}
	if incoming.LimitsProgress == nil {
		incoming.LimitsProgress = current.LimitsProgress
	}
	if incoming.TextUsageTotal == 0 {
		incoming.TextUsageTotal, incoming.TextUsageAtRefresh = current.TextUsageTotal, current.TextUsageAtRefresh
	}
	if incoming.TextBlockedUntil == nil {
		incoming.TextBlockedUntil, incoming.TextLastError = current.TextBlockedUntil, current.TextLastError
	}
	// 重新导入隔离账号时放回号池（隔离字段保持为空），随后的刷新会验证状态。
	incoming.ID = current.ID
	return incoming
}

func applyTokenClaims(item *repository.Account) error {
	parts := strings.Split(item.AccessToken, ".")
	if len(parts) != 3 {
		return errors.New("access_token 声明格式不正确")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return err
	}
	var claims map[string]any
	if json.Unmarshal(payload, &claims) != nil {
		return errors.New("access_token 声明解析失败")
	}
	item.IsCodex = claims["client_id"] == codexClientID
	auth, ok := claims["https://api.openai.com/auth"].(map[string]any)
	if !ok {
		return errors.New("access_token 缺少账号声明")
	}
	plan, _ := auth["chatgpt_plan_type"].(string)
	if plan == "" {
		plan = "free"
	}
	item.Type = strings.ToLower(plan)
	if auth != nil {
		if value, ok := auth["chatgpt_user_id"].(string); ok {
			item.UserID = &value
		}
		if value, ok := auth["chatgpt_account_id"].(string); ok {
			item.AccountID = value
		}
	}
	if profile, ok := claims["https://api.openai.com/profile"].(map[string]any); ok {
		if value, ok := profile["email"].(string); ok {
			item.Email = &value
		}
	}
	if item.Email == nil {
		return errors.New("access_token 缺少邮箱声明")
	}
	return nil
}
