package service

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/basketikun/chatgpt2api/internal/repository"
	chatgpt "github.com/basketikun/chatgpt2api/internal/upstream"
)

const referenceCleanupMaxAttempts = 3

// ReferenceCleanup 持久化待删除的参考图会话：只有会话涉及的文件已不在上传缓存、
// 也没有生成请求持有时才删除。网络失败最多尝试 3 次，重启后重新开始处理；
// 账号异常、禁用或 token 失效时会话已无法删除，任务直接放弃。
type ReferenceCleanup struct {
	repo     *repository.Repository
	accounts *AccountService
	proxy    *ProxyService
	sweep    sync.Mutex
	now      func() time.Time
	delete   func(ctx context.Context, email string, conversationID string) error
}

func NewReferenceCleanup(repo *repository.Repository, accounts *AccountService, proxy *ProxyService) *ReferenceCleanup {
	cleanup := &ReferenceCleanup{repo: repo, accounts: accounts, proxy: proxy, now: time.Now}
	cleanup.delete = cleanup.deleteConversation
	return cleanup
}

func (c *ReferenceCleanup) Defer(ctx context.Context, email string, conversationID string, fileIDs []string) {
	unique := []string{}
	seen := map[string]bool{}
	for _, id := range fileIDs {
		if id != "" && !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	if err := c.repo.SaveReferenceCleanupJob(ctx, repository.ReferenceCleanupJob{Email: email, ConversationID: conversationID, FileIDs: unique}); err != nil {
		log.Printf(`{"event":"reference_conversation_cleanup_schedule_failed","conversation_id":%q}`, conversationID)
	}
}

func (c *ReferenceCleanup) deleteConversation(ctx context.Context, email string, conversationID string) error {
	account, err := c.repo.AccountByEmail(ctx, email)
	if errors.Is(err, repository.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if account.Status == repository.StatusAbnormal || account.Status == repository.StatusDisabled {
		return &cleanupAbandonedError{reason: "account " + account.Status}
	}
	err = chatgpt.NewOpenAIBackendAPI(account.AccessToken, c.proxy.AccountProxy(account), c.proxy, c.proxy.config).WithAccountID(account.AccountID).DeleteConversation(ctx, conversationID)
	var httpErr *chatgpt.UpstreamHTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
		return nil
	}
	if errors.Is(err, chatgpt.ErrTokenInvalidated) {
		return &cleanupAbandonedError{reason: "token invalidated", status: http.StatusUnauthorized}
	}
	return err
}

// cleanupAbandonedError 表示该会话已无法再删除（账号异常/禁用或 token 失效），
// 重试没有意义，任务直接放弃。
type cleanupAbandonedError struct {
	reason string
	status int
}

func (e *cleanupAbandonedError) Error() string { return e.reason }

// Sweep 处理所有到期且文件不再受保护的任务；同一时间只允许一个清理过程。
func (c *ReferenceCleanup) Sweep(ctx context.Context) {
	if !c.sweep.TryLock() {
		return
	}
	defer c.sweep.Unlock()
	jobs, err := c.repo.ReferenceCleanupJobs(ctx)
	if err != nil {
		return
	}
	now := float64(c.now().Unix())
	for _, job := range jobs {
		if job.Attempts >= referenceCleanupMaxAttempts || job.NextAttempt > now {
			continue
		}
		if c.accounts.References().Protected(job.Email, job.FileIDs) {
			continue
		}
		err := c.delete(ctx, job.Email, job.ConversationID)
		var abandoned *cleanupAbandonedError
		if errors.As(err, &abandoned) {
			c.repo.DeleteReferenceCleanupJob(ctx, job.ID)
			log.Printf(`{"event":"reference_conversation_cleanup_abandoned","conversation_id":%q,"status":%d,"reason":%q}`, job.ConversationID, abandoned.status, abandoned.reason)
			continue
		}
		if err != nil {
			job.Attempts++
			job.NextAttempt = now + float64(30*job.Attempts)
			c.repo.SaveReferenceCleanupJob(ctx, job)
			log.Printf(`{"event":"reference_conversation_cleanup_failed","conversation_id":%q,"attempts":%d,"status":%d,"error":%q}`, job.ConversationID, job.Attempts, cleanupErrorStatus(err), cleanupErrorReason(err))
			continue
		}
		c.repo.DeleteReferenceCleanupJob(ctx, job.ID)
	}
}

const cleanupErrorMaxLen = 200

// cleanupErrorStatus 返回上游 HTTP 状态码，未到达 HTTP 层时为 0。
func cleanupErrorStatus(err error) int {
	var httpErr *chatgpt.UpstreamHTTPError
	if errors.As(err, &httpErr) {
		return httpErr.StatusCode
	}
	if errors.Is(err, chatgpt.ErrTokenInvalidated) {
		return http.StatusUnauthorized
	}
	return 0
}

// cleanupErrorReason 给出截断后的失败原因：上游错误取响应体开头，其余取错误文本。
func cleanupErrorReason(err error) string {
	reason := err.Error()
	var httpErr *chatgpt.UpstreamHTTPError
	if errors.As(err, &httpErr) {
		reason = strings.Join(strings.Fields(httpErr.Body), " ")
	}
	if runes := []rune(reason); len(runes) > cleanupErrorMaxLen {
		reason = string(runes[:cleanupErrorMaxLen]) + "..."
	}
	return reason
}

// Run 启动时重置计数（上传缓存已随重启清空），之后每 5 秒检查一次。
func (c *ReferenceCleanup) Run(ctx context.Context) {
	c.repo.ResetReferenceCleanupJobs(ctx)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		c.Sweep(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
