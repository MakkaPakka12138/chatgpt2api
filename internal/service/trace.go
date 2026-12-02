package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"maps"
	"strings"
	"sync"
	"time"

	chatgpt "github.com/basketikun/chatgpt2api/internal/upstream"
	"github.com/google/uuid"
)

const maxTraceSteps = 16

// NetworkTrace 汇总一次调用中每次上游尝试的连接诊断：账号（邮箱或不可逆编号）、
// 代理来源与无凭据地址、各 HTTP 步骤的目标/状态/耗时、失败阶段和重试动作。
// 不记录请求头、Cookie、代理密码、完整 token 或请求/响应正文。
type NetworkTrace struct {
	mu        sync.Mutex
	RequestID string
	attempts  []map[string]any
}

func NewNetworkTrace() *NetworkTrace {
	return &NetworkTrace{RequestID: strings.ReplaceAll(uuid.NewString(), "-", "")}
}

// TraceAttempt 是一次上游尝试，同时实现 upstream.Tracer 记录 HTTP 步骤。
type TraceAttempt struct {
	trace   *NetworkTrace
	index   int
	started time.Time
}

var _ chatgpt.Tracer = (*TraceAttempt)(nil)

func (t *NetworkTrace) StartAttempt(token string) *TraceAttempt {
	t.mu.Lock()
	defer t.mu.Unlock()
	accountID := "anonymous"
	if token != "" {
		sum := sha256.Sum256([]byte(token))
		accountID = hex.EncodeToString(sum[:])[:12]
	}
	now := time.Now()
	t.attempts = append(t.attempts, map[string]any{"attempt": len(t.attempts) + 1, "account_id": accountID, "started_at": now.UTC().Format(time.RFC3339Nano), "status": "running", "steps": []map[string]any{}})
	return &TraceAttempt{trace: t, index: len(t.attempts) - 1, started: now}
}

func (t *NetworkTrace) Len() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.attempts)
}

// Fields 返回写入调用日志的 request_id 与 network_trace。
func (t *NetworkTrace) Fields() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	result := map[string]any{"request_id": t.RequestID}
	if len(t.attempts) == 0 {
		return result
	}
	data, _ := json.Marshal(t.attempts)
	var attempts []any
	json.Unmarshal(data, &attempts)
	last, _ := t.attempts[len(t.attempts)-1]["status"].(string)
	result["network_trace"] = map[string]any{"attempts": attempts, "retry_count": len(t.attempts) - 1, "recovered": len(t.attempts) > 1 && last == "success"}
	return result
}

func (a *TraceAttempt) Set(values map[string]any) {
	a.trace.mu.Lock()
	defer a.trace.mu.Unlock()
	maps.Copy(a.trace.attempts[a.index], values)
}

func (a *TraceAttempt) Get(key string) any {
	a.trace.mu.Lock()
	defer a.trace.mu.Unlock()
	return a.trace.attempts[a.index][key]
}

func (a *TraceAttempt) Step(stage string, method string, target string) func(int, error) {
	started := time.Now()
	a.trace.mu.Lock()
	attempt := a.trace.attempts[a.index]
	attempt["stage"] = stage
	steps := attempt["steps"].([]map[string]any)
	step := map[string]any{"stage": stage, "method": method, "target": target}
	recorded := len(steps) < maxTraceSteps
	if recorded {
		attempt["steps"] = append(steps, step)
	}
	a.trace.mu.Unlock()
	return func(status int, err error) {
		a.trace.mu.Lock()
		defer a.trace.mu.Unlock()
		step["duration_ms"] = time.Since(started).Milliseconds()
		if status > 0 {
			step["http_status"] = status
		}
		if err != nil {
			step["error_category"] = chatgpt.ErrorCategory(err)
		}
	}
}

// Finish 记录结束时间和整个尝试耗时，并输出 text_upstream_attempt 容器日志。
func (a *TraceAttempt) Finish(requestID string) {
	a.trace.mu.Lock()
	attempt := a.trace.attempts[a.index]
	if attempt["status"] == "running" {
		attempt["status"] = "cancelled"
	}
	attempt["duration_ms"] = time.Since(a.started).Milliseconds()
	attempt["ended_at"] = time.Now().UTC().Format(time.RFC3339Nano)
	event := maps.Clone(attempt)
	a.trace.mu.Unlock()
	delete(event, "steps")
	event["event"], event["request_id"] = "text_upstream_attempt", requestID
	data, _ := json.Marshal(event)
	log.Print(string(data))
}
