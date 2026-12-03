package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAlertSettingsKeepSecretsAndStayPrivate(t *testing.T) {
	t.Setenv("CHATGPT2API_AUTH_KEY", "test-key")
	t.Setenv("FEISHU_WEBHOOK_URL", "")
	t.Setenv("FEISHU_SECRET", "")
	path := filepath.Join(t.TempDir(), "config.yaml")
	os.WriteFile(path, []byte("mail_quota_url: https://mail.example/quota?key=abc\nfeishu_notify:\n  webhook_url: https://open.feishu.cn/hook/xyz\n  secret: s1\n"), 0600)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	settings := cfg.Alerts()
	if !settings.Enabled || !settings.HasWebhook || !settings.HasSecret || !settings.HasMailQuotaURL || settings.AccountEmptyMinutes != 10 || settings.MailQuotaPercent != 10 {
		t.Fatalf("settings = %+v", settings)
	}
	if len(cfg.ImageModelAliases) != 5 {
		t.Fatalf("default aliases = %v", cfg.ImageModelAliases)
	}
	public, _ := json.Marshal(cfg.Public())
	for _, secret := range []string{"key=abc", "hook/xyz", "s1"} {
		if strings.Contains(string(public), secret) {
			t.Fatalf("public settings leaked %q: %s", secret, public)
		}
	}
	// 通用设置保存不能覆盖告警字段
	if _, err := cfg.Update(map[string]any{"mail_quota_url": "", "feishu_notify": nil, "proxy": "http://p:1"}); err != nil {
		t.Fatal(err)
	}
	if !cfg.Alerts().HasMailQuotaURL || !cfg.Alerts().HasWebhook {
		t.Fatal("generic settings update cleared alert settings")
	}
	empty, off, minutes := "", false, 30
	updated, err := cfg.UpdateAlerts(AlertChanges{Enabled: &off, WebhookURL: &empty, AccountEmptyMinutes: &minutes, ClearSecret: true})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Enabled || !updated.HasWebhook || updated.HasSecret || updated.AccountEmptyMinutes != 30 {
		t.Fatalf("updated = %+v", updated)
	}
	bad := 0
	if _, err := cfg.UpdateAlerts(AlertChanges{MailQuotaPercent: &bad}); err == nil {
		t.Fatal("percent 0 accepted")
	}
	reloaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if again := reloaded.Alerts(); again.Enabled || again.WebhookURL != "https://open.feishu.cn/hook/xyz" || again.Secret != "" || again.MailQuotaURL == "" || again.AccountEmptyMinutes != 30 {
		t.Fatalf("reloaded = %+v", again)
	}
}
