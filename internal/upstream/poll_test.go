package upstream

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
)

const pollImageConversation = `{"messages":[{"author":{"role":"user"},"content":{"content_type":"text","parts":["draw"]}},{"author":{"role":"tool","name":"image_gen"},"status":"finished_successfully","content":{"content_type":"multimodal_text","parts":[{"content_type":"image_asset_pointer","asset_pointer":"sediment://file_img1","metadata":{"generation":{"gen_id":"g"}}}]}}]}`

const pollPendingConversation = `{"messages":[{"author":{"role":"user"},"content":{"content_type":"text","parts":["draw"]}},{"author":{"role":"assistant"},"status":"finished_successfully","end_turn":true,"content":{"content_type":"text","parts":["I can't help with that request."]}}]}`

type diagnosticRecorder struct {
	mu     sync.Mutex
	events []string
	detail []map[string]any
}

func (r *diagnosticRecorder) record(event string, detail map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events, r.detail = append(r.events, event), append(r.detail, detail)
}

func newPollClient(serverURL string, recorder *diagnosticRecorder) *OpenAIBackendAPI {
	client := NewOpenAIBackendAPI("token", "", prepareProvider{}, &config.Config{})
	client.baseURL = serverURL
	client.options.ImagePollIntervalSeconds = 0.05
	return client.WithDiagnostics(recorder.record)
}

// 429 时按 Retry-After 退避后继续轮询同一个会话，不回退单数接口，也不判失败。
func TestPollBacksOffOnRateLimit(t *testing.T) {
	var plural, singular atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/backend-api/conversation/") {
			singular.Add(1)
		}
		if plural.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"detail":"Too many requests"}`))
			return
		}
		_, _ = w.Write([]byte(pollImageConversation))
	}))
	defer server.Close()

	recorder := &diagnosticRecorder{}
	started := time.Now()
	ids, err := newPollClient(server.URL, recorder).PollImagesFor(context.Background(), "conv", 10*time.Second)
	if err != nil || len(ids) != 1 || ids[0] != "file_img1" {
		t.Fatalf("ids = %v, err = %v", ids, err)
	}
	if elapsed := time.Since(started); elapsed < 900*time.Millisecond {
		t.Fatalf("did not honour Retry-After: %v", elapsed)
	}
	if singular.Load() != 0 {
		t.Fatalf("fell back to the singular endpoint on 429: %d", singular.Load())
	}
	if !strings.Contains(strings.Join(recorder.events, ","), "轮询被限流") {
		t.Fatalf("events = %v", recorder.events)
	}
}

// 超时未出图时记录会话快照，能看到上游最后回了什么。
func TestPollTimeoutRecordsSnapshot(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(pollPendingConversation))
	}))
	defer server.Close()

	recorder := &diagnosticRecorder{}
	_, err := newPollClient(server.URL, recorder).PollImagesFor(context.Background(), "conv", 300*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "生图超时") {
		t.Fatalf("err = %v", err)
	}
	last := recorder.detail[len(recorder.detail)-1]
	if recorder.events[len(recorder.events)-1] != "轮询未取到图片" || !strings.Contains(snapshotLine(last["last_snapshot"].([]map[string]any)), "can't help") {
		t.Fatalf("last event = %s %v", recorder.events[len(recorder.events)-1], last)
	}
	// 会话没变化时只记录一次状态快照
	states := 0
	for _, event := range recorder.events {
		if event == "轮询会话状态" {
			states++
		}
	}
	if states != 1 {
		t.Fatalf("state snapshots = %d, want 1", states)
	}
}

// 401 立即返回，不继续轮询。
func TestPollStopsOnTokenInvalidated(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":{"code":"token_revoked"}}`))
	}))
	defer server.Close()

	_, err := newPollClient(server.URL, &diagnosticRecorder{}).PollImagesFor(context.Background(), "conv", 5*time.Second)
	if !errors.Is(err, ErrTokenInvalidated) || calls.Load() != 1 {
		t.Fatalf("err = %v, calls = %d", err, calls.Load())
	}
	// 失效错误保留上游原文，便于区分封号与授权撤销
	if !strings.Contains(err.Error(), "token_revoked") {
		t.Fatalf("upstream body lost: %v", err)
	}
}

const pollUserOnlyConversation = `{"messages":[{"author":{"role":"user"},"status":"finished_successfully","content":{"content_type":"multimodal_text","parts":["draw"]}}]}`

// 会话里一直只有用户消息：超过 pollNoResponseLimit 即停止，不再轮询到超时或被限流。
func TestPollStopsWhenUpstreamNeverResponds(t *testing.T) {
	previous := pollNoResponseLimit
	pollNoResponseLimit = 200 * time.Millisecond
	defer func() { pollNoResponseLimit = previous }()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(pollUserOnlyConversation))
	}))
	defer server.Close()

	started := time.Now()
	_, err := newPollClient(server.URL, &diagnosticRecorder{}).PollImagesFor(context.Background(), "conv", 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "上游未开始生成") {
		t.Fatalf("err = %v", err)
	}
	if time.Since(started) > 2*time.Second {
		t.Fatalf("kept polling for %v", time.Since(started))
	}
}

