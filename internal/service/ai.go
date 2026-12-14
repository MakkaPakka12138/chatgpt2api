package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/protocol"
	"github.com/basketikun/chatgpt2api/internal/repository"
	chatgpt "github.com/basketikun/chatgpt2api/internal/upstream"
	"github.com/disintegration/imaging"
)

type AIService struct {
	accounts *AccountService
	catalog  *CatalogService
	images   *ImageService
	logs     *LogService
	proxy    *ProxyService
	config   *config.Config
	cacheMu  sync.Mutex
	cache    map[string]cachedProtocol
	cleanup  *ReferenceCleanup
	supply   *AccountSupplyService
}

// SetCleanup 接入参考图会话的延迟清理队列。
func (s *AIService) SetCleanup(cleanup *ReferenceCleanup) { s.cleanup = cleanup }

// SetSupply 接入账号储备，等待对话账号时唤醒补号。
func (s *AIService) SetSupply(supply *AccountSupplyService) { s.supply = supply }

type cachedProtocol struct {
	Value     json.RawMessage
	ExpiresAt time.Time
}

type ImageRequest struct {
	Prompt         string
	Model          string
	Count          int
	Size           string
	Quality        string
	ResponseFormat string
	BaseURL        string
	Stream         bool
	HistoryID      *int64
	TurnID         *int64
	Images         [][]byte
	ImageNames     []string
	ImageMIMEs     []string
	Masks          [][]byte
	MaskNames      []string
	MaskMIMEs      []string
	// AllowPartial：n > 1 时部分张数失败也返回已生成的图片（同时返回错误）。
	// 额度已经消耗，丢弃已出的图只会让调用方重复生成；同步接口保持全部成功才返回。
	AllowPartial bool
}
type ImageResult struct {
	B64           string
	URL           string
	RevisedPrompt string
}
type ImageError struct {
	Err            error
	Status         int
	Type           string
	Code           string
	Param          any
	ConversationID string
	AccountEmail   string
	// Selection 是选号诊断，只写入管理员日志，不出现在公开 API 响应中
	Selection map[string]any
}

func (e *ImageError) Error() string { return e.Err.Error() }

func NewAIService(accounts *AccountService, catalog *CatalogService, images *ImageService, logs *LogService, proxy *ProxyService, config *config.Config) *AIService {
	return &AIService{accounts: accounts, catalog: catalog, images: images, logs: logs, proxy: proxy, config: config, cache: map[string]cachedProtocol{}}
}

