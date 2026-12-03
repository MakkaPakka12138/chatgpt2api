package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
)

func loadAlertConfig(t *testing.T, body string) *config.Config {
	t.Helper()
	t.Setenv("CHATGPT2API_AUTH_KEY", "test-key")
	t.Setenv("FEISHU_WEBHOOK_URL", "")
	t.Setenv("FEISHU_SECRET", "")
	path := filepath.Join(t.TempDir(), "config.yaml")
	os.WriteFile(path, []byte(body), 0600)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestMailQuotaService(t *testing.T) {
	responses := []string{`{"code":0,"data":{"quota_left":5,"quota_total":100,"quota_used":95}}`, `{"code":1}`, `oops`}
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(responses[min(calls, len(responses)-1)]))
		calls++
	}))
	defer server.Close()
	cfg := loadAlertConfig(t, "mail_quota_url: "+server.URL+"/quota?key=secret\n")
	mail := NewMailQuotaService(cfg)
	status := mail.Get(context.Background(), false)
	if !status.Configured || status.Quota == nil || status.Quota.Left != 5 || status.Quota.Total != 100 || status.Error != "" {
		t.Fatalf("status = %+v", status)
	}
	if mail.Get(context.Background(), false); calls != 1 {
		t.Fatal("result should be cached for 30 seconds")
	}
	status = mail.Get(context.Background(), true)
	if status.Quota == nil || !strings.Contains(status.Error, "失败状态") {
		t.Fatalf("failed refresh should keep last quota and report error: %+v", status)
	}
	server.Close()
	status = mail.Get(context.Background(), true)
	if strings.Contains(status.Error, "secret") || status.Error == "" {
		t.Fatalf("connection error must not leak the URL: %q", status.Error)
	}
}

func TestAlertServiceSendsOnTransitions(t *testing.T) {
	var mu sync.Mutex
	cards := []map[string]any{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		cards = append(cards, body)
		mu.Unlock()
		w.Write([]byte(`{"code":0}`))
	}))
	defer server.Close()
	quota := `{"code":0,"data":{"quota_left":50,"quota_total":100,"quota_used":50}}`
	mailServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(quota)) }))
	defer mailServer.Close()
	env := newTestEnv(t)
	cfg := loadAlertConfig(t, "mail_quota_url: "+mailServer.URL+"\nfeishu_notify:\n  webhook_url: "+server.URL+"\n  secret: sign-me\n  account_empty_minutes: 10\n")
	mail := NewMailQuotaService(cfg)
	alerts := NewAlertService(env.accounts, mail, cfg)
	now := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	alerts.now = func() time.Time { return now }
	ctx := context.Background()
	titles := func() []string {
		mu.Lock()
		defer mu.Unlock()
		result := []string{}
		for _, card := range cards {
			header := card["card"].(map[string]any)["header"].(map[string]any)
			result = append(result, header["title"].(map[string]any)["content"].(string))
		}
		return result
	}
	// 没有可用账号：先记下开始时间，满 10 分钟才告警，且只告警一次
	alerts.tick(ctx)
	now = now.Add(9 * time.Minute)
	alerts.tick(ctx)
	if len(titles()) != 0 {
		t.Fatalf("alerted too early: %v", titles())
	}
	now = now.Add(2 * time.Minute)
	alerts.tick(ctx)
	alerts.tick(ctx)
	if got := titles(); len(got) != 1 || !strings.Contains(got[0], "没有可用账号") {
		t.Fatalf("titles = %v", got)
	}
	mu.Lock()
	if cards[0]["sign"] == nil || cards[0]["timestamp"] == nil {
		t.Fatal("signed webhook must carry timestamp and sign")
	}
	mu.Unlock()
	env.add(t, "a@example.com", repository.Account{Quota: 3})
	alerts.tick(ctx)
	if got := titles(); len(got) != 2 || !strings.Contains(got[1], "已有可用账号") {
		t.Fatalf("titles = %v", got)
	}
	// 邮箱额度低于 10% 告警一次，回升后发恢复
	quota = `{"code":0,"data":{"quota_left":5,"quota_total":100,"quota_used":95}}`
	mail.Get(ctx, true)
	alerts.tick(ctx)
	alerts.tick(ctx)
	quota = `{"code":0,"data":{"quota_left":60,"quota_total":100,"quota_used":40}}`
	mail.Get(ctx, true)
	alerts.tick(ctx)
	if got := titles(); len(got) != 4 || !strings.Contains(got[2], "邮箱额度不足") || !strings.Contains(got[3], "邮箱额度已回升") {
		t.Fatalf("titles = %v", got)
	}
	// 关闭后不再发送
	off := false
	cfg.UpdateAlerts(config.AlertChanges{Enabled: &off})
	env.repo.DeleteAccounts(ctx, []string{"a@example.com"})
	now = now.Add(time.Hour)
	alerts.tick(ctx)
	alerts.tick(ctx)
	if len(titles()) != 4 {
		t.Fatal("disabled alerts still sent")
	}
}

func TestFeishuSign(t *testing.T) {
	// 飞书文档示例算法：HMAC-SHA256(key=timestamp+"\n"+secret, msg="")
	if got := feishuSign("1599360473", "demo"); got == "" || got == feishuSign("1599360474", "demo") {
		t.Fatalf("sign = %q", got)
	}
}
