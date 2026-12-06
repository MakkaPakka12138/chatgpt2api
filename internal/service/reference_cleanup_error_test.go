package service

import (
	"errors"
	"strings"
	"testing"

	chatgpt "github.com/basketikun/chatgpt2api/internal/upstream"
)

func TestCleanupErrorReason(t *testing.T) {
	httpErr := &chatgpt.UpstreamHTTPError{Context: "/backend-api/conversation/x", StatusCode: 405, Body: "{\"detail\":\n  \"Method Not Allowed\"}"}
	if got := cleanupErrorStatus(httpErr); got != 405 {
		t.Fatalf("status = %d", got)
	}
	if got := cleanupErrorReason(httpErr); got != `{"detail": "Method Not Allowed"}` {
		t.Fatalf("reason = %q", got)
	}
	if got := cleanupErrorStatus(chatgpt.ErrTokenInvalidated); got != 401 {
		t.Fatalf("token status = %d", got)
	}
	long := cleanupErrorReason(errors.New(strings.Repeat("错", 300)))
	if !strings.HasSuffix(long, "...") || len([]rune(long)) != cleanupErrorMaxLen+3 {
		t.Fatalf("long reason not truncated: %d runes", len([]rune(long)))
	}
}
