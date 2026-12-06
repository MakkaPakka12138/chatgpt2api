package upstream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

// ConvertThinkingEffort 保留上游支持的完整档位。不同套餐/模型开放的档位不同
// （免费号常见 standard / extended，Pro/Codex 还可能支持 low / medium / high /
// xhigh / max / ultra），这里只把别名归一化，其余非空值原样透传。
func ConvertThinkingEffort(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "", "auto", "default":
		return ""
	case "extra-high", "extra_high":
		return "xhigh"
	default:
		return value
	}
}

func (u *OpenAIBackendAPI) convertMessage(ctx context.Context, message map[string]any) (map[string]any, error) {
	role, _ := message["role"].(string)
	if role == "" {
		role = "user"
	}
	parts := []any{}
	attachments := []map[string]any{}
	switch content := message["content"].(type) {
	case string:
		parts = append(parts, content)
	case []any:
		text := strings.Builder{}
		for _, raw := range content {
			item, _ := raw.(map[string]any)
			if item["type"] == "text" || item["type"] == "input_text" {
				text.WriteString(fmt.Sprint(item["text"]))
			}
			if item["type"] == "image" {
				data, ok := item["data"].([]byte)
				if !ok {
					return nil, errors.New("image data must be bytes")
				}
				width, height, mimeType, err := imageMetadata(data)
				if err != nil {
					return nil, err
				}
				name, _ := item["name"].(string)
				if name == "" {
					name = "image.png"
				}
				var uploaded map[string]any
				if u.uploader != nil {
					uploaded, err = u.uploader(ctx, data, width, height, mimeType, name)
				} else {
					uploaded, err = u.Upload(ctx, data, width, height, mimeType, name)
				}
				if err != nil {
					return nil, err
				}
				fileID := fmt.Sprint(uploaded["file_id"])
				parts = append(parts, map[string]any{"content_type": "image_asset_pointer", "asset_pointer": "sediment://" + fileID, "width": width, "height": height, "size_bytes": len(data)})
				attachment := map[string]any{"id": fileID, "name": name, "size": len(data), "width": width, "height": height, "mime_type": mimeType, "source": "local"}
				if libraryID, ok := uploaded["library_file_id"].(string); ok && libraryID != "" {
					attachment["library_file_id"] = libraryID
				}
				attachments = append(attachments, attachment)
			}
		}
		if text.Len() > 0 {
			parts = append(parts, text.String())
		}
	default:
		return nil, errors.New("only string or list message content is supported")
	}
	contentType := "text"
	if len(attachments) > 0 {
		contentType = "multimodal_text"
	}
	messageID := uuid.NewString()
	metadata := map[string]any{}
	if role == "user" {
		metadata["automation_creation_attribution"] = map[string]any{"origin": "conversation", "flow_id": messageID}
	}
	if len(attachments) > 0 {
		metadata["attachments"] = attachments
	}
	if settings, ok := message["image_generation_settings"]; ok && settings != nil {
		metadata["image_generation_settings"] = settings
	}
	return map[string]any{"id": messageID, "author": map[string]any{"role": role, "name": nil, "metadata": map[string]any{}}, "create_time": float64(time.Now().UnixNano()) / 1e9, "update_time": nil, "content": map[string]any{"content_type": contentType, "parts": parts}, "metadata": metadata, "channel": nil, "recipient": "all", "status": "finished_successfully", "end_turn": nil, "weight": 1}, nil
}

func readConversationSSE(reader io.Reader, delta func(string) error) (string, error) {
	return readConversationSSEWithTextRequirement(reader, delta, true)
}

func readConversationSSEWithTextRequirement(reader io.Reader, delta func(string) error, requireText bool, createdCallbacks ...func(string) error) (string, error) {
	conversationID, _, err := readConversationSSEWithMessage(reader, delta, requireText, createdCallbacks...)
	return conversationID, err
}

// readConversationSSEWithMessage also returns the assistant message id seen on
// the stream, so callers that need to address that message afterwards (speech
// synthesis) can skip a second round trip to fetch the conversation.
func readConversationSSEWithMessage(reader io.Reader, delta func(string) error, requireText bool, createdCallbacks ...func(string) error) (string, string, error) {
	var created func(string) error
	if len(createdCallbacks) > 0 {
		created = createdCallbacks[0]
	}
	conversationID, messageID, _, err := readConversationSSESummary(reader, delta, requireText, created)
	return conversationID, messageID, err
}

