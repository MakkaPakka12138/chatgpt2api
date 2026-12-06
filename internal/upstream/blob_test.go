package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/basketikun/chatgpt2api/internal/config"
)

// 第一次 PUT 时服务端直接断开连接（模拟复用连接被对端重置），应换新连接重试成功。
func TestPutBlobRetriesDroppedConnection(t *testing.T) {
	var attempts atomic.Int32
	var received atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
		body, _ := io.ReadAll(r.Body)
		received.Store(string(body))
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	client := NewOpenAIBackendAPI("token", "", prepareProvider{}, &config.Config{})
	if err := client.putBlob(context.Background(), server.URL+"/raw?sig=secret", []byte("image-bytes"), "image/png"); err != nil {
		t.Fatalf("putBlob: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
	if received.Load() != "image-bytes" {
		t.Fatalf("retried body = %q, want full payload", received.Load())
	}
}

// 4xx（如 SAS 过期）不是连接问题，不应重试。
func TestPutBlobDoesNotRetryClientError(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()

	client := NewOpenAIBackendAPI("token", "", prepareProvider{}, &config.Config{})
	if err := client.putBlob(context.Background(), server.URL+"/raw?sig=secret", []byte("x"), "image/png"); err == nil {
		t.Fatal("putBlob succeeded, want 403 error")
	}
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d, want 1", attempts.Load())
	}
}

// 连接层错误里的地址不应带 SAS 签名。
func TestBlobErrorRedactsSignature(t *testing.T) {
	err := redactURLError(&url.Error{Op: "Put", URL: "https://blob.example/files/1/raw?se=x&sig=secret", Err: errors.New("stream error: stream ID 5; PROTOCOL_ERROR")})
	message := err.Error()
	if strings.Contains(message, "secret") || !strings.Contains(message, "https://blob.example/files/1/raw") || !strings.Contains(message, "PROTOCOL_ERROR") {
		t.Fatalf("redacted error = %q", message)
	}
}

// 删除会话按网页端方式发 PATCH /backend-api/conversation/{id}，is_visible=false。
func TestDeleteConversationHidesConversation(t *testing.T) {
	var method, path, route string
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path, route = r.Method, r.URL.Path, r.Header.Get("X-OpenAI-Target-Route")
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer server.Close()

	client := NewOpenAIBackendAPI("token", "", prepareProvider{}, &config.Config{})
	client.baseURL = server.URL
	if err := client.DeleteConversation(context.Background(), "conv-1"); err != nil {
		t.Fatalf("DeleteConversation: %v", err)
	}
	if method != http.MethodPatch || path != "/backend-api/conversation/conv-1" {
		t.Fatalf("request = %s %s", method, path)
	}
	if route != "/backend-api/conversation/{conversation_id}" {
		t.Fatalf("target route = %q", route)
	}
	if body["is_visible"] != false {
		t.Fatalf("body = %v", body)
	}
}
