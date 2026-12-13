package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
)

// addRegistered 加一个托管注册入池的账号，入池时间为 createdAgo 之前。
func addRegistered(t *testing.T, env *testEnv, email string, createdAgo time.Duration, values repository.Account) repository.Account {
	t.Helper()
	env.add(t, email, values)
	requestID := "req-" + email
	created := time.Now().Add(-createdAgo).UTC().Format(time.RFC3339)
	env.repo.UpdateAccount(context.Background(), email, map[string]any{"registration_request_id": requestID, "created_at": created})
	account, _ := env.repo.AccountByEmail(context.Background(), email)
	return account
}

// 每个新号的静置时长在区间内、按邮箱固定；默认 150–600 秒，可配置，上限 0 关闭。
func TestAccountWarmupDurationIsRandomFixedAndConfigurable(t *testing.T) {
	env := newTestEnv(t)
	seen := map[int]bool{}
	for index := range 40 {
		account := addRegistered(t, env, fmt.Sprintf("n%d@example.com", index), 0, repository.Account{})
		until, ok := env.accounts.accountWarmupUntil(account)
		created, _ := parseAccountTime(&account.CreatedAt)
		seconds := int(until.Sub(created).Seconds())
		if !ok || seconds < 150 || seconds > 600 {
			t.Fatalf("warmup = %ds ok=%v, want 150–600s", seconds, ok)
		}
		again, _ := env.accounts.accountWarmupUntil(account)
		if !again.Equal(until) {
			t.Fatal("warmup must be stable for the same account")
		}
		seen[seconds] = true
	}
	if len(seen) < 10 {
		t.Fatalf("warmup durations look not random: %d distinct values", len(seen))
	}
	account, _ := env.repo.AccountByEmail(context.Background(), "n0@example.com")
	env.config.Registration = config.Registration{NewAccountWarmupMinSeconds: intPointer(30), NewAccountWarmupMaxSeconds: intPointer(30)}
	until, _ := env.accounts.accountWarmupUntil(account)
	created, _ := parseAccountTime(&account.CreatedAt)
	if got := until.Sub(created); got != 30*time.Second {
		t.Fatalf("configured warmup = %s, want 30s", got)
	}
	env.config.Registration = config.Registration{NewAccountWarmupMaxSeconds: intPointer(0)}
	if _, ok := env.accounts.accountWarmupUntil(account); ok {
		t.Fatal("max 0 should disable warmup")
	}
	// 手动导入的账号（没有注册请求号）没有静置期
	env.config.Registration = config.Registration{}
	imported := env.add(t, "imported@example.com", repository.Account{})
	if env.accounts.accountWarming(imported, time.Now()) {
		t.Fatal("imported accounts must not warm up")
	}
}

// 静置期内的新号不接生图、不计入派单容量；静置结束后可用。
func TestWarmingAccountIsNotPickedForImages(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	fresh := addRegistered(t, env, "fresh@example.com", 0, repository.Account{Quota: 25, UploadRemaining: intPointer(15)})
	selection := ImageSelection{Routes: []string{"web"}}
	if _, _, err := env.accounts.claimImageAccount(ctx, selection, map[string]bool{}); err == nil {
		t.Fatal("warming account must not be claimed")
	}
	capacity, _ := env.accounts.ImageCapacitySnapshot(ctx, []string{"web"}, nil, nil, 1, false)
	if capacity.EligibleAccounts != 0 {
		t.Fatalf("capacity = %+v, want warming account excluded", capacity)
	}
	// 补号统计把静置中的新号算作即将可用，不为它重复建号
	accounts, _ := env.accounts.ImageSupplyAccounts(ctx, []DemandGroup{{Images: 4}})
	if len(accounts) != 1 {
		t.Fatalf("supply accounts = %d, want the warming account counted", len(accounts))
	}
	// 静置结束（入池 11 分钟前）后可以派单
	env.repo.UpdateAccount(ctx, "fresh@example.com", map[string]any{"created_at": time.Now().Add(-11 * time.Minute).UTC().Format(time.RFC3339)})
	picked, _, err := env.accounts.claimImageAccount(ctx, selection, map[string]bool{})
	if err != nil || *picked.Email != *fresh.Email {
		t.Fatalf("picked %v err=%v, want the account after warmup", picked.Email, err)
	}
}

// 静置期内的新号不接对话；对话按需补号把它算作即将可用，不重复建号。
func TestWarmingAccountIsNotPickedForTextAndCountsForDemand(t *testing.T) {
	env, _, supply := newTaskEnv(t)
	ctx := context.Background()
	env.config.Registration = config.Registration{DemandEnabled: boolPointer(true), TextEnabled: boolPointer(true), BaseURL: newRegistrationServer(t), APIKey: "k",
		MinImageQuota: intPointer(0), MinTextAccounts: intPointer(0), MinTextQuota: intPointer(0)}
	supply.orderDelay = func(config.RegistrationSettings) time.Duration { return 0 }
	addRegistered(t, env, "fresh@example.com", 0, repository.Account{})
	if _, err := env.accounts.TextTokenForModel(ctx, map[string]bool{}, nil, "auto"); err != ErrNoTextAccount {
		t.Fatalf("err = %v, want ErrNoTextAccount while warming", err)
	}
	done := supply.TextWaitStarted()
	defer done()
	supply.tick(ctx)
	if orders, _ := env.repo.RegistrationOrders(ctx); len(orders) != 0 {
		t.Fatalf("orders = %d, want none while a new account is warming", len(orders))
	}
	if status := supply.Status(ctx); status["warming_text_accounts"] != 1 || status["text_demand_required"] != 0 {
		t.Fatalf("status = %v", status)
	}
	env.repo.UpdateAccount(ctx, "fresh@example.com", map[string]any{"created_at": time.Now().Add(-11 * time.Minute).UTC().Format(time.RFC3339)})
	if _, err := env.accounts.TextTokenForModel(ctx, map[string]bool{}, nil, "auto"); err == ErrNoTextAccount {
		t.Fatal("account should take text after warmup")
	}
}