// 生图请求：流里有上游错误且没有任何助手/工具消息时返回错误，而不是当作成功。
func TestImageStreamErrorIsReturned(t *testing.T) {
	stream := "data: {\"type\":\"input_message\",\"conversation_id\":\"c1\",\"input_message\":{\"author\":{\"role\":\"user\"}}}\n\n" +
		"data: {\"type\":\"error\",\"conversation_id\":\"c1\",\"error\":\"Too many images in one request\"}\n\n" +
		"data: [DONE]\n\n"
	id, _, summary, err := readConversationSSESummary(strings.NewReader(stream), nil, false, nil)
	if err == nil || !strings.Contains(err.Error(), "Too many images") || id != "c1" {
		t.Fatalf("id = %q, err = %v", id, err)
	}
	if summary.UpstreamError == "" || summary.Events["error"] != 1 {
		t.Fatalf("summary = %+v", summary)
	}
}

// 生图请求：流里出现了工具调用（正常异步生图），即使没有助手文字也不报错，并记录作者。
func TestImageStreamWithToolCallSucceeds(t *testing.T) {
	stream := "data: {\"v\":{\"conversation_id\":\"c2\",\"message\":{\"author\":{\"role\":\"assistant\"},\"recipient\":\"t2uay3k.sj1i4kz\",\"status\":\"finished_successfully\",\"content\":{\"content_type\":\"code\",\"text\":\"{}\"}}}}\n\n" +
		"data: {\"v\":{\"conversation_id\":\"c2\",\"message\":{\"author\":{\"role\":\"tool\",\"name\":\"t2uay3k.sj1i4kz\"},\"status\":\"in_progress\",\"metadata\":{\"image_gen_async\":true},\"content\":{\"content_type\":\"text\",\"parts\":[\"Processing image\"]}}}}\n\n" +
		"data: [DONE]\n\n"
	id, _, summary, err := readConversationSSESummary(strings.NewReader(stream), nil, false, nil)
	if err != nil || id != "c2" {
		t.Fatalf("id = %q, err = %v", id, err)
	}
	if summary.Authors["assistant->t2uay3k.sj1i4kz"] != 1 || summary.Authors["tool/t2uay3k.sj1i4kz"] != 1 {
		t.Fatalf("authors = %v", summary.Authors)
	}
}

// 流里有上游错误、助手消息也有，但没调用工具：同样判失败（线上"消息过长"且未出图的情况）。
func TestImageStreamErrorWithoutToolCallIsReturned(t *testing.T) {
	stream := "data: {\"v\":{\"conversation_id\":\"c3\",\"message\":{\"author\":{\"role\":\"system\"},\"content\":{\"content_type\":\"text\",\"parts\":[\"\"]}}}}\n\n" +
		"data: {\"v\":{\"conversation_id\":\"c3\",\"message\":{\"author\":{\"role\":\"assistant\"},\"status\":\"in_progress\",\"content\":{\"content_type\":\"text\",\"parts\":[\"\"]}}}}\n\n" +
		"data: {\"type\":\"error\",\"conversation_id\":\"c3\",\"error\":\"你提交的消息过长，请编辑后重新发送。\"}\n\n" +
		"data: [DONE]\n\n"
	_, _, summary, err := readConversationSSESummary(strings.NewReader(stream), nil, false, nil)
	if err == nil || !strings.Contains(err.Error(), "消息过长") || summary.InvokedTool() {
		t.Fatalf("err = %v, authors = %v", err, summary.Authors)
	}
}

// 成功出图的流里也可能带"消息过长"：调用了工具就不能判失败。
func TestImageStreamErrorWithToolCallIsTolerated(t *testing.T) {
	stream := "data: {\"v\":{\"conversation_id\":\"c4\",\"message\":{\"author\":{\"role\":\"assistant\"},\"recipient\":\"t2uay3k.sj1i4kz\",\"content\":{\"content_type\":\"code\",\"text\":\"{}\"}}}}\n\n" +
		"data: {\"type\":\"error\",\"conversation_id\":\"c4\",\"error\":\"你提交的消息过长，请编辑后重新发送。\"}\n\n" +
		"data: [DONE]\n\n"
	_, _, summary, err := readConversationSSESummary(strings.NewReader(stream), nil, false, nil)
	if err != nil || !summary.InvokedTool() || summary.UpstreamError == "" {
		t.Fatalf("err = %v, summary = %+v", err, summary)
	}
}
