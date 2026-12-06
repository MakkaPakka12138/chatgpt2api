package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/basketikun/chatgpt2api/internal/repository"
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

// 账号已异常时会话无法再删除：任务直接放弃，不调用上游、不留在队列里。
func TestReferenceCleanupAbandonsAbnormalAccount(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.add(t, "dead@example.com", repository.Account{Status: repository.StatusAbnormal})
	cleanup := NewReferenceCleanup(env.repo, env.accounts, env.proxy)
	cleanup.Defer(ctx, "dead@example.com", "conv-dead", nil)
	cleanup.Sweep(ctx)
	if jobs, _ := env.repo.ReferenceCleanupJobs(ctx); len(jobs) != 0 {
		t.Fatalf("jobs left = %d, want 0", len(jobs))
	}
}

// token 失效（401）同样放弃；其他错误照旧计入重试。
func TestReferenceCleanupAbandonsOnTokenInvalidated(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	cleanup := NewReferenceCleanup(env.repo, env.accounts, env.proxy)
	cleanup.delete = func(_ context.Context, _ string, conversationID string) error {
		if conversationID == "conv-401" {
			return &cleanupAbandonedError{reason: "token invalidated", status: 401}
		}
		return errors.New("connection reset")
	}
	cleanup.Defer(ctx, "a@example.com", "conv-401", nil)
	cleanup.Defer(ctx, "a@example.com", "conv-flaky", nil)
	cleanup.Sweep(ctx)
	jobs, _ := env.repo.ReferenceCleanupJobs(ctx)
	if len(jobs) != 1 || jobs[0].ConversationID != "conv-flaky" || jobs[0].Attempts != 1 {
		t.Fatalf("jobs = %+v, want only conv-flaky with 1 attempt", jobs)
	}
}

func TestImageToolNotCalledDetection(t *testing.T) {
	wrapped := &ImageError{Err: fmt.Errorf("%w：消息过长", chatgpt.ErrImageToolNotCalled), Status: 502, Code: "upstream_error"}
	if !imageToolNotCalled(wrapped) || !imageToolNotCalled(fmt.Errorf("x: %w", chatgpt.ErrImageToolNotCalled)) {
		t.Fatal("no-tool error not detected")
	}
	if imageToolNotCalled(&ImageError{Err: errors.New("ChatGPT 生图超时")}) {
		t.Fatal("timeout misdetected as no-tool")
	}
}
