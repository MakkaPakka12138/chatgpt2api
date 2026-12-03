package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/basketikun/chatgpt2api/internal/repository"
)

func TestLegacyConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	os.WriteFile(path, []byte(`{"auth-key":"admin-secret","refresh_account_interval_minute":15,"image_retention_days":20,"image_poll_timeout_secs":600,
		"auto_remove_invalid_accounts":true,"proxy":"http://p:1","base_url":"","default_upstream_model_name":"gpt-6","account_scheduling_mode":"round_robin",
		"image_remove_conversation_after_result":true,"upstream_resilience":{"enabled":true,"retry_attempts":2},
		"registration":{"base_url":"http://c:8765","api_key":"k","demand_enabled":true,"patrol_enabled":false,"text_enabled":true,"min_text_accounts":2},
		"mail_quota_url":"https://mail/q?key=1","feishu_notify":{"enabled":true,"webhook_url":"https://hook","secret":"","account_empty_minutes":10,"mail_quota_percent":10},
		"sensitive_words":[],"backup":{"enabled":false},"log_levels":["info"]}`), 0600)
	values, report, err := LegacyConfig(path, "gpt-image-2")
	if err != nil {
		t.Fatal(err)
	}
	if values["api-key"] != "admin-secret" || values["image_model_name"] != "gpt-image-2" || values["proxy"] != "http://p:1" || values["mail_quota_url"] != "https://mail/q?key=1" {
		t.Fatalf("values = %v", values)
	}
	image := values["image"].(map[string]any)
	account := values["account"].(map[string]any)
	if image["retention_days"] != float64(20) || image["poll_timeout_secs"] != float64(600) || account["refresh_interval_minute"] != float64(15) || account["remove_conversation_after_result"] != true {
		t.Fatalf("image = %v, account = %v", image, account)
	}
	registration := values["registration"].(map[string]any)
	if registration["text_enabled"] != true || registration["min_text_accounts"] != float64(2) || registration["demand_enabled"] != true {
		t.Fatalf("registration = %v", registration)
	}
	if strings.Join(report.Skipped, ",") != "backup,log_levels,sensitive_words" {
		t.Fatalf("skipped = %v", report.Skipped)
	}
}

func TestLegacyAccounts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.json")
	os.WriteFile(path, []byte(`[
		{"access_token":"`+testToken("ok@example.com")+`","email":"ok@example.com","type":"free","status":"限流","quota":0,"proxy":"",
		 "created_at":"2026-11-26 16:04:54","last_used_at":"2026-12-02 16:34:00","last_token_refresh_at":"null","restore_at":"2026-12-03T15:53:40.749494+00:00",
		 "upload_remaining":15,"upload_reset_at":"2026-12-04T03:53:24.749311+00:00","upload_last_error":"该账号文件上传额度已耗尽",
		 "limits_progress":[{"feature_name":"image_gen","remaining":0}],"text_usage_total":91,"text_usage_at_refresh":80,"success":61,"fail":10,"registration_request_id":"req-1","totp_secret":"x"},
		{"access_token":"`+testToken("bad@example.com")+`","email":"bad@example.com","status":"异常","quota":3,
		 "quarantined_at":"2026-11-30T01:02:03+00:00","quarantine_event":"remote_info","quarantine_reason":"401"},
		{"access_token":"not-a-jwt","email":"broken@example.com"}
	]`), 0600)
	items, report, err := LegacyAccounts(path)
	if err != nil {
		t.Fatal(err)
	}
	if report.Total != 3 || len(items) != 2 || report.Quarantined != 1 || len(report.Skipped) != 1 || !strings.Contains(report.Skipped[0], "broken@example.com") {
		t.Fatalf("report = %+v", report)
	}
	ok := items[0]
	if ok.Status != repository.StatusLimited || ok.CreatedAt != "2026-11-26T16:04:54Z" || *ok.LastUsedAt != "2026-12-02T16:34:00Z" || ok.LastRefreshAt != nil ||
		*ok.ResetAfter != "2026-12-03T15:53:40Z" || *ok.UploadRemaining != 15 || ok.Success != 61 || *ok.RegistrationRequestID != "req-1" || len(ok.LimitsProgress) != 1 || ok.QuarantinedAt != nil || ok.TextUsageTotal != 91 || ok.TextUsageAtRefresh != 80 {
		t.Fatalf("account = %+v", ok)
	}
	bad := items[1]
	if bad.QuarantinedAt == nil || *bad.QuarantineEvent != "remote_info" || bad.Status != repository.StatusAbnormal || bad.Quota != 3 {
		t.Fatalf("quarantined account = %+v", bad)
	}
	env := newTestEnv(t)
	if added, _, err := env.repo.SaveAccounts(t.Context(), items); err != nil || added != 2 {
		t.Fatalf("save = %d, %v", added, err)
	}
	abnormal, _ := env.repo.AbnormalAccounts(t.Context())
	summary, _ := env.repo.AccountSummary(t.Context())
	if len(abnormal) != 1 || summary["total"] != 1 || summary["limited"] != 1 || summary["quarantined"] != 1 {
		t.Fatalf("abnormal = %d, summary = %v", len(abnormal), summary)
	}
}
