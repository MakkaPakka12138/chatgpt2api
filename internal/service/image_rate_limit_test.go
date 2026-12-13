package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
	chatgpt "github.com/basketikun/chatgpt2api/internal/upstream"
)

func TestImageConversationRateLimitedOnlyMatchesConversation429(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{&chatgpt.UpstreamHTTPError{Context: "/backend-api/f/conversation", StatusCode: 429}, true},
		{&chatgpt.UpstreamHTTPError{Context: "/backend-api/f/conversation", StatusCode: 500}, false},
		{&chatgpt.UpstreamHTTPError{Context: "/backend-api/files", StatusCode: 429}, false},
		{errors.New("HTTP 429"), false},
	}
	for _, item := range cases {
		if _, got := imageConversationRateLimited(item.err); got != item.want {
			t.Fatalf("imageConversationRateLimited(%v) = %v, want %v", item.err, got, item.want)
		}
	}
}

// 生图被限流的账号即使缓存了本次参考图，也不应再被选中；暂停到期后恢复。
func TestRateLimitedAccountIsSkippedEvenWithCachedReferences(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.add(t, "limited@example.com", repository.Account{})
	env.add(t, "fresh@example.com", repository.Account{})
	image := []byte("ref")
	digest := ReferenceDigest(image)
	// limited 缓存了参考图，排序时本应排第一
	env.accounts.References().GetOrUpload(ctx, "limited@example.com", image, func() (map[string]any, error) {
		return map[string]any{"file_id": "f"}, nil
	})
	selection := ImageSelection{Routes: []string{"web"}, Digests: []string{digest}}

	account, _, err := env.accounts.claimImageAccount(ctx, selection, map[string]bool{})
	if err != nil || *account.Email != "limited@example.com" {
		t.Fatalf("precondition: picked %v err=%v, want cached account first", account.Email, err)
	}
	env.accounts.ReleaseImageToken(ctx, account.AccessToken, false)

	wait := env.accounts.MarkImageLimited(ctx, testToken("limited@example.com"), "HTTP 429 limit of messages per hour", 0)
	if wait != imageRateLimitDefaultCooldown {
		t.Fatalf("default pause = %s, want %s", wait, imageRateLimitDefaultCooldown)
	}
	account, _, err = env.accounts.claimImageAccount(ctx, selection, map[string]bool{})
	if err != nil || *account.Email != "fresh@example.com" {
		t.Fatalf("picked %v err=%v, want the non-limited account", account.Email, err)
	}
	env.accounts.ReleaseImageToken(ctx, account.AccessToken, false)

	capacity, err := env.accounts.ImageCapacitySnapshot(ctx, nil, nil, nil, 1, false)
	if err != nil || capacity.EligibleAccounts != 1 {
		t.Fatalf("capacity = %+v err=%v, limited account must not count", capacity, err)
	}

	// 只剩被限流的账号时立刻返回缺号，交给补号与排队，而不是继续撞 429
	_, _, err = env.accounts.claimImageAccount(ctx, selection, map[string]bool{"fresh@example.com": true})
	var selectionErr *AccountSelectionError
	if !errors.As(err, &selectionErr) || selectionErr.Code != "insufficient_quota" {
		t.Fatalf("expected insufficient_quota, got %v", err)
	}

	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	if _, err := env.repo.UpdateAccount(ctx, "limited@example.com", map[string]any{"image_blocked_until": past}); err != nil {
		t.Fatal(err)
	}
	account, _, err = env.accounts.claimImageAccount(ctx, selection, map[string]bool{})
	if err != nil || *account.Email != "limited@example.com" {
		t.Fatalf("picked %v err=%v, want account restored after pause", account.Email, err)
	}
}

func TestMarkImageLimitedHonorsRetryAfter(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.add(t, "a@example.com", repository.Account{})
	if wait := env.accounts.MarkImageLimited(ctx, testToken("a@example.com"), "429", 90*time.Second); wait != 90*time.Second {
		t.Fatalf("pause = %s, want 90s", wait)
	}
	account, _ := env.repo.AccountByEmail(ctx, "a@example.com")
	until, ok := parseAccountTime(account.ImageBlockedUntil)
	if !ok || until.Before(time.Now().Add(60*time.Second)) || until.After(time.Now().Add(120*time.Second)) {
		t.Fatalf("image_blocked_until = %v", account.ImageBlockedUntil)
	}
	if account.Status != repository.StatusNormal || account.Quota != 5 {
		t.Fatal("rate limit pause must not change status or quota")
	}
}

