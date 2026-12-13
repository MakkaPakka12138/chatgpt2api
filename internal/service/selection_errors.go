package service

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	chatgpt "github.com/basketikun/chatgpt2api/internal/upstream"
)

// AccountSelectionError 是选号阶段的公开错误；Selection 只写入管理员日志。
type AccountSelectionError struct {
	Message      string
	Status       int
	Code         string
	Selection    map[string]any
	AccountEmail string
}

func (e *AccountSelectionError) Error() string { return e.Message }

func (e *AccountSelectionError) ErrorType() string {
	if e.Code == "insufficient_quota" {
		return "insufficient_quota"
	}
	return "server_error"
}

func noAvailableImageAccount(references bool, filter string) *AccountSelectionError {
	scope := "可用的"
	if filter != "" {
		scope = "符合 " + filter + " 条件的"
	}
	message := "没有" + scope + "生图账号，请检查账号状态和图片额度。"
	if references {
		message += "使用新参考图时，会优先选择上传额度至少剩余 20 次的账号；低额度账号会在没有其他可用账号时最后兜底尝试，剩余上传次数不足时可能触发上游上传上限。"
	}
	return &AccountSelectionError{Message: message, Status: 429, Code: "insufficient_quota"}
}

func validationSelectionError(attempts int, failures []map[string]any) *AccountSelectionError {
	last := failures[len(failures)-1]
	email, _ := last["account_email"].(string)
	return &AccountSelectionError{
		Message:      fmt.Sprintf("生图前账号验证失败：已检查 %d 个账号，其中 %d 个验证出错；最后原因：%s。请稍后重试，管理员可在日志详情查看具体原因。", attempts, len(failures), last["reason"]),
		Status:       502,
		Code:         "account_validation_failed",
		Selection:    map[string]any{"attempted_accounts": attempts, "validation_failed": len(failures), "errors": failures},
		AccountEmail: email,
	}
}

// onlyInvalidatedAccounts 判断验证失败是否全是账号登录已失效：这些账号在验证时已被移入异常列表，
// 剩下的情况等同于没有可用账号，任务应回到队列等补号，而不是报验证失败。
func onlyInvalidatedAccounts(failures []map[string]any) bool {
	if len(failures) == 0 {
		return false
	}
	for _, failure := range failures {
		if failure["category"] != "authentication" {
			return false
		}
	}
	return true
}

func selectionExhausted(attempts int) *AccountSelectionError {
	return &AccountSelectionError{
		Message:   fmt.Sprintf("已检查 %d 个账号，仍未找到符合条件的生图账号，已达到本次检查上限。请稍后重试。", attempts),
		Status:    503,
		Code:      "account_selection_exhausted",
		Selection: map[string]any{"attempted_accounts": attempts, "validation_failed": 0, "errors": []any{}},
	}
}

var (
	redactJWT       = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+|eyJ[A-Za-z0-9_.-]{15,}`)
	redactBearer    = regexp.MustCompile(`(?i)\bBearer\s+[^\s,;"'<>]+`)
	redactSecretKey = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{12,}`)
	redactURLUser   = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^\s/@]+@`)
	redactQuery     = regexp.MustCompile(`(?i)([?&](?:access_token|refresh_token|api[_-]?key|password|token)=)[^\s&]+`)
	redactField     = regexp.MustCompile(`(?i)(["']?(?:access_token|refresh_token|prepare_token|proof_token|turnstile_token|password|cookie|authorization)["']?\s*[:=]\s*)["']?[^\s,}"']+`)
	httpStatusText  = regexp.MustCompile(`(?i)\b(?:HTTP(?:/\d(?:\.\d)?)?|status(?:_code)?)\s*[:=]?\s*(\d{3})\b`)
)

// redactDiagnostic 去掉错误文本里的 token、密钥、代理凭据后截断。
func redactDiagnostic(value string, limit int, secrets ...string) string {
	for _, secret := range secrets {
		if secret != "" {
			value = strings.ReplaceAll(value, secret, "<redacted>")
		}
	}
	value = redactJWT.ReplaceAllString(value, "<redacted>")
	value = redactBearer.ReplaceAllString(value, "Bearer <redacted>")
	value = redactSecretKey.ReplaceAllString(value, "<redacted>")
	value = redactURLUser.ReplaceAllString(value, "${1}<redacted>@")
	value = redactQuery.ReplaceAllString(value, "${1}<redacted>")
	value = redactField.ReplaceAllString(value, "${1}<redacted>")
	if len(value) > limit {
		value = value[:limit]
	}
	return value
}

// validationDiagnostic 把验证错误归类为不含凭据的诊断信息。
func validationDiagnostic(err error, token string) map[string]any {
	message := redactDiagnostic(err.Error(), 2000, token)
	lower := strings.ToLower(message)
	status := 0
	var httpErr *chatgpt.UpstreamHTTPError
	if errors.As(err, &httpErr) {
		status = httpErr.StatusCode
	} else if match := httpStatusText.FindStringSubmatch(message); match != nil {
		status, _ = strconv.Atoi(match[1])
	}
	category, reason := "validation", "上游账号验证出错"
	switch {
	case status == 401 || errors.Is(err, chatgpt.ErrTokenInvalidated) || strings.Contains(lower, "token invalidated") || strings.Contains(lower, "token_invalidated"):
		category, reason = "authentication", "账号登录已失效"
	case status == 403:
		category, reason = "http_error", "上游拒绝访问（HTTP 403）"
	case status == 429:
		category, reason = "rate_limit", "上游请求过于频繁（HTTP 429）"
	case status > 0:
		category, reason = "http_error", fmt.Sprintf("上游返回 HTTP %d", status)
	default:
		switch chatgpt.ErrorCategory(err) {
		case "timeout":
			category, reason = "timeout", "连接上游超时"
		case "tls_connect", "certificate_verify":
			category, reason = "tls", "安全连接失败"
		case "proxy_connect":
			category, reason = "proxy_connection", "代理连接失败"
		case "dns_failed", "connect_failed", "connection_reset":
			category, reason = "connection", "连接上游失败"
		}
	}
	result := map[string]any{"error_type": fmt.Sprintf("%T", err), "error": message, "reason": reason, "category": category}
	if status > 0 {
		result["upstream_status"] = status
	}
	return result
}
