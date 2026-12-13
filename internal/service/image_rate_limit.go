package service

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/basketikun/chatgpt2api/internal/repository"
	chatgpt "github.com/basketikun/chatgpt2api/internal/upstream"
)

// imageRateLimitDefaultCooldown 是上游没给 Retry-After 时的生图暂停时长。
// 免费账号的限制是“每小时消息数”，按一小时暂停，避免冷却结束立刻又撞上限。
const imageRateLimitDefaultCooldown = time.Hour

// imageConversationRateLimited 判断生图对话是否被上游按频率限流（/f/conversation 返回 429）。
// 文件上传接口的 429 由上传额度逻辑单独处理，不在这里。
func imageConversationRateLimited(err error) (*chatgpt.UpstreamHTTPError, bool) {
	var httpErr *chatgpt.UpstreamHTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusTooManyRequests {
		return nil, false
	}
	if httpErr.Context != "/backend-api/f/conversation" {
		return nil, false
	}
	return httpErr, true
}

// imageBlocked 判断账号是否处于生图限流暂停期。
func imageBlocked(account repository.Account, now time.Time) bool {
	until, ok := parseAccountTime(account.ImageBlockedUntil)
	return ok && until.After(now)
}

// MarkImageLimited 在生图对话被上游限流时暂停该账号的生图调度，到期后自动恢复。
func (s *AccountService) MarkImageLimited(ctx context.Context, token string, message string, retryAfter time.Duration) time.Duration {
	email := tokenEmail(token)
	if retryAfter <= 0 {
		retryAfter = imageRateLimitDefaultCooldown
	}
	until := time.Now().Add(retryAfter).UTC().Format(time.RFC3339)
	if _, err := s.repo.UpdateAccount(ctx, email, map[string]any{"image_blocked_until": until, "image_last_error": redactDiagnostic(message, 500, token)}); err == nil {
		s.accountLog(ctx, "生图被上游限流，暂停该账号的生图调度", map[string]any{"token": tokenID(token), "account_email": email, "retry_after_seconds": int(retryAfter.Seconds())})
	}
	return retryAfter
}

// imageTaskWaitsForAccount 判断异步生图任务失败后是否回到队列等待新账号：缺号、可用账号都被上游限流，
// 或可用账号的上传次数都用完（用完的账号已被标记上传冷却，调度和补号都不再计入，不会原地空转）。
// 验证时发现账号登录失效的情况，在选号阶段已按缺号（insufficient_quota）处理。
func imageTaskWaitsForAccount(code string) bool {
	return code == "insufficient_quota" || code == "account_rate_limited" || code == "file_upload_limit"
}