// SSESummary 汇总一次对话流：各类事件数、出现过的消息作者（角色/接收方）、
// 上游错误和审核结果，用于诊断"对话结束了但上游没开始生成"的情况。
type SSESummary struct {
	Events        map[string]int
	Authors       map[string]int
	UpstreamError string
	Moderation    string
	Text          bool
}

func (s SSESummary) Map() map[string]any {
	result := map[string]any{"events": s.Events, "authors": s.Authors, "text": s.Text}
	if s.UpstreamError != "" {
		result["upstream_error"] = s.UpstreamError
	}
	if s.Moderation != "" {
		result["moderation"] = s.Moderation
	}
	return result
}

// ErrImageToolNotCalled 表示上游在对话流里报错且没有调用生图工具，这轮不会出图。
// 线上多见"你提交的消息过长"，换个账号重发往往就能正常调用工具，且失败很快（约 20 秒）。
var ErrImageToolNotCalled = errors.New("ChatGPT 未调用生图工具")

// InvokedTool 表示流里出现过工具调用（助手发给工具的消息或工具返回的消息）。
// 生图成功的流里一定有 assistant->t2uay3k… 和 tool/t2uay3k…；没有工具调用就不会出图。
func (s SSESummary) InvokedTool() bool {
	for author := range s.Authors {
		if strings.HasPrefix(author, "tool") || strings.Contains(author, "->") {
			return true
		}
	}
	return false
}

func readConversationSSESummary(reader io.Reader, delta func(string) error, requireText bool, created func(string) error) (string, string, SSESummary, error) {
	summary := SSESummary{Events: map[string]int{}, Authors: map[string]int{}}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 32*1024*1024)
	conversationID, current, messageID := "", "", ""
	eventCounts := summary.Events
	channels := map[string]bool{}
	upstreamError := ""
	started, createdSent := false, false
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		value := strings.TrimPrefix(line, "data: ")
		if value == "[DONE]" {
			break
		}
		var event map[string]any
		if json.Unmarshal([]byte(value), &event) != nil {
			eventCounts["invalid_json"]++
			continue
		}
		eventType, _ := event["type"].(string)
		if eventType == "" {
			eventType = "event"
			if event["v"] != nil {
				eventType = "delta"
			}
		}
		eventCounts[eventType]++
		recordSSEAuthor(event, summary.Authors)
		if moderation := sseModeration(event); moderation != "" {
			summary.Moderation = moderation
		}
		if value := event["error"]; value != nil {
			upstreamError = fmt.Sprint(value)
		} else if value := event["error_code"]; value != nil {
			upstreamError = fmt.Sprint(value)
		}
		if id, ok := event["conversation_id"].(string); ok {
			conversationID = id
		}
		if nested, ok := event["v"].(map[string]any); ok {
			if id, ok := nested["conversation_id"].(string); ok {
				conversationID = id
			}
		}
		if !createdSent && conversationID != "" {
			createdSent = true
			if created != nil {
				if err := created(conversationID); err != nil {
					return conversationID, messageID, summary, err
				}
			}
		}
		text := current
		message := assistantMessage(event)
		if message != nil {
			channels[fmt.Sprint(message["channel"])] = true
			id, _ := message["id"].(string)
			status, _ := message["status"].(string)
			if !started && (message["end_turn"] == true || strings.HasPrefix(status, "finished")) {
				continue
			}
			if messageID != "" && id != "" && id != messageID {
				continue
			}
			started = true
			if messageID == "" {
				messageID = id
			}
			if value := messageText(message); value != "" {
				text = value
			}
		} else if started {
			text = applyConversationTextPatch(event, current)
		} else {
			continue
		}
		if text == current {
			continue
		}
		next := text
		if strings.HasPrefix(text, current) {
			next = strings.TrimPrefix(text, current)
		}
		current = text
		if next != "" && delta != nil {
			if err := delta(next); err != nil {
				return conversationID, messageID, summary, err
			}
		}
	}
	summary.UpstreamError, summary.Text = upstreamError, current != ""
	if err := scanner.Err(); err != nil {
		return conversationID, messageID, summary, err
	}
	// 生图请求不要求助手文字，但上游在流里报错、且没有调用任何工具时，这轮不会
	// 再有结果：直接返回错误，而不是让调用方去轮询一个空会话。注意上游在成功出图
	// 的流里也可能带错误（如"消息过长"），所以只有没调用工具时才判失败。
	if current == "" && !requireText && upstreamError != "" && !summary.InvokedTool() {
		return conversationID, messageID, summary, fmt.Errorf("%w：%s（conversation_id=%s, events=%v）", ErrImageToolNotCalled, upstreamError, defaultConversationID(conversationID), eventCounts)
	}
	if current == "" && requireText {
		return conversationID, messageID, summary, fmt.Errorf("ChatGPT SSE completed without assistant text: conversation_id=%s, events=%v, assistant_channels=%v, upstream_error=%s", defaultConversationID(conversationID), eventCounts, channels, defaultUpstreamError(upstreamError))
	}
	return conversationID, messageID, summary, nil
}

