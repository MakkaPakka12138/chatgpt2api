package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
)

func textLimits(remaining any, reset time.Time) []map[string]any {
	return []map[string]any{
		{"feature_name": "image_gen", "remaining": float64(10), "reset_after": reset.Format(time.RFC3339)},
		{"feature_name": "file_upload", "remaining": float64(15), "reset_after": reset.Format(time.RFC3339)},
		{"feature_name": "reason", "remaining": remaining, "reset_after": reset.Format(time.RFC3339)},
	}
}

func TestTextQuotaState(t *testing.T) {
	now := time.Now()
	later := now.Add(time.Hour)
	blocked := later.UTC().Format(time.RFC3339)
	quarantined := now.UTC().Format(time.RFC3339)
	cases := []struct {
		name    string
		account repository.Account
		want    string
		left    int
	}{
		{"ready", repository.Account{AccessToken: "t", Status: "正常", LimitsProgress: textLimits(float64(50), later)}, TextQuotaReady, 50},
		{"local usage", repository.Account{AccessToken: "t", Status: "限流", LimitsProgress: textLimits(float64(50), later), TextUsageTotal: 30, TextUsageAtRefresh: 10}, TextQuotaReady, 30},
		{"used up locally", repository.Account{AccessToken: "t", Status: "正常", LimitsProgress: textLimits(float64(5), later), TextUsageTotal: 9, TextUsageAtRefresh: 2}, TextQuotaExhausted, 0},
		{"no report", repository.Account{AccessToken: "t", Status: "正常", LimitsProgress: textLimits(float64(5), later)[:2]}, TextQuotaUnknown, -1},
		{"expired reset", repository.Account{AccessToken: "t", Status: "正常", LimitsProgress: textLimits(float64(0), now.Add(-time.Minute))}, TextQuotaUnknown, -1},
		{"blocked", repository.Account{AccessToken: "t", Status: "正常", LimitsProgress: textLimits(float64(50), later), TextBlockedUntil: &blocked}, TextQuotaExhausted, 50},
		{"abnormal", repository.Account{AccessToken: "t", Status: "异常", LimitsProgress: textLimits(float64(50), later)}, TextQuotaUnavailable, 50},
		{"quarantined", repository.Account{AccessToken: "t", Status: "正常", QuarantinedAt: &quarantined}, TextQuotaUnavailable, -1},
	}
	for _, item := range cases {
		if got := TextQuotaState(item.account, now); got != item.want {
			t.Fatalf("%s: state = %s, want %s", item.name, got, item.want)
		}
		if remaining := textQuotaRemaining(item.account, now); item.left >= 0 && (remaining == nil || *remaining != item.left) {
			t.Fatalf("%s: remaining = %v, want %d", item.name, remaining, item.left)
		}
	}
}

func TestTextTokenPrefersAccountsWithQuota(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	later := time.Now().Add(time.Hour)
	env.add(t, "empty@example.com", repository.Account{LimitsProgress: textLimits(float64(0), later)})
	env.add(t, "unknown@example.com", repository.Account{})
	env.add(t, "ready@example.com", repository.Account{LimitsProgress: textLimits(float64(20), later)})
	token, err := env.accounts.TextTokenForModel(ctx, map[string]bool{}, nil, "auto")
	if err != nil || tokenEmail(token) != "ready@example.com" {
		t.Fatalf("token = %s, %v", tokenEmail(token), err)
	}
	token, err = env.accounts.TextTokenForModel(ctx, map[string]bool{testToken("ready@example.com"): true}, nil, "auto")
	if err != nil || tokenEmail(token) != "unknown@example.com" {
		t.Fatalf("fallback token = %s, %v", tokenEmail(token), err)
	}
	excluded := map[string]bool{testToken("ready@example.com"): true, testToken("unknown@example.com"): true}
	if _, err := env.accounts.TextTokenForModel(ctx, excluded, nil, "auto"); err != ErrNoTextAccount {
		t.Fatalf("exhausted accounts should not be scheduled: %v", err)
	}
	// 成功对话累加次数，额度随之减少
	for range 3 {
		env.accounts.MarkTextUsed(ctx, testToken("ready@example.com"))
	}
	item, _ := env.repo.AccountByEmail(ctx, "ready@example.com")
	if left := textQuotaRemaining(item, time.Now()); item.TextUsageTotal != 3 || left == nil || *left != 17 {
		t.Fatalf("usage = %d, left = %v", item.TextUsageTotal, left)
	}
	env.accounts.MarkTextLimited(ctx, testToken("ready@example.com"), "429 Too Many Requests", time.Minute)
	item, _ = env.repo.AccountByEmail(ctx, "ready@example.com")
	if TextQuotaState(item, time.Now()) != TextQuotaExhausted {
		t.Fatal("429 should pause the account for conversations")
	}
}

func TestAccountSupplyOrdersForTextReserve(t *testing.T) {
	var mu sync.Mutex
	posted := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if r.Method == http.MethodPost {
			posted++
		}
		json.NewEncoder(w).Encode(map[string]any{"request_id": body["request_id"], "status": "running"})
	}))
	defer server.Close()
	env, _, supply := newTaskEnv(t)
	ctx := context.Background()
	later := time.Now().Add(time.Hour)
	// 一个账号还有 20 次对话额度，生图额度充足
	env.add(t, "a@example.com", repository.Account{Quota: 25, LimitsProgress: textLimits(float64(20), later)})
	on, off, minAccounts, minQuota, capacity := true, false, 2, 100, 50
	env.config.Registration = config.Registration{BaseURL: server.URL, APIKey: "k", DemandEnabled: &off, PatrolEnabled: &off, TextEnabled: &on, MinTextAccounts: &minAccounts, MinTextQuota: &minQuota, TextAccountCapacity: &capacity}
	if err := supply.tick(ctx); err != nil {
		t.Fatal(err)
	}
	status := supply.Status(ctx)
	// 账号缺 1 个；额度缺 100+1-20=81 → 2 个账号
	if status["text_account_required"] != 1 || status["text_quota_required"] != 2 || status["text_required"] != 2 || status["remaining_text_quota"] != 20 {
		t.Fatalf("status = %v", status)
	}
	orders, _ := env.repo.RegistrationOrders(ctx)
	if len(orders) == 0 {
		t.Fatal("text reserve should create registration orders")
	}
	for _, order := range orders {
		if !order.RequireText || order.RequireImage {
			t.Fatalf("text-only orders must validate conversation quota only: %+v", order)
		}
	}
	// 关闭对话补号后不再为对话缺口注册
	env.config.Registration.TextEnabled = &off
	env.repo.DeleteRegistrationOrders(ctx, []string{orders[0].RequestID})
	before, _ := env.repo.RegistrationOrders(ctx)
	supply.tick(ctx)
	after, _ := env.repo.RegistrationOrders(ctx)
	if len(after) > len(before) {
		t.Fatal("orders created with text reserve disabled")
	}
}

func TestRegistrationTextDefaults(t *testing.T) {
	settings := config.Registration{}.Normalized()
	if settings.TextEnabled || settings.MinImageQuota != 30 || settings.MinTextAccounts != 5 || settings.MinTextQuota != 100 || settings.TextAccountCapacity != 50 {
		t.Fatalf("defaults = %+v", settings)
	}
	on := true
	if !(config.Registration{TextEnabled: &on}).Normalized().Enabled {
		t.Fatal("text reserve alone should enable supply")
	}
}
