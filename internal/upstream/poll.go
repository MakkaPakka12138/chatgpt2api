package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

// 轮询退避：上游 429 时按 Retry-After 或逐步拉长的间隔等待，而不是快速连续重试。
const (
	pollRateLimitBaseDelay = 20 * time.Second
	pollRateLimitMaxDelay  = 120 * time.Second
	// 连续多少次非 429 的错误（网络/5xx）后放弃轮询。
	pollMaxConsecutiveErrors = 5
	// 会话快照里保留的最近消息条数和每条文本长度。
	pollSnapshotMessages = 6
	pollSnapshotTextLen  = 160
)

// pollNoResponseLimit：轮询这么久会话里仍只有用户消息（没有任何助手/工具消息）时，
// 判定上游没有开始生成。正常图生图约 1 分钟出图，助手和工具消息在对话流结束时就已出现。
var pollNoResponseLimit = 3 * time.Minute

// DiagnosticFunc 接收上游调用的诊断事件（轮询进度、上传重试等），由服务层写入调用日志。
type DiagnosticFunc func(event string, detail map[string]any)

// WithDiagnostics 设置诊断事件回调。
func (u *OpenAIBackendAPI) WithDiagnostics(fn DiagnosticFunc) *OpenAIBackendAPI {
	u.diagnostics = fn
	return u
}

func (u *OpenAIBackendAPI) note(event string, detail map[string]any) {
	if u.diagnostics != nil {
		u.diagnostics(event, detail)
	}
}