func (s *AIService) Text(ctx context.Context, modelName string, messages []map[string]any, effort string, search bool, delta func(string) error, callLog *CallLog) (string, error) {
	if modelName == "" {
		modelName = s.config.DefaultModel
	}
	callLog.Update(map[string]any{"model": modelName})
	backendModel := modelName
	if search {
		backendModel = s.config.DefaultModel
	}
	output := strings.Builder{}
	var err error
	accountTypes := map[string]bool(nil)
	if backendModel != "auto" {
		accountTypes, err = s.catalog.AccountTypesForModel(ctx, backendModel)
		if err != nil {
			return "", err
		}
	}
	if plans := callLog.identity.Plans; len(plans) > 0 {
		allowed := map[string]bool{}
		for _, plan := range plans {
			allowed[plan] = accountTypes == nil || accountTypes[plan]
		}
		accountTypes = allowed
	}
	attempted, conversationID, email := map[string]bool{}, "", ""
	trace := NewNetworkTrace()
	callLog.Update(map[string]any{"request_id": trace.RequestID})
	networkRetryUsed, nextToken := false, ""
	for {
		token := nextToken
		nextToken = ""
		if token == "" {
			selected, tokenErr := s.textTokenWithWait(ctx, attempted, accountTypes, backendModel, callLog)
			if tokenErr != nil {
				err = tokenErr
				break
			}
			token = selected
		}
		attempted[token] = true
		account, accountErr := s.accounts.Account(ctx, token)
		if accountErr != nil {
			err = accountErr
			break
		}
		email = ""
		if account.Email != nil {
			email = *account.Email
		}
		callLog.Update(map[string]any{"account_email": email})
		callLog.Add("已选择上游账号", map[string]any{"account_email": email})
		attempt := trace.StartAttempt(token)
		proxyAddress, proxySource, poolID := s.proxy.AccountRoute(account)
		attempt.Set(map[string]any{"account_email": email, "proxy": proxyAddress, "proxy_source": proxySource, "proxy_pool_id": poolID, "tls_verify": true, "stage": "client_setup"})
		client := chatgpt.NewOpenAIBackendAPI(token, s.proxy.AccountProxy(account), s.proxy, s.config).WithAccountID(account.AccountID).WithTracer(attempt)
		emitted := false
		started := time.Now()
		callLog.Add("开始准备上游请求", map[string]any{"model": backendModel, "thinking_effort": effort, "search": search})
		raw, clean := "", ""
		conversationID, err = client.StartConversation(ctx, messages, backendModel, effort, nil, search, func(value string) error {
			if !emitted {
				attempt.Set(map[string]any{"first_delta_ms": time.Since(started).Milliseconds()})
			}
			emitted = true
			if search {
				raw += value
				next := protocol.CleanSearchText(raw)
				if !strings.HasPrefix(next, clean) {
					return nil
				}
				value = strings.TrimPrefix(next, clean)
				clean = next
				if value == "" {
					return nil
				}
			}
			output.WriteString(value)
			if delta != nil {
				return delta(value)
			}
			return nil
		})
		if conversationID != "" {
			attempt.Set(map[string]any{"conversation_id": conversationID})
		}
		if err == nil {
			attempt.Set(map[string]any{"status": "success"})
			attempt.Finish(trace.RequestID)
			s.accounts.MarkTextUsed(ctx, token)
			if s.config.Account.RemoveConversation && conversationID != "" {
				client.DeleteConversation(context.Background(), conversationID)
			}
			break
		}
		accepted := client.ConversationAccepted()
		attempt.Set(map[string]any{"status": "failed", "error_category": chatgpt.ErrorCategory(err), "error_type": fmt.Sprintf("%T", err), "error": redactDiagnostic(err.Error(), 600, token), "reply_started": emitted, "conversation_accepted": accepted})
		// 只有建立连接阶段的失败（DNS、拒绝连接、代理/TLS 握手）能确定上游没收到请求：
		// 未输出文字、上游未接受对话时，以原账号新建连接重试一次。读取超时、连接重置、
		// HTTP 错误和已接受的对话都不重放，避免重复执行。
		if !emitted && !accepted && chatgpt.IsConnectionSetupError(err) && !networkRetryUsed && ctx.Err() == nil {
			networkRetryUsed = true
			attempt.Set(map[string]any{"retry_action": "reconnect", "retry_wait_ms": 1000})
			attempt.Finish(trace.RequestID)
			callLog.Add("上游连接失败，重新连接", map[string]any{"error": redactDiagnostic(err.Error(), 300, token)})
			select {
			case <-ctx.Done():
				err = ctx.Err()
			case <-time.After(time.Second):
				nextToken = token
				continue
			}
			break
		}
		action := "stop"
		if emitted {
			action = "stop_reply_started"
		} else if accepted {
			action = "stop_upstream_accepted"
		} else if invalidTokenError(err) {
			action = "refresh_or_switch_account"
		}
		attempt.Set(map[string]any{"retry_action": action})
		attempt.Finish(trace.RequestID)
		// 对话额度用尽（上游 429）且还没输出：暂停该账号的对话调度，换号或等待补号后继续
		var httpErr *chatgpt.UpstreamHTTPError
		if !emitted && !accepted && errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusTooManyRequests {
			attempt.Set(map[string]any{"retry_action": "wait_or_switch_text_account"})
			attempt.Finish(trace.RequestID)
			s.accounts.MarkTextLimited(ctx, token, err.Error(), time.Duration(httpErr.RetryAfter)*time.Second)
			callLog.Add("对话额度不足，更换账号", map[string]any{"account_email": email})
			continue
		}
		s.accounts.RecordTextError(ctx, token, err)
		callLog.Add("上游调用失败", map[string]any{"error": redactDiagnostic(err.Error(), 600, token), "response_started": emitted})
		if emitted || accepted || !invalidTokenError(err) {
			break
		}
		refreshed, refreshErr := s.accounts.RefreshToken(ctx, token, true)
		if refreshErr == nil && refreshed != "" && refreshed != token && !attempted[refreshed] {
			nextToken = refreshed
			continue
		}
		s.accounts.RemoveInvalid(ctx, token, "text_stream", err.Error())
	}
	if err == nil {
		callLog.Update(map[string]any{"conversation_id": conversationID})
		callLog.Add("上游 SSE 已完成", map[string]any{"conversation_id": conversationID, "output_chars": output.Len()})
	}
	detail := trace.Fields()
	detail["account_email"], detail["conversation_id"] = email, conversationID
	if err != nil {
		detail["error"] = redactDiagnostic(err.Error(), 2000)
		callLog.Save("调用失败", "failed", detail)
	} else {
		callLog.Save("调用完成", "success", detail)
	}
	return output.String(), err
}

func (s *AIService) PrepareMessages(messages []map[string]any) []map[string]any {
	if s.config.SystemPrompt != "" {
		messages = append([]map[string]any{{"role": "system", "content": s.config.SystemPrompt}}, messages...)
	}
	if !s.config.Cache.NormalizeMessages {
		return messages
	}
	result := make([]map[string]any, 0, len(messages))
	previous := ""
	for _, message := range messages {
		if s.config.Cache.DropAssistantHistory && message["role"] == "assistant" {
			continue
		}
		data, _ := json.Marshal(message)
		signature := string(data)
		if s.config.Cache.DropAdjacentDuplicates && signature == previous {
			continue
		}
		result = append(result, message)
		previous = signature
	}
	return result
}

