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

func boolPointer(value bool) *bool { return &value }

func newTaskEnv(t *testing.T) (*testEnv, *ImageAPITaskService, *AccountSupplyService) {
	t.Helper()
	env := newTestEnv(t)
	env.config.ImageModelName = "gpt-image-2.6"
	env.config.Image.RetentionDays = 30
	logs := NewLogService(env.repo)
	ai := NewAIService(env.accounts, nil, nil, logs, env.proxy, env.config)
	tasks := NewImageAPITaskService(env.repo, ai, env.accounts, logs, env.config)
	tasks.inputDir = filepath.Join(t.TempDir(), "inputs")
	supply := NewAccountSupplyService(env.repo, env.accounts, env.config)
	tasks.SetSupply(supply)
	supply.SetDemand(tasks.DemandSnapshot)
	return env, tasks, supply
}

func TestImageAPITaskSubmitIsIdempotent(t *testing.T) {
	_, tasks, _ := newTaskEnv(t)
	ctx := context.Background()
	identity := Identity{ID: "key-1", Routes: []string{"web"}}
	input := ImageAPITaskInput{ClientTaskID: "job-1", RemainingImages: 6, Request: ImageRequest{Prompt: "cat", Model: "gpt-image-2", Count: 2}}
	first, err := tasks.Submit(ctx, identity, input)
	if err != nil {
		t.Fatal(err)
	}
	if first["status"] != taskQueued || first["phase"] != "queued_generation" || first["n"] != 2 {
		t.Fatalf("unexpected task: %v", first)
	}
	input.RemainingImages = 4 // 剩余张数变化不影响幂等
	if again, err := tasks.Submit(ctx, identity, input); err != nil || again["id"] != "job-1" {
		t.Fatalf("resubmit = %v, %v", again, err)
	}
	input.Request.Prompt = "dog"
	if _, err := tasks.Submit(ctx, identity, input); err == nil || !strings.Contains(err.Error(), "different input") {
		t.Fatalf("different input accepted: %v", err)
	}
	// 任务按调用方隔离
	if list := tasks.List(ctx, Identity{ID: "key-2"}, []string{"job-1"}); len(list["missing_ids"].([]string)) != 1 {
		t.Fatal("task visible to another caller")
	}
	demand := tasks.DemandSnapshot()
	if demand.PendingImages != 2+4 {
		t.Fatalf("pending images = %d, want 2 queued + 4 forecast", demand.PendingImages)
	}
}

func TestImageAPITaskWaitsOrFailsWithoutCapacity(t *testing.T) {
	env, tasks, _ := newTaskEnv(t)
	ctx := context.Background()
	identity := Identity{ID: "key-1", Routes: []string{"web"}}
	tasks.Submit(ctx, identity, ImageAPITaskInput{ClientTaskID: "job-1", Request: ImageRequest{Prompt: "cat"}})
	tasks.dispatch(ctx)
	item := tasks.List(ctx, identity, []string{"job-1"})["items"].([]map[string]any)[0]
	if item["status"] != taskError || item["error_code"] != "capacity_unavailable" {
		t.Fatalf("without accounts or supply the task should fail: %v", item)
	}
	env.config.Registration = config.Registration{DemandEnabled: boolPointer(true), BaseURL: "http://c", APIKey: "k"}
	tasks.Submit(ctx, identity, ImageAPITaskInput{ClientTaskID: "job-2", Request: ImageRequest{Prompt: "cat"}})
	tasks.dispatch(ctx)
	item = tasks.List(ctx, identity, []string{"job-2"})["items"].([]map[string]any)[0]
	if item["status"] != taskQueued || item["phase"] != "waiting_account" {
		t.Fatalf("with supply enabled the task should wait: %v", item)
	}
	cancelled, err := tasks.Cancel(identity, "job-2")
	if err != nil || cancelled["error_code"] != "cancelled" {
		t.Fatalf("cancel = %v, %v", cancelled, err)
	}
}

func TestImageAPITaskRunRequeuesOnlyWhenSupplyEnabled(t *testing.T) {
	env, tasks, _ := newTaskEnv(t)
	ctx := context.Background()
	identity := Identity{ID: "key-1", Routes: []string{"web"}}
	tasks.Submit(ctx, identity, ImageAPITaskInput{ClientTaskID: "job-1", RemainingImages: 3, Request: ImageRequest{Prompt: "cat", Model: "gpt-image-2"}})
	key := taskKey("key-1", "job-1")
	input, err := tasks.readInput(key)
	if err != nil {
		t.Fatal(err)
	}
	// 没有账号：生图返回额度不足，开启补号时回到队列等待新账号
	env.config.Registration = config.Registration{DemandEnabled: boolPointer(true), BaseURL: "http://c", APIKey: "k"}
	tasks.active[key] = true
	tasks.run(key, identity, "generate", input)
	item := tasks.List(ctx, identity, []string{"job-1"})["items"].([]map[string]any)[0]
	if item["status"] != taskQueued || item["phase"] != "waiting_account" || tasks.active[key] {
		t.Fatalf("with supply enabled the task should wait for accounts: %v", item)
	}
	if tasks.DemandSnapshot().PendingImages != 1+2 {
		t.Fatal("waiting task should keep counting toward demand")
	}
	env.config.Registration = config.Registration{}
	tasks.run(key, identity, "generate", input)
	item = tasks.List(ctx, identity, []string{"job-1"})["items"].([]map[string]any)[0]
	if item["status"] != taskError || item["error_code"] != "insufficient_quota" {
		t.Fatalf("without supply the task should fail: %v", item)
	}
	if tasks.DemandSnapshot().PendingImages != 0 {
		t.Fatal("failed task must drop its forecast")
	}
}