func TestImageTaskWaitsForAccountCodes(t *testing.T) {
	for code, want := range map[string]bool{"insufficient_quota": true, "account_rate_limited": true, "upstream_error": false, "content_policy_violation": false} {
		if got := imageTaskWaitsForAccount(code); got != want {
			t.Fatalf("imageTaskWaitsForAccount(%q) = %v, want %v", code, got, want)
		}
	}
}

// 唯一的账号被限流时，异步任务回到队列等待补号，而不是直接失败。
func TestImageAPITaskWaitsWhenOnlyAccountIsRateLimited(t *testing.T) {
	env, tasks, _ := newTaskEnv(t)
	ctx := context.Background()
	env.add(t, "limited@example.com", repository.Account{})
	env.accounts.MarkImageLimited(ctx, testToken("limited@example.com"), "429", 0)
	identity := Identity{ID: "key-1", Routes: []string{"web"}}
	tasks.Submit(ctx, identity, ImageAPITaskInput{ClientTaskID: "job-1", RemainingImages: 1, Request: ImageRequest{Prompt: "cat", Model: "gpt-image-2"}})
	key := taskKey("key-1", "job-1")
	input, err := tasks.readInput(key)
	if err != nil {
		t.Fatal(err)
	}
	env.config.Registration = config.Registration{DemandEnabled: boolPointer(true), BaseURL: "http://c", APIKey: "k"}
	tasks.active[key] = true
	tasks.run(key, identity, "generate", input)
	item := tasks.List(ctx, identity, []string{"job-1"})["items"].([]map[string]any)[0]
	if item["status"] != taskQueued || item["phase"] != "waiting_account" {
		t.Fatalf("task should wait for a new account: %v", item)
	}
}

func TestMailboxTypeFirstIcloudThenOutlook(t *testing.T) {
	if got := mailboxTypeForPosition(0); got != "icloud" {
		t.Fatalf("position 0 = %s, want icloud", got)
	}
	for _, position := range []int{1, 2, 5} {
		if got := mailboxTypeForPosition(position); got != "outlook" {
			t.Fatalf("position %d = %s, want outlook", position, got)
		}
	}
	// 升级前的旧订单没有记录邮箱类型，按原来的补号来源推断
	if got := orderMailboxType(repository.RegistrationOrder{Trigger: "patrol"}); got != "icloud" {
		t.Fatalf("legacy patrol = %s", got)
	}
	if got := orderMailboxType(repository.RegistrationOrder{Trigger: "demand"}); got != "outlook" {
		t.Fatalf("legacy demand = %s", got)
	}
	if got := orderMailboxType(repository.RegistrationOrder{Trigger: "patrol", MailboxType: "outlook"}); got != "outlook" {
		t.Fatalf("stored type must win, got %s", got)
	}
}

func TestAccountSupplyPostsIcloudForFirstOrderAndOutlookForRest(t *testing.T) {
	var mu sync.Mutex
	mailboxes := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost {
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			id := body["request_id"].(string)
			mailboxes[id], _ = body["mailbox_type"].(string)
			json.NewEncoder(w).Encode(map[string]any{"request_id": id, "status": "running"})
			return
		}
		id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if _, ok := mailboxes[id]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"request_id": id, "status": "running"})
	}))
	defer server.Close()
	env, tasks, supply := newTaskEnv(t)
	ctx := context.Background()
	env.config.Registration = config.Registration{DemandEnabled: boolPointer(true), BaseURL: server.URL, APIKey: "secret"}
	supply.orderDelay = func(config.RegistrationSettings) time.Duration { return 0 }
	tasks.Submit(ctx, Identity{ID: "key-1"}, ImageAPITaskInput{ClientTaskID: "job-1", RemainingImages: 60, Request: ImageRequest{Prompt: "cat", Count: 4}})
	// 每次 tick 最多建一个号并提交上一次建的单：三次 tick 建两单并都提交给注册服务
	for range 3 {
		if err := supply.tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	orders, _ := env.repo.RegistrationOrders(ctx)
	if len(orders) != 2 {
		t.Fatalf("orders = %d, want 2", len(orders))
	}
	counts := map[string]int{}
	mu.Lock()
	for _, order := range orders {
		if mailboxes[order.RequestID] != order.MailboxType {
			t.Fatalf("posted %q but stored %q", mailboxes[order.RequestID], order.MailboxType)
		}
		counts[order.MailboxType]++
	}
	mu.Unlock()
	if counts["icloud"] != 1 || counts["outlook"] != 1 {
		t.Fatalf("mailbox types = %v, want one icloud and one outlook", counts)
	}
	// 已有注册在进行中时新增的订单一律用 outlook
	if got := mailboxTypeForPosition(len(orders)); got != "outlook" {
		t.Fatalf("follow-up order = %s", got)
	}
}
