package upstream

import (
	"errors"
	"testing"
	"time"
)

func TestParseLimitsReadsUploadQuota(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	limits := parseLimits([]map[string]any{
		{"feature_name": "image_gen", "remaining": float64(7), "reset_after": "2026-12-02T00:00:00Z"},
		{"feature_name": "file_upload", "remaining": float64(12), "reset_after": float64(3600)},
	}, now)
	if limits.ImageRemaining != 7 || limits.ImageResetAfter != "2026-12-02T00:00:00Z" {
		t.Fatalf("image limits = %#v", limits)
	}
	if limits.UploadRemaining == nil || *limits.UploadRemaining != 12 || limits.UploadResetAt == nil || *limits.UploadResetAt != "2026-12-01T01:00:00Z" {
		t.Fatalf("upload limits = %v %v", limits.UploadRemaining, limits.UploadResetAt)
	}
	if missing := parseLimits([]map[string]any{{"feature_name": "image_gen", "remaining": float64(1)}}, now); missing.UploadRemaining != nil {
		t.Fatal("absent upload limit must stay unknown")
	}
}

func TestAsUploadLimit(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want int
	}{
		{"retry after header", &UpstreamHTTPError{Context: "/backend-api/files", StatusCode: 429, RetryAfter: 120}, 120},
		{"minutes in body", &UpstreamHTTPError{Context: "/backend-api/files", StatusCode: 400, Body: `{"code":"file_upload_limit","message":"try again in 46 minutes"}`}, 46 * 60},
		{"default one hour", &UpstreamHTTPError{Context: "/backend-api/files", StatusCode: 429}, 3600},
	} {
		limit := AsUploadLimit(test.err)
		if limit == nil || limit.RetryAfter != test.want {
			t.Errorf("%s: limit = %#v, want retry after %d", test.name, limit, test.want)
		}
	}
	if AsUploadLimit(&UpstreamHTTPError{Context: "/backend-api/f/conversation", StatusCode: 429}) != nil {
		t.Fatal("conversation 429 is not an upload limit")
	}
	if AsUploadLimit(&UpstreamHTTPError{Context: "/backend-api/files", StatusCode: 500}) != nil {
		t.Fatal("plain 500 is not an upload limit")
	}
}

func TestConnectionSetupErrorsOnly(t *testing.T) {
	for _, message := range []string{"dial tcp: lookup chatgpt.com: no such host", "proxyconnect tcp: dial tcp 1.2.3.4:80: connection refused", "tls handshake timeout"} {
		if !IsConnectionSetupError(errors.New(message)) {
			t.Errorf("%q should be a connection setup error", message)
		}
	}
	for _, err := range []error{errors.New("read: connection reset by peer"), errors.New("unexpected EOF"), &UpstreamHTTPError{StatusCode: 500}, ErrTokenInvalidated} {
		if IsConnectionSetupError(err) {
			t.Errorf("%v must not be replayed", err)
		}
	}
}
