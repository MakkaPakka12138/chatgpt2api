package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"

	http "github.com/bogdanfinn/fhttp"
)

// ErrTokenInvalidated 表示上游返回 401，访问令牌已失效。
var ErrTokenInvalidated = errors.New("token invalidated")

// TokenInvalidatedError 保留 401 时上游返回的原文，便于区分封号、授权撤销等原因；
// errors.Is(err, ErrTokenInvalidated) 仍然成立。
type TokenInvalidatedError struct {
	Context string
	Body    string
}

func (e *TokenInvalidatedError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("%s: %s: HTTP 401", ErrTokenInvalidated, e.Context)
	}
	return fmt.Sprintf("%s: %s: HTTP 401: %s", ErrTokenInvalidated, e.Context, e.Body)
}

func (e *TokenInvalidatedError) Unwrap() error { return ErrTokenInvalidated }

// tokenInvalidatedError 读取 401 响应原文（最多 2 KB）后关闭响应体。
func tokenInvalidatedError(context string, response *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(response.Body, 2048))
	response.Body.Close()
	return &TokenInvalidatedError{Context: strings.Split(context, "?")[0], Body: strings.TrimSpace(string(body))}
}

type UpstreamHTTPError struct {
	Context    string
	StatusCode int
	Body       string
	// RetryAfter 是响应头 Retry-After 的秒数；缺失或无法解析时为 0
	RetryAfter int
}

func (e *UpstreamHTTPError) Error() string {
	return fmt.Sprintf("%s failed: HTTP %d: %s", e.Context, e.StatusCode, e.Body)
}

func responseError(context string, response *http.Response) error {
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	retryAfter, _ := strconv.Atoi(strings.TrimSpace(response.Header.Get("Retry-After")))
	return &UpstreamHTTPError{Context: context, StatusCode: response.StatusCode, Body: string(body), RetryAfter: max(0, retryAfter)}
}

// UploadLimitError 表示文件上传额度耗尽，RetryAfter 是建议的冷却秒数。
type UploadLimitError struct {
	Message    string
	RetryAfter int
}

func (e *UploadLimitError) Error() string { return e.Message }

var uploadLimitSignals = []string{"upload_limit", "file_upload_limit", "file_upload_rate_limit", "file_uploads_limit", "file upload limit", "upload limit", "too many files", "文件上传上限", "上传次数上限"}
var uploadLimitMinutes = regexp.MustCompile(`(\d+)\s*(?:分钟|minutes?|mins?)`)

// AsUploadLimit 识别文件创建接口明确返回的上传上限或 429。冷却时长优先取
// Retry-After，其次取错误文本中的分钟数，都没有时保守按 1 小时。
func AsUploadLimit(err error) *UploadLimitError {
	var limit *UploadLimitError
	if errors.As(err, &limit) {
		return limit
	}
	var httpErr *UpstreamHTTPError
	if !errors.As(err, &httpErr) || !strings.HasPrefix(httpErr.Context, "/backend-api/files") {
		return nil
	}
	text := strings.ToLower(httpErr.Body)
	matched := httpErr.StatusCode == http.StatusTooManyRequests
	for _, signal := range uploadLimitSignals {
		matched = matched || strings.Contains(text, signal)
	}
	if !matched {
		return nil
	}
	seconds := httpErr.RetryAfter
	if seconds <= 0 {
		if match := uploadLimitMinutes.FindStringSubmatch(text); match != nil {
			minutes, _ := strconv.Atoi(match[1])
			seconds = minutes * 60
		}
	}
	if seconds <= 0 {
		seconds = 3600
	}
	return &UploadLimitError{Message: httpErr.Error(), RetryAfter: seconds}
}

// IsConnectionSetupError 判断请求是否在建立连接阶段失败（DNS、拒绝连接、代理握手、
// TLS 握手）。这类失败上游一定没有收到请求，重新提交是安全的；读取超时、连接重置
// 和 HTTP 状态错误不在此列。
func IsConnectionSetupError(err error) bool {
	if err == nil {
		return false
	}
	var httpErr *UpstreamHTTPError
	if errors.As(err, &httpErr) || errors.Is(err, ErrTokenInvalidated) {
		return false
	}
	message := strings.ToLower(err.Error())
	for _, fragment := range []string{"no such host", "lookup ", "connection refused", "network is unreachable", "no route to host", "proxyconnect", "proxy connect", "socks connect", "tls handshake", "handshake failure", "remote error: tls", "dial tcp"} {
		if strings.Contains(message, fragment) {
			return true
		}
	}
	return false
}

// ErrorCategory 给连接诊断一个稳定的分类，不包含任何凭据。
func ErrorCategory(err error) string {
	if err == nil {
		return ""
	}
	var httpErr *UpstreamHTTPError
	if errors.As(err, &httpErr) {
		if httpErr.StatusCode == http.StatusTooManyRequests {
			return "quota_limited"
		}
		return "http_error"
	}
	if errors.Is(err, ErrTokenInvalidated) {
		return "token_invalid"
	}
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "no such host") || strings.Contains(message, "lookup "):
		return "dns_failed"
	case strings.Contains(message, "tls handshake") || strings.Contains(message, "remote error: tls") || strings.Contains(message, "handshake failure"):
		return "tls_connect"
	case strings.Contains(message, "x509") || strings.Contains(message, "certificate"):
		return "certificate_verify"
	case strings.Contains(message, "proxyconnect") || strings.Contains(message, "proxy connect") || strings.Contains(message, "socks connect"):
		return "proxy_connect"
	case strings.Contains(message, "connection refused") || strings.Contains(message, "dial tcp") || strings.Contains(message, "no route to host") || strings.Contains(message, "network is unreachable"):
		return "connect_failed"
	case strings.Contains(message, "timeout") || strings.Contains(message, "deadline exceeded"):
		return "timeout"
	case strings.Contains(message, "connection reset") || strings.Contains(message, "eof") || strings.Contains(message, "broken pipe"):
		return "connection_reset"
	}
	return "other"
}

// IsTransportError 判断是否为未到达 HTTP 层的网络错误（可安全切换代理或重试）。
func IsTransportError(err error) bool {
	if err == nil {
		return false
	}
	var httpErr *UpstreamHTTPError
	if errors.As(err, &httpErr) || errors.Is(err, ErrTokenInvalidated) {
		return false
	}
	switch ErrorCategory(err) {
	case "dns_failed", "tls_connect", "proxy_connect", "connect_failed", "connection_reset":
		return true
	}
	return false
}

// transientFragments match connection-level failures that are worth retrying.
// The upstream link (especially through a proxy egress) intermittently returns
// EOF / reset; a single retry nearly always succeeds, so these must not fail a
// task outright.
var transientFragments = []string{
	"eof",
	"connection reset",
	"connection refused",
	"connection aborted",
	"broken pipe",
	"i/o timeout",
	"tls handshake",
	"stream error",
	"unexpected eof",
	"no such host",
	"network is unreachable",
	"server closed idle connection",
	"http2: ",
}

// isTransientUpstreamError reports whether retrying the same request is
// likely to succeed.
func isTransientUpstreamError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var httpErr *UpstreamHTTPError
	if errors.As(err, &httpErr) {
		return httpErr.StatusCode == http.StatusTooManyRequests || httpErr.StatusCode >= 500
	}
	message := strings.ToLower(err.Error())
	for _, fragment := range transientFragments {
		if strings.Contains(message, fragment) {
			return true
		}
	}
	return false
}