// recordSSEAuthor 统计事件里出现的消息作者，格式为 角色[/作者名][->接收方]。
func recordSSEAuthor(event map[string]any, authors map[string]int) {
	candidates := []map[string]any{event}
	if value, ok := event["v"].(map[string]any); ok {
		candidates = append(candidates, value)
	}
	for _, candidate := range candidates {
		message, _ := candidate["message"].(map[string]any)
		author, _ := message["author"].(map[string]any)
		role, _ := author["role"].(string)
		if role == "" {
			continue
		}
		key := role
		if name, _ := author["name"].(string); name != "" {
			key += "/" + name
		}
		if recipient, _ := message["recipient"].(string); recipient != "" && recipient != "all" {
			key += "->" + recipient
		}
		authors[key]++
	}
}

// sseModeration 提取审核事件的结论（被拦截时返回 blocked）。
func sseModeration(event map[string]any) string {
	response, ok := event["moderation_response"].(map[string]any)
	if !ok {
		return ""
	}
	if response["blocked"] == true {
		return "blocked"
	}
	if response["flagged"] == true {
		return "flagged"
	}
	return ""
}

func imageMetadata(data []byte) (int, int, string, error) {
	metadata, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, "", err
	}
	if format == "jpg" {
		format = "jpeg"
	}
	return metadata.Width, metadata.Height, "image/" + format, nil
}

func defaultConversationID(value string) string {
	if value == "" {
		return "unknown"
	}
	return value
}

func defaultUpstreamError(value string) string {
	if value == "" {
		return "none"
	}
	return value
}

func assistantMessage(event map[string]any) map[string]any {
	candidates := []map[string]any{event}
	if value, ok := event["v"].(map[string]any); ok {
		candidates = append(candidates, value)
	}
	for _, candidate := range candidates {
		message, _ := candidate["message"].(map[string]any)
		author, _ := message["author"].(map[string]any)
		metadata, _ := message["metadata"].(map[string]any)
		recipient, _ := message["recipient"].(string)
		channel, _ := message["channel"].(string)
		if author["role"] == "assistant" && (metadata["is_visually_hidden_from_conversation"] != true || channel == "final") && (recipient == "" || recipient == "all") && (channel == "" || channel == "final") {
			return message
		}
	}
	return nil
}

func messageText(message map[string]any) string {
	content, _ := message["content"].(map[string]any)
	parts, _ := content["parts"].([]any)
	result := strings.Builder{}
	for _, part := range parts {
		if text, ok := part.(string); ok {
			result.WriteString(text)
		}
	}
	if result.Len() == 0 {
		if text, ok := content["text"].(string); ok {
			result.WriteString(text)
		}
	}
	return result.String()
}

func applyConversationTextPatch(event map[string]any, current string) string {
	if event["p"] == "/message/content/parts/0" {
		value, _ := event["v"].(string)
		if event["o"] == "replace" {
			return value
		}
		return current + value
	}
	if value, ok := event["v"].(string); ok && event["p"] == nil && event["o"] == nil {
		return current + value
	}
	if values, ok := event["v"].([]any); ok {
		for _, raw := range values {
			if operation, ok := raw.(map[string]any); ok {
				current = applyConversationTextPatch(operation, current)
			}
		}
	}
	return current
}