func TestImageAPITaskRecoveryAfterRestart(t *testing.T) {
	env, tasks, _ := newTaskEnv(t)
	ctx := context.Background()
	identity := Identity{ID: "key-1"}
	tasks.Submit(ctx, identity, ImageAPITaskInput{ClientTaskID: "queued", Request: ImageRequest{Prompt: "a"}})
	tasks.Submit(ctx, identity, ImageAPITaskInput{ClientTaskID: "running", Request: ImageRequest{Prompt: "b"}})
	tasks.update(taskKey("key-1", "running"), map[string]any{"status": taskRunning})
	restarted := NewImageAPITaskService(env.repo, tasks.ai, env.accounts, tasks.logs, env.config)
	restarted.inputDir = tasks.inputDir
	if err := restarted.Load(ctx); err != nil {
		t.Fatal(err)
	}
	items := restarted.List(ctx, identity, []string{"queued", "running"})["items"].([]map[string]any)
	if items[0]["status"] != taskQueued || items[1]["error_code"] != "execution_interrupted" {
		t.Fatalf("recovery = %v", items)
	}
	if _, err := os.Stat(restarted.inputPath(taskKey("key-1", "queued"))); err != nil {
		t.Fatal("queued task input missing after restart")
	}
}

func TestAccountSupplyCreatesOrdersForDemand(t *testing.T) {
	var mu sync.Mutex
	posted := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost {
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			id := body["request_id"].(string)
			posted[id]++
			json.NewEncoder(w).Encode(map[string]any{"request_id": id, "status": "running"})
			return
		}
		id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if posted[id] == 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"request_id": id, "status": "failed", "error": "mail source empty"})
	}))
	defer server.Close()
	env, tasks, supply := newTaskEnv(t)
	ctx := context.Background()
	env.config.Registration = config.Registration{DemandEnabled: boolPointer(true), BaseURL: server.URL, APIKey: "secret"}
	// 本用例只验证缺口和失败退避，建号间隔在 TestAccountSupplySpacesOutOrders 里单独验证
	supply.orderDelay = func(config.RegistrationSettings) time.Duration { return 0 }
	tasks.Submit(ctx, Identity{ID: "key-1"}, ImageAPITaskInput{ClientTaskID: "job-1", RemainingImages: 60, Request: ImageRequest{Prompt: "cat", Count: 4}})
	if err := supply.tick(ctx); err != nil {
		t.Fatal(err)
	}
	orders, _ := env.repo.RegistrationOrders(ctx)
	status := supply.Status(ctx)
	// 60 张需求 / 每号 25 张 → 缺 3 个账号；注册 90 秒、成功率 80%、300 秒补齐 → 并发 2；每次 tick 最多建一个号
	if status["needed_accounts"] != 3 || status["target_concurrency"] != 2 || len(orders) != 1 {
		t.Fatalf("orders = %d, status = %v", len(orders), status)
	}
	// 注册服务一直报失败：连续 3 次失败后暂停新注册
	for range 6 {
		if err := supply.tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	status = supply.Status(ctx)
	if status["backoff_until"].(float64) < float64(time.Now().Unix()) || !strings.Contains(status["last_error"].(string), "mail source empty") {
		t.Fatalf("supply should back off after 3 failures: %v", status)
	}
	before, _ := env.repo.RegistrationOrders(ctx)
	supply.tick(ctx)
	after, _ := env.repo.RegistrationOrders(ctx)
	if len(after) != len(before) {
		t.Fatal("new registrations created during backoff")
	}
	mu.Lock()
	for id, count := range posted {
		if count != 1 {
			t.Fatalf("request %s posted %d times", id, count)
		}
	}
	mu.Unlock()
	data, _ := json.Marshal(status)
	if strings.Contains(string(data), "secret") || strings.Contains(string(data), server.URL) {
		t.Fatal("status leaked the service key or URL")
	}
}

func TestImageCapacitySnapshot(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.add(t, "a@example.com", repository.Account{Quota: 10})
	env.add(t, "b@example.com", repository.Account{Quota: 2, UploadRemaining: intPointer(1)})
	capacity, err := env.accounts.ImageCapacitySnapshot(ctx, nil, nil, nil, 3, true)
	if err != nil {
		t.Fatal(err)
	}
	if capacity.EligibleAccounts != 1 || capacity.ReadyAccounts != 1 || capacity.RemainingTotal != 10 || capacity.FreeSlots != 1 {
		t.Fatalf("capacity = %+v", capacity)
	}
}

func TestAccountSupplyFinishesQuarantinedRegistration(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"request_id": "req-1", "status": "done", "account": map[string]any{"access_token": testToken("new@example.com")}})
	}))
	defer server.Close()
	env, _, supply := newTaskEnv(t)
	ctx := context.Background()
	requestID := "req-1"
	env.add(t, "new@example.com", repository.Account{RegistrationRequestID: &requestID})
	env.repo.QuarantineAccount(ctx, "new@example.com", "remote_info", "invalid", "2026-12-01T00:00:00Z")
	order := repository.RegistrationOrder{RequestID: requestID, BaseURL: server.URL, Status: orderValidating, CreatedAt: float64(time.Now().Unix()), RequireImage: true}
	if err := supply.reconcile(ctx, config.Registration{}.Normalized(), &order); err != nil {
		t.Fatal(err)
	}
	if order.Status != orderFailed || !strings.Contains(order.Error, "已失效") {
		t.Fatalf("quarantined registration should finish at once: %s %s", order.Status, order.Error)
	}
}