// PollImagesFor 轮询会话直到出现生成的图片或超时。
//
//   - 429：不快速重试、不判失败，按 Retry-After（缺失时 20s 起倍增，最长 120s）退避后继续轮询。
//   - 网络错误 / 5xx：下个周期再试，连续 5 次才放弃。
//   - 401 等其它上游错误：立即返回。
//
// 会话内容变化时记录一条快照（最近几条消息的角色、作者、状态、内容类型和截断文本），
// 失败时再记录最终快照，用来判断上游为什么一直没有出图。
func (u *OpenAIBackendAPI) PollImagesFor(ctx context.Context, conversationID string, timeout time.Duration) ([]string, error) {
	started := time.Now()
	deadline := started.Add(timeout)
	interval := time.Duration(u.options.ImagePollIntervalSeconds * float64(time.Second))
	if interval <= 0 {
		interval = 5 * time.Second
	}
	polls, rateLimited, consecutiveErrors := 0, 0, 0
	lastSignature := ""
	var lastSnapshot []map[string]any
	var lastErr error
	finish := func(err error) error {
		detail := map[string]any{"conversation_id": conversationID, "polls": polls, "rate_limited": rateLimited, "elapsed_s": int(time.Since(started).Seconds()), "error": err.Error()}
		if lastSnapshot != nil {
			detail["last_snapshot"] = lastSnapshot
		}
		u.note("轮询未取到图片", detail)
		log.Printf(`{"event":"image_poll_failed","conversation_id":%q,"polls":%d,"rate_limited":%d,"elapsed_s":%d,"error":%q,"last_messages":%q}`, conversationID, polls, rateLimited, int(time.Since(started).Seconds()), truncateRunes(err.Error(), 300), snapshotLine(lastSnapshot))
		return err
	}
	for time.Now().Before(deadline) {
		polls++
		detail, err := u.pollConversation(ctx, conversationID)
		wait := interval
		switch {
		case err == nil:
			consecutiveErrors = 0
			if ids := generatedImageIDs(detail); len(ids) > 0 {
				if rateLimited > 0 || polls > 30 {
					u.note("轮询取到图片", map[string]any{"conversation_id": conversationID, "polls": polls, "rate_limited": rateLimited, "elapsed_s": int(time.Since(started).Seconds())})
				}
				return ids, nil
			}
			if !conversationResponded(detail) && time.Since(started) >= pollNoResponseLimit {
				lastSnapshot = conversationSnapshot(detail)
				return nil, finish(fmt.Errorf("上游未开始生成：轮询 %d 秒后会话里仍只有用户消息", int(time.Since(started).Seconds())))
			}
			snapshot := conversationSnapshot(detail)
			if signature := snapshotLine(snapshot); signature != lastSignature {
				lastSignature, lastSnapshot = signature, snapshot
				u.note("轮询会话状态", map[string]any{"conversation_id": conversationID, "polls": polls, "elapsed_s": int(time.Since(started).Seconds()), "messages": snapshot})
			}
		case isRateLimited(err):
			rateLimited++
			lastErr = err
			wait = rateLimitDelay(err, rateLimited)
			u.note("轮询被限流，退避等待", map[string]any{"conversation_id": conversationID, "polls": polls, "rate_limited": rateLimited, "wait_s": int(wait.Seconds())})
			log.Printf(`{"event":"image_poll_rate_limited","conversation_id":%q,"polls":%d,"rate_limited":%d,"wait_s":%d}`, conversationID, polls, rateLimited, int(wait.Seconds()))
		case isTransientUpstreamError(err) && !errors.Is(err, context.Canceled):
			consecutiveErrors++
			lastErr = err
			if consecutiveErrors >= pollMaxConsecutiveErrors {
				return nil, finish(err)
			}
		default:
			return nil, finish(err)
		}
		if remaining := time.Until(deadline); wait > remaining {
			wait = remaining
		}
		if wait <= 0 {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
	err := errors.New("ChatGPT 生图超时")
	if lastErr != nil && rateLimited > 0 {
		err = fmt.Errorf("ChatGPT 生图超时（轮询期间被限流 %d 次）：%w", rateLimited, lastErr)
	}
	return nil, finish(err)
}

// pollConversation 读取一次会话，不做快速重试（轮询本身就是重试）。复数接口失败时
// 回退到单数接口；但 429 和 401 直接返回，避免限流时对两个接口各打一遍。
func (u *OpenAIBackendAPI) pollConversation(ctx context.Context, id string) (map[string]any, error) {
	response, err := u.request(ctx, http.MethodGet, "/backend-api/conversations/"+id+"?num_turns=10&include_has_versions=true", nil, nil)
	if err != nil && !isRateLimited(err) && !errors.Is(err, ErrTokenInvalidated) {
		response, err = u.request(ctx, http.MethodGet, "/backend-api/conversation/"+id+"?include_model_switcher_metadata=false", nil, nil)
	}
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	var result map[string]any
	err = json.NewDecoder(response.Body).Decode(&result)
	return result, err
}

// conversationResponded 判断会话里是否出现过用户以外的消息（助手回复、工具调用、图片结果）。
func conversationResponded(detail map[string]any) bool {
	for _, message := range conversationMessages(detail) {
		author, _ := message["author"].(map[string]any)
		if role, _ := author["role"].(string); role != "" && role != "user" && role != "system" {
			return true
		}
	}
	return false
}

func isRateLimited(err error) bool {
	var httpErr *UpstreamHTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusTooManyRequests
}

func rateLimitDelay(err error, count int) time.Duration {
	var httpErr *UpstreamHTTPError
	if errors.As(err, &httpErr) && httpErr.RetryAfter > 0 {
		return min(time.Duration(httpErr.RetryAfter)*time.Second, pollRateLimitMaxDelay)
	}
	delay := pollRateLimitBaseDelay << min(count-1, 3)
	return min(delay, pollRateLimitMaxDelay)
}

// conversationSnapshot 摘要会话最近几条消息，只保留诊断需要的字段。
func conversationSnapshot(detail map[string]any) []map[string]any {
	messages := conversationMessages(detail)
	if len(messages) > pollSnapshotMessages {
		messages = messages[len(messages)-pollSnapshotMessages:]
	}
	result := make([]map[string]any, 0, len(messages))
	for _, message := range messages {
		author, _ := message["author"].(map[string]any)
		metadata, _ := message["metadata"].(map[string]any)
		content, _ := message["content"].(map[string]any)
		item := map[string]any{"role": author["role"]}
		for key, value := range map[string]any{"name": author["name"], "recipient": message["recipient"], "status": message["status"], "end_turn": message["end_turn"], "content_type": content["content_type"], "image_gen_async": metadata["image_gen_async"], "finish": finishType(metadata)} {
			if value != nil && value != "" {
				item[key] = value
			}
		}
		parts, _ := content["parts"].([]any)
		texts, kinds := []string{}, []string{}
		for _, raw := range parts {
			switch part := raw.(type) {
			case string:
				if strings.TrimSpace(part) != "" {
					texts = append(texts, part)
				}
			case map[string]any:
				kind, _ := part["content_type"].(string)
				if partMetadata, _ := part["metadata"].(map[string]any); kind == "image_asset_pointer" && partMetadata["generation"] == nil {
					kind += "(no-generation)"
				}
				kinds = append(kinds, kind)
			}
		}
		if text, _ := content["text"].(string); text != "" {
			texts = append(texts, text)
		}
		if len(kinds) > 0 {
			item["parts"] = kinds
		}
		if len(texts) > 0 {
			item["text"] = truncateRunes(strings.Join(strings.Fields(strings.Join(texts, " ")), " "), pollSnapshotTextLen)
		}
		result = append(result, item)
	}
	return result
}

func finishType(metadata map[string]any) any {
	if details, ok := metadata["finish_details"].(map[string]any); ok {
		return details["type"]
	}
	return nil
}

// snapshotLine 把快照压成一行，用于判断会话是否有变化和写入标准输出日志。
func snapshotLine(snapshot []map[string]any) string {
	items := make([]string, 0, len(snapshot))
	for _, item := range snapshot {
		items = append(items, fmt.Sprintf("%v/%v/%v/%v/%v/%v", item["role"], item["name"], item["status"], item["content_type"], item["parts"], item["text"]))
	}
	return strings.Join(items, " | ")
}

func truncateRunes(text string, limit int) string {
	if runes := []rune(text); len(runes) > limit {
		return string(runes[:limit]) + "..."
	}
	return text
}