// ProtocolCacheKey 按接口协议分区缓存：/v1/chat/completions 与 /v1/responses
// 归一化后的 messages 可能完全相同，key 里必须带协议，否则会互相命中对方的响应格式。
func (s *AIService) ProtocolCacheKey(protocol string, body map[string]any, messages []map[string]any, stream bool) string {
	keys := []string{"frequency_penalty", "max_completion_tokens", "max_tokens", "metadata", "model", "presence_penalty", "reasoning_effort", "response_format", "seed", "stop", "stream_options", "temperature", "thinking_effort", "tool_choice", "tools", "top_p", "user", "reasoning"}
	payload := map[string]any{"protocol": protocol, "messages": messages, "stream": stream}
	for _, key := range keys {
		if value, ok := body[key]; ok {
			payload[key] = value
		}
	}
	data, _ := json.Marshal(payload)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (s *AIService) CachedProtocol(key string, stream bool, target any) bool {
	if !s.config.Cache.Enabled || s.config.Cache.TTLSeconds <= 0 || stream && !s.config.Cache.StreamCache {
		return false
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	item, ok := s.cache[key]
	if !ok || time.Now().After(item.ExpiresAt) {
		delete(s.cache, key)
		return false
	}
	return json.Unmarshal(item.Value, target) == nil
}

func (s *AIService) StoreProtocol(key string, stream bool, value any) {
	if !s.config.Cache.Enabled || s.config.Cache.TTLSeconds <= 0 || stream && !s.config.Cache.StreamCache {
		return
	}
	data, err := json.Marshal(value)
	if err != nil {
		return
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	now := time.Now()
	for current, item := range s.cache {
		if now.After(item.ExpiresAt) {
			delete(s.cache, current)
		}
	}
	for len(s.cache) >= max(1, s.config.Cache.MaxEntries) {
		oldest := ""
		for current, item := range s.cache {
			if oldest == "" || item.ExpiresAt.Before(s.cache[oldest].ExpiresAt) {
				oldest = current
			}
		}
		delete(s.cache, oldest)
	}
	s.cache[key] = cachedProtocol{Value: data, ExpiresAt: now.Add(time.Duration(s.config.Cache.TTLSeconds) * time.Second)}
}

type imageRetry int

const (
	retryNone    imageRetry = iota
	retryAccount            // 换号重试，计入 image.account_retries
	retryRecover            // 上传上限换号或参考图缓存失效后的补救重试，各最多一次
)

// imageAttempt 是同一张图跨重试共享的状态。
type imageAttempt struct {
	excluded      map[string]bool
	preferred     string
	uploadRetries int
	cacheRetries  int
	uploadErr     *chatgpt.UploadLimitError
}

// referenceSession 记录一次生成使用的参考图文件，结束后释放持有并安排会话清理。
type referenceSession struct {
	mu      sync.Mutex
	fileIDs []string
	reused  bool
}

func (r *referenceSession) add(fileID string, reused bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if fileID != "" {
		r.fileIDs = append(r.fileIDs, fileID)
	}
	r.reused = r.reused || reused
}

func (r *referenceSession) snapshot() ([]string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.fileIDs...), r.reused
}

// referenceUploader 让参考图上传走账号级缓存：命中时直接复用文件 ID，未命中时预占
// 已知上传额度，实际创建文件才算消耗；上传上限错误会让账号进入上传冷却。
func (s *AIService) referenceUploader(email string, client *chatgpt.OpenAIBackendAPI, session *referenceSession) chatgpt.UploadFunc {
	return func(ctx context.Context, data []byte, width int, height int, contentType string, filename string) (map[string]any, error) {
		result, reused, err := s.accounts.References().GetOrUpload(ctx, email, data, func() (map[string]any, error) {
			reserved, err := s.accounts.ReserveUpload(ctx, email)
			if err != nil {
				return nil, err
			}
			created := false
			result, err := client.UploadWithHook(ctx, data, width, height, contentType, filename, func() { created = true })
			if limit := chatgpt.AsUploadLimit(err); limit != nil {
				s.accounts.MarkUploadLimited(ctx, email, limit.Error(), limit.RetryAfter)
			}
			s.accounts.FinishUpload(ctx, email, reserved, created)
			return result, err
		})
		if err != nil {
			return nil, err
		}
		fileID, _ := result["file_id"].(string)
		session.add(fileID, reused)
		return result, nil
	}
}

func referenceDigests(images [][]byte) []string {
	result := make([]string, 0, len(images))
	for _, image := range images {
		result = append(result, ReferenceDigest(image))
	}
	return result
}

// generateImage 选一个账号生成一张图，返回值说明失败后是否值得重试以及重试类型。
func (s *AIService) generateImage(ctx context.Context, request ImageRequest, callLog *CallLog, index int, state *imageAttempt) (ImageResult, imageRetry, error) {
	webReferences := slices.Contains(callLog.identity.Routes, "web") && len(request.Images) > 0
	digests := []string(nil)
	if webReferences {
		digests = referenceDigests(request.Images)
	}
	grant, err := s.accounts.ImageToken(ctx, ImageSelection{Routes: callLog.identity.Routes, Plans: callLog.identity.Plans, Digests: digests, Excluded: state.excluded, Preferred: state.preferred})
	state.preferred = ""
	if err != nil {
		var selectionErr *AccountSelectionError
		if state.uploadErr != nil && errors.As(err, &selectionErr) && selectionErr.Code == "insufficient_quota" {
			return ImageResult{}, retryNone, &ImageError{Err: fmt.Errorf("%s；没有其他满足额度条件的账号可重试", state.uploadErr.Message), Status: 429, Type: "rate_limit_error", Code: "file_upload_limit"}
		}
		return ImageResult{}, retryNone, newImageError(err)
	}
	token := grant.Token
	success := false
	defer func() {
		grant.Release()
		s.accounts.ReleaseImageToken(context.Background(), token, success)
	}()
	account, _ := s.accounts.Account(ctx, token)
	codex := account.IsCodex && slices.Contains(callLog.identity.Routes, "codex")
	email := grant.Email
	callLog.Update(map[string]any{"account_email": email})
	callLog.Add("已选择上游账号", map[string]any{"account_email": email, "position": index, "upload_last_resort": grant.LastResort})
	images, names, mimeTypes := request.Images, request.ImageNames, request.ImageMIMEs
	if !codex && len(digests) > 0 {
		// 最后兜底账号按“已缓存 + 剩余上传次数”从第 1 张开始保留参考图；少于 3 张不裁剪。
		if keep := s.accounts.ReferenceKeepCount(ctx, email, digests); keep < len(digests) {
			detail := map[string]any{"account_email": email, "kept": keep, "total": len(digests), "upload_remaining": uploadRemaining(account, time.Now()), "position": index}
			if keep >= lastResortMinUploads {
				images, names, mimeTypes = images[:keep], names[:min(keep, len(names))], mimeTypes[:min(keep, len(mimeTypes))]
				callLog.Add("image_reference_truncated", detail)
			} else {
				callLog.Add("image_reference_truncation_skipped", detail)
			}
		}
	}
	var data []byte
	conversationID := ""
	session := &referenceSession{}
	if codex {
		encoded := make([]string, 0, len(request.Images))
		for _, image := range request.Images {
			encoded = append(encoded, base64.StdEncoding.EncodeToString(image))
		}
		callLog.Add("请求 Codex 图片生成", map[string]any{"position": index})
		data, err = chatgpt.NewCodexAPI(token, chatgpt.CodexBaseURL, s.proxy.AccountProxy(account), s.proxy).WithAccountID(account.AccountID).StartImageGen(ctx, request.Prompt, s.config.Image.CodexModel, s.config.Image.CodexImageModel, encoded, defaultString(request.Size, "2048x2048"), defaultString(request.Quality, "auto"))
		if err == nil {
			callLog.Add("Codex 图片生成完成", map[string]any{"position": index})
		}
	} else {
		client := chatgpt.NewOpenAIBackendAPI(token, s.proxy.AccountProxy(account), s.proxy, s.config).WithAccountID(account.AccountID)
		client.WithUploader(s.referenceUploader(email, client, session))
		client.WithDiagnostics(func(event string, detail map[string]any) {
			detail["position"] = index
			callLog.Add(event, detail)
		})
		defer func() {
			fileIDs, _ := session.snapshot()
			s.accounts.References().Release(email, fileIDs)
		}()
		callLog.Add("请求上游对话", map[string]any{"position": index, "model": s.config.DefaultModel})
		content := []any{map[string]any{"type": "text", "text": imagePrompt(request.Prompt, request.Size, request.Quality)}}
		for imageIndex, image := range images {
			content = append(content, map[string]any{"type": "image", "data": image, "name": imageValue(names, imageIndex, "image.png"), "mime": imageValue(mimeTypes, imageIndex, "image/png")})
		}
		message := map[string]any{"role": "user", "content": content}
		if settings := imageGenerationSettings(request.Size); settings != nil {
			message["image_generation_settings"] = settings
		}
		policyText := strings.Builder{}
		conversationID, err = client.StartConversation(ctx, []map[string]any{message}, s.config.DefaultModel, "", []string{"picture_v2"}, false, func(value string) error {
			policyText.WriteString(value)
			return nil
		})
		if err == nil && policyText.Len() > 0 && !client.LastStreamSummary().InvokedTool() {
			// 没调用生图工具却回了文字，多半是拒绝；但查询会话失败（如 429）时不判失败，
			// 交给后面的轮询。调用了生图工具时不做这一步，直接轮询：之前这里遇到 429
			// 就判失败换号，白白丢掉正在生成的图。
			if ids, idsErr := client.ImageIDs(ctx, conversationID); idsErr == nil && len(ids) == 0 {
				err = &ImageError{Err: errors.New(policyText.String()), Status: 400, Type: "invalid_request_error", Code: "content_policy_violation"}
			}
		}
		if err == nil {
			callLog.Update(map[string]any{"conversation_id": conversationID})
			callLog.Add("上游对话已结束", map[string]any{"conversation_id": conversationID, "position": index})
			callLog.Add("开始轮询上游图片", map[string]any{"conversation_id": conversationID, "position": index})
			var ids []string
			ids, err = client.PollImages(ctx, conversationID)
			if err == nil {
				callLog.Add("获取到上游图片", map[string]any{"conversation_id": conversationID, "image_ids": ids, "position": index})
				data, err = client.Download(ctx, conversationID, ids[0])
			}
		}
		if err == nil && s.config.Account.RemoveConversation && conversationID != "" {
			s.removeImageConversation(email, token, account, conversationID, session)
		}
	}
	if err != nil {
		if retry, recovered := s.recoverImageError(ctx, err, email, len(digests) > 0, session, state, callLog, index); recovered != nil {
			recovered.ConversationID, recovered.AccountEmail = conversationID, email
			return ImageResult{}, retry, recovered
		}
		// 生图对话被上游限流（如每小时消息上限）：暂停该账号的生图调度并在本次请求里排除，
		// 换其他账号重试。否则选号会因参考图缓存一直优先选中这个号，反复撞 429。
		if httpErr, limited := imageConversationRateLimited(err); limited && !codex {
			wait := s.accounts.MarkImageLimited(ctx, token, err.Error(), time.Duration(httpErr.RetryAfter)*time.Second)
			state.excluded[email] = true
			callLog.Add("生图被上游限流，更换账号", map[string]any{"account_email": email, "position": index, "pause_seconds": int(wait.Seconds())})
			imageErr := &ImageError{Err: err, Status: http.StatusTooManyRequests, Type: "rate_limit_error", Code: "account_rate_limited", ConversationID: conversationID, AccountEmail: email}
			return ImageResult{}, retryAccount, imageErr
		}
		imageErr := newImageError(err)
		imageErr.ConversationID, imageErr.AccountEmail = conversationID, email
		retry := retryNone
		if imageRetryable(imageErr) {
			retry = retryAccount
		}
		return ImageResult{}, retry, imageErr
	}
	stored, err := s.images.Save(ctx, data, request.BaseURL)
	if err != nil {
		imageErr := newImageError(err)
		imageErr.ConversationID, imageErr.AccountEmail = conversationID, email
		return ImageResult{}, retryAccount, imageErr
	}
	result := ImageResult{B64: base64.StdEncoding.EncodeToString(data), URL: stored.URL, RevisedPrompt: request.Prompt}
	callLog.Add("图片已保存", map[string]any{"position": index, "url": stored.URL})
	success = true
	return result, retryNone, nil
}

// recoverImageError 处理与参考图上传相关的失败：
//   - 上传上限：账号进入上传冷却，排除后最多换号重试一次；
//   - 命中缓存的参考图在 /f/conversation 返回空 500：清除本次文件缓存，原账号仍符合条件时
//     优先复用，重新上传后最多重试一次；
//   - 上游明确报告文件失效：清除该账号缓存，最多换号重试一次。
//
// 返回 nil 表示交给通用错误处理。
func (s *AIService) recoverImageError(ctx context.Context, err error, email string, references bool, session *referenceSession, state *imageAttempt, callLog *CallLog, index int) (imageRetry, *ImageError) {
	if limit := chatgpt.AsUploadLimit(err); limit != nil {
		state.uploadErr = limit
		state.excluded[email] = true
		s.accounts.MarkUploadLimited(ctx, email, limit.Error(), limit.RetryAfter)
		limited := &ImageError{Err: err, Status: 429, Type: "rate_limit_error", Code: "file_upload_limit"}
		if state.uploadRetries < 1 {
			state.uploadRetries++
			callLog.Add("reference_upload_limit_retry", map[string]any{"account_email": email, "retry_after": limit.RetryAfter, "position": index})
			return retryRecover, limited
		}
		return retryNone, limited
	}
	if !references {
		return retryNone, nil
	}
	fileIDs, reused := session.snapshot()
	var httpErr *chatgpt.UpstreamHTTPError
	if errors.As(err, &httpErr) && reused && state.cacheRetries < 1 && httpErr.Context == "/backend-api/f/conversation" && httpErr.StatusCode == http.StatusInternalServerError && strings.TrimSpace(httpErr.Body) == "" {
		state.cacheRetries++
		s.accounts.References().Invalidate(email, fileIDs)
		state.preferred = email
		callLog.Add("reference_upload_cache_retry", map[string]any{"account_email": email, "reason": "cached_reference_empty_500", "retry_count": state.cacheRetries, "position": index})
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
		return retryRecover, newImageError(err)
	}
	if httpErr != nil {
		body := strings.ToLower(httpErr.Body)
		if strings.Contains(body, "file_not_found") || strings.Contains(body, "invalid_file_id") || strings.Contains(body, "file_expired") {
			s.accounts.References().Invalidate(email, nil)
			if state.uploadRetries < 1 {
				state.uploadRetries++
				state.excluded[email] = true
				return retryRecover, newImageError(err)
			}
		}
	}
	return retryNone, nil
}

// removeImageConversation 生成成功后删除上游会话。使用参考图的会话延迟到相关文件
// 不再缓存、也没有请求持有后才删除，避免删除后复用旧文件 ID 得到空 500。
func (s *AIService) removeImageConversation(email string, token string, account repository.Account, conversationID string, session *referenceSession) {
	if fileIDs, _ := session.snapshot(); len(fileIDs) > 0 && s.cleanup != nil {
		s.cleanup.Defer(context.Background(), email, conversationID, fileIDs)
		return
	}
	go chatgpt.NewOpenAIBackendAPI(token, s.proxy.AccountProxy(account), s.proxy, s.config).WithAccountID(account.AccountID).DeleteConversation(context.Background(), conversationID)
}

func (s *AIService) Images(ctx context.Context, request ImageRequest, callLog *CallLog) ([]ImageResult, error) {
	if request.Model == "" || request.Model == "auto" {
		request.Model = s.config.ImageModelName
	}
	if !s.IsImageModel(request.Model) {
		err := newImageError(fmt.Errorf("unsupported image model, supported models: %s", strings.Join(append([]string{s.config.ImageModelName}, s.config.ImageModelAliases...), ", ")))
		callLog.Save("调用失败", "failed", map[string]any{"error": err.Error()})
		return nil, err
	}
	if request.Count < 1 || request.Count > 4 {
		err := errors.New("n must be between 1 and 4")
		callLog.Save("调用失败", "failed", map[string]any{"error": err.Error()})
		return nil, err
	}
	if s.config.BaseURL != "" {
		request.BaseURL = s.config.BaseURL
	}
	request.Images = applyMasks(request.Images, request.Masks)
	results := make([]ImageResult, request.Count)
	succeeded := make([]bool, request.Count)
	errs := make(chan error, request.Count)
	var wait sync.WaitGroup
	for index := range request.Count {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			state := &imageAttempt{excluded: map[string]bool{}}
			noToolRetries := 0
			for attempt := 0; ; {
				result, retry, err := s.generateImage(ctx, request, callLog, index, state)
				if err == nil {
					results[index], succeeded[index] = result, true
					return
				}
				// 上游没调用生图工具（多为"消息过长"）的失败很快，换号重发通常能成功，
				// 单独给它几次额外的换号机会，不占用常规的 account_retries。
				if retry == retryAccount && imageToolNotCalled(err) && noToolRetries < imageNoToolExtraRetries && ctx.Err() == nil {
					noToolRetries++
					callLog.Add("更换账号重试", map[string]any{"position": index, "attempt": attempt, "no_tool_retry": noToolRetries, "error": err.Error()})
					continue
				}
				if ctx.Err() != nil || retry == retryNone || retry == retryAccount && attempt >= s.config.Image.AccountRetries {
					errs <- err
					return
				}
				if retry == retryAccount {
					attempt++
					callLog.Add("更换账号重试", map[string]any{"position": index, "attempt": attempt, "error": err.Error()})
				}
			}
		}(index)
	}
	wait.Wait()
	close(errs)
	// n > 1 时保留结构化错误；验证失败表示无法确认额度，不能被当成额度不足。
	var selected error
	for err := range errs {
		var imageErr *ImageError
		if selected == nil || errors.As(err, &imageErr) && imageErr.Code == "account_validation_failed" {
			selected = err
		}
	}
	if err := selected; err != nil {
		detail := map[string]any{"error": redactDiagnostic(err.Error(), 2000)}
		var imageErr *ImageError
		if errors.As(err, &imageErr) {
			detail["account_email"], detail["conversation_id"], detail["error_code"], detail["http_status"] = imageErr.AccountEmail, imageErr.ConversationID, imageErr.Code, imageErr.Status
			if imageErr.Selection != nil {
				detail["account_selection"] = imageErr.Selection
			}
		}
		partial := partialImageResults(results, succeeded)
		if request.AllowPartial && len(partial) > 0 {
			urls := make([]string, 0, len(partial))
			for _, result := range partial {
				urls = append(urls, result.URL)
			}
			detail["urls"], detail["requested"], detail["returned"] = urls, request.Count, len(partial)
			callLog.Save("部分完成", "success", detail)
			return partial, err
		}
		callLog.Save("调用失败", "failed", detail)
		return nil, err
	}
	urls := make([]string, 0, len(results))
	for _, result := range results {
		urls = append(urls, result.URL)
	}
	callLog.Save("调用完成", "success", map[string]any{"urls": urls})
	return results, nil
}

// partialImageResults 按原顺序取出已成功生成的图片。
func partialImageResults(results []ImageResult, succeeded []bool) []ImageResult {
	partial := make([]ImageResult, 0, len(results))
	for index, result := range results {
		if succeeded[index] {
			partial = append(partial, result)
		}
	}
	return partial
}

// textTokenWithWait 选择对话账号；开启对话补号时没有可用账号会唤醒补号并等待，
// 最长为账号储备里的“任务等待资源上限”。
func (s *AIService) textTokenWithWait(ctx context.Context, attempted map[string]bool, accountTypes map[string]bool, model string, callLog *CallLog) (string, error) {
	settings := s.config.Registration.Normalized()
	deadline := time.Now().Add(time.Duration(settings.AccountWaitSeconds) * time.Second)
	waiting := false
	// 等待期间登记为对话需求，补号服务据此按需建号；返回前结束登记
	stopWaiting := func() {}
	defer func() { stopWaiting() }()
	for {
		token, err := s.accounts.TextTokenForModel(ctx, attempted, accountTypes, model)
		if err != ErrNoTextAccount || !settings.TextEnabled {
			if waiting && err == nil {
				callLog.Add("已等到可用对话账号", nil)
			}
			return token, err
		}
		if !time.Now().Before(deadline) {
			return "", &ImageError{Err: errors.New("等待可用对话账号超时，请检查对话额度和自动补号服务。"), Status: 429, Type: "rate_limit_error", Code: "insufficient_quota"}
		}
		if !waiting {
			waiting = true
			callLog.Add("等待可用对话账号", map[string]any{"wait_seconds": settings.AccountWaitSeconds})
			stopWaiting = s.supply.TextWaitStarted()
		}
		if s.supply != nil {
			s.supply.Wake()
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

// IsImageModel 接受配置的生图模型名及其别名（如 gpt-image-2.5-sunburst），它们走同一条生图链路。
func (s *AIService) IsImageModel(model string) bool {
	return model == s.config.ImageModelName || slices.Contains(s.config.ImageModelAliases, model)
}

// ResumeImage 对已超时但有会话号的生图结果继续轮询 timeout，取到后下载保存。
func (s *AIService) ResumeImage(ctx context.Context, email string, conversationID string, timeout time.Duration, baseURL string, prompt string) (ImageResult, error) {
	account, err := s.accounts.repo.AccountByEmail(ctx, email)
	if err != nil {
		return ImageResult{}, fmt.Errorf("原账号不可用：%w", err)
	}
	client := chatgpt.NewOpenAIBackendAPI(account.AccessToken, s.proxy.AccountProxy(account), s.proxy, s.config).WithAccountID(account.AccountID)
	ids, err := client.PollImagesFor(ctx, conversationID, timeout)
	if err != nil {
		return ImageResult{}, fmt.Errorf("继续等待 %.0f 秒后仍未找到图片结果：%w", timeout.Seconds(), err)
	}
	data, err := client.Download(ctx, conversationID, ids[0])
	if err != nil {
		return ImageResult{}, err
	}
	if s.config.BaseURL != "" {
		baseURL = s.config.BaseURL
	}
	stored, err := s.images.Save(ctx, data, baseURL)
	if err != nil {
		return ImageResult{}, err
	}
	return ImageResult{B64: base64.StdEncoding.EncodeToString(data), URL: stored.URL, RevisedPrompt: prompt}, nil
}

func newImageError(err error) *ImageError {
	var imageErr *ImageError
	if errors.As(err, &imageErr) {
		return imageErr
	}
	var selectionErr *AccountSelectionError
	if errors.As(err, &selectionErr) {
		return &ImageError{Err: selectionErr, Status: selectionErr.Status, Type: selectionErr.ErrorType(), Code: selectionErr.Code, Selection: selectionErr.Selection, AccountEmail: selectionErr.AccountEmail}
	}
	if limit := chatgpt.AsUploadLimit(err); limit != nil {
		return &ImageError{Err: err, Status: 429, Type: "rate_limit_error", Code: "file_upload_limit"}
	}
	// 上游 prepare 接口对会话准备参数返回 400/422 时与账号无关，换号重试没有意义。
	var upstreamErr *chatgpt.UpstreamHTTPError
	if errors.As(err, &upstreamErr) && upstreamErr.Context == "/backend-api/f/conversation/prepare" && (upstreamErr.StatusCode == http.StatusBadRequest || upstreamErr.StatusCode == http.StatusUnprocessableEntity) {
		return &ImageError{Err: err, Status: http.StatusUnprocessableEntity, Type: "invalid_request_error", Code: "upstream_prepare_rejected"}
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "图片额度") || strings.Contains(message, "no available") && strings.Contains(message, "image quota") {
		return &ImageError{Err: errors.New("no available image quota"), Status: 429, Type: "insufficient_quota", Code: "insufficient_quota"}
	}
	if strings.Contains(message, "content policy") || strings.Contains(message, "content_policy") || strings.Contains(message, "safety policy") {
		return &ImageError{Err: err, Status: 400, Type: "invalid_request_error", Code: "content_policy_violation"}
	}
	return &ImageError{Err: err, Status: 502, Type: "server_error", Code: "upstream_error"}
}

// imageNoToolExtraRetries 是"上游未调用生图工具"失败额外的换号次数。
const imageNoToolExtraRetries = 4

func imageToolNotCalled(err error) bool {
	var imageErr *ImageError
	if errors.As(err, &imageErr) {
		err = imageErr.Err
	}
	return errors.Is(err, chatgpt.ErrImageToolNotCalled)
}

// imageRetryable 判断换账号重试是否有意义：内容违规和上游准备参数被拒绝都与账号无关。
func imageRetryable(err *ImageError) bool {
	switch err.Code {
	case "content_policy_violation", "upstream_prepare_rejected", "insufficient_quota", "account_validation_failed", "account_selection_exhausted", "file_upload_limit":
		return false
	}
	return true
}

func imageValue(values []string, index int, fallback string) string {
	if index < len(values) && values[index] != "" {
		return values[index]
	}
	return fallback
}

func applyMasks(images [][]byte, masks [][]byte) [][]byte {
	if len(masks) == 0 {
		return images
	}
	result := make([][]byte, 0, len(images))
	for index, data := range images {
		source, err := imaging.Decode(bytes.NewReader(data))
		if err != nil {
			result = append(result, data)
			continue
		}
		maskData := masks[min(index, len(masks)-1)]
		mask, err := imaging.Decode(bytes.NewReader(maskData))
		if err != nil {
			result = append(result, data)
			continue
		}
		bounds := source.Bounds()
		resized := imaging.Resize(mask, bounds.Dx(), bounds.Dy(), imaging.Lanczos)
		alpha := image.NewAlpha(bounds)
		for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
			for x := bounds.Min.X; x < bounds.Max.X; x++ {
				alpha.SetAlpha(x, y, color.Alpha{A: color.GrayModel.Convert(resized.At(x, y)).(color.Gray).Y})
			}
		}
		output := image.NewNRGBA(bounds)
		draw.DrawMask(output, bounds, source, bounds.Min, alpha, bounds.Min, draw.Src)
		buffer := bytes.NewBuffer(nil)
		if png.Encode(buffer, output) == nil {
			result = append(result, buffer.Bytes())
		} else {
			result = append(result, data)
		}
	}
	return result
}

// imagePrompt 现在只把质量提示写进正文；尺寸改由 message.metadata.image_generation_settings
// 的 aspect_ratio 表达，避免把 "2048x2048" 这类客户端参数直接塞给模型。
func imagePrompt(prompt string, size string, quality string) string {
	hints := []string{}
	if quality != "" && quality != "auto" {
		hints = append(hints, "输出图片质量为 "+quality+"。")
	}
	if len(hints) == 0 {
		return prompt
	}
	return prompt + "\n\n" + strings.Join(hints, "")
}

// imageGenerationSettings 把尺寸换算成网页端支持的宽高比枚举。
func imageGenerationSettings(size string) map[string]any {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(size)), "x")
	if len(parts) != 2 {
		return nil
	}
	width, widthErr := strconv.Atoi(strings.TrimSpace(parts[0]))
	height, heightErr := strconv.Atoi(strings.TrimSpace(parts[1]))
	if widthErr != nil || heightErr != nil || width <= 0 || height <= 0 {
		return nil
	}
	ratio := float64(width) / float64(height)
	options := []struct {
		label string
		value float64
	}{{"1:1", 1}, {"4:3", 4.0 / 3}, {"3:4", 3.0 / 4}, {"16:9", 16.0 / 9}, {"9:16", 9.0 / 16}}
	best, bestDiff := "", math.MaxFloat64
	for _, option := range options {
		diff := math.Abs(math.Log(ratio / option.value))
		if diff < bestDiff {
			best, bestDiff = option.label, diff
		}
	}
	return map[string]any{"aspect_ratio": best, "image_count": 1}
}
func defaultString(value string, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
func NewID(prefix string) string {
	return prefix + strings.ReplaceAll(fmt.Sprint(time.Now().UnixNano()), "-", "")
}
