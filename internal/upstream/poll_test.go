package upstream

import (
	"context"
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
	}))
	defer server.Close()

	_, err := newPollClient(server.URL, &diagnosticRecorder{}).PollImagesFor(context.Background(), "conv", 5*time.Second)
	if err != ErrTokenInvalidated || calls.Load() != 1 {
		t.Fatalf("err = %v, calls = %d", err, calls.Load())
	}
}
