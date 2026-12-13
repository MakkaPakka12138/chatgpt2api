package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/basketikun/chatgpt2api/internal/repository"
)

// 对话额度：从 conversation/init 返回的额度项里取对话类额度（reason、chat/text/gpt 等），
// 减去刷新后本地已完成的对话次数。与原 Python 版的对话补号逻辑一致。

const (
	TextQuotaReady       = "ready"
	TextQuotaUnknown     = "unknown"
	TextQuotaExhausted   = "exhausted"
	TextQuotaUnavailable = "unavailable"
)

// ErrNoTextAccount 表示有候选账号但都没有对话额度（或开启对话补号时没有任何账号）。
var ErrNoTextAccount = &ImageError{Err: errors.New("没有可用对话账号，请等待额度恢复或补充账号。"), Status: 429, Type: "rate_limit_error", Code: "insufficient_quota"}

var (
	textQuotaSkip    = regexp.MustCompile(`(?i)image|dall[-_]?e|upload|file|research|audio|tts|voice|video|sora`)
	textQuotaFeature = regexp.MustCompile(`(?i)^(?:(?:chat|text|message|conversation)(?:[-_]|s?$)|(?:chatgpt|gpt|o[1-9])(?:[-_\d]|$))`)
)

func limitNumber(value any) (float64, bool) {
	switch number := value.(type) {
	case float64:
		return number, true
	case int:
		return float64(number), true
	case int64:
		return float64(number), true
	}
	return 0, false
}

// textQuotaRemaining 返回剩余对话额度；上游没报告或已过重置时间时返回 nil（未知）。
// 同一账号的多个模型额度可能共享，取最大值，不累加。
func textQuotaRemaining(account repository.Account, now time.Time) *int {
	values, unknown := []int{}, false
	for _, limit := range account.LimitsProgress {
		feature := strings.TrimSpace(fmt.Sprint(limit["feature_name"]))
		if textQuotaSkip.MatchString(feature) || strings.ToLower(feature) != "reason" && !textQuotaFeature.MatchString(feature) {
			continue
		}
		if reset, ok := limit["reset_after"].(string); ok {
			if at, err := parseServerTimeValue(reset); err == nil && !at.After(now) {
				unknown = true
				continue
			}
		}
		number, ok := limitNumber(limit["remaining"])
		if !ok || math.IsNaN(number) || math.IsInf(number, 0) || number < 0 {
			unknown = true
			continue
		}
		values = append(values, int(number))
	}
	if len(values) == 0 {
		return nil
	}
	best := values[0]
	for _, value := range values[1:] {
		best = max(best, value)
	}
	if best == 0 && unknown {
		return nil
	}
	remaining := max(0, best-max(0, account.TextUsageTotal-account.TextUsageAtRefresh))
	return &remaining
}

func parseServerTimeValue(value string) (time.Time, error) {
	if parsed, ok := parseServerTime(value); ok {
		return parsed, nil
	}
	return time.Time{}, errors.New("invalid time")
}

// TextQuotaState 返回账号的对话额度状态：ready / unknown / exhausted / unavailable。
func TextQuotaState(account repository.Account, now time.Time) string {
	if account.Status == repository.StatusDisabled || account.Status == repository.StatusAbnormal || account.AccessToken == "" || account.QuarantinedAt != nil {
		return TextQuotaUnavailable
	}
	if account.TextBlockedUntil != nil {
		if until, err := parseServerTimeValue(*account.TextBlockedUntil); err == nil && until.After(now) {
			return TextQuotaExhausted
		}
	}
	remaining := textQuotaRemaining(account, now)
	if remaining == nil {
		return TextQuotaUnknown
	}
	if *remaining > 0 {
		return TextQuotaReady
	}
	return TextQuotaExhausted
}

// TextCapacity 是号池的对话额度概况。
type TextCapacity struct {
	ReadyAccounts     int `json:"ready_accounts"`
	UnknownAccounts   int `json:"unknown_accounts"`
	ExhaustedAccounts int `json:"exhausted_accounts"`
	KnownAccounts     int `json:"known_accounts"`
	RemainingTotal    int `json:"remaining_total"`
	// WarmingAccounts 是入池静置期内、额度可用或未知的新账号：静置结束即可接对话
	WarmingAccounts int `json:"warming_accounts"`
}

func (s *AccountService) TextCapacitySnapshot(ctx context.Context) (TextCapacity, error) {
	items, err := s.repo.Accounts(ctx)
	if err != nil {
		return TextCapacity{}, err
	}
	now, result := time.Now(), TextCapacity{}
	for _, item := range items {
		if state := TextQuotaState(item, now); (state == TextQuotaReady || state == TextQuotaUnknown) && s.accountWarming(item, now) {
			result.WarmingAccounts++
		}
		switch TextQuotaState(item, now) {
		case TextQuotaReady:
			result.ReadyAccounts++
			result.RemainingTotal += *textQuotaRemaining(item, now)
		case TextQuotaUnknown:
			result.UnknownAccounts++
		case TextQuotaExhausted:
			result.ExhaustedAccounts++
		}
	}
	result.KnownAccounts = result.ReadyAccounts + result.ExhaustedAccounts
	return result, nil
}

// MarkTextLimited 在对话额度用尽（上游 429）时暂停该账号的对话调度。
func (s *AccountService) MarkTextLimited(ctx context.Context, token string, message string, retryAfter time.Duration) {
	email := tokenEmail(token)
	if retryAfter <= 0 {
		retryAfter = time.Duration(s.proxy.config.Registration.Normalized().AccountWaitSeconds) * time.Second
	}
	until := time.Now().Add(max(time.Second, retryAfter)).UTC().Format(time.RFC3339)
	if _, err := s.repo.UpdateAccount(ctx, email, map[string]any{"text_blocked_until": until, "text_last_error": redactDiagnostic(message, 500, token)}); err == nil {
		s.accountLog(ctx, "对话额度不足，暂停该账号的对话调度", map[string]any{"token": tokenID(token), "account_email": email, "retry_after_seconds": int(retryAfter.Seconds())})
	}
}
