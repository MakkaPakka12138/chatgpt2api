package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// newRegistrationServer 是一直返回"注册中"的假注册服务。
func newRegistrationServer(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			json.NewEncoder(w).Encode(map[string]any{"request_id": body["request_id"], "status": "running"})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"request_id": r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:], "status": "running"})
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func digestsOf(prefix string, count int) []string {
	result := make([]string, count)
	for index := range result {
		result[index] = fmt.Sprintf("%s-%d", prefix, index)
	}
	return result
}

// 一个账号缓存了 A 商品的参考图但上传次数已用完：它能接 A，接不了要重新上传的 B，B 的缺口要补号。
func TestPlanImageAccountsCountsEachTaskSeparately(t *testing.T) {
	groups := []DemandGroup{{Images: 5, Digests: digestsOf("a", 3)}, {Images: 10, Digests: digestsOf("b", 3)}}
	accounts := []supplyAccount{{Images: 20, Uploads: 0, Missing: []int{0, 3}}}
	plan := planImageAccounts(groups, accounts, 20, 15)
	if plan.ShortfallImages != 10 || plan.AccountsNeeded != 1 {
		t.Fatalf("plan = %+v, want 10 images short and 1 account", plan)
	}
	// 上传次数够的账号能接两个商品，不需要补号
	accounts = []supplyAccount{{Images: 20, Uploads: 10, Missing: []int{0, 3}}}
	if plan := planImageAccounts(groups, accounts, 20, 15); plan.AccountsNeeded != 0 || plan.ShortfallImages != 0 {
		t.Fatalf("plan = %+v, want no new accounts", plan)
	}
	// 上传次数未知的账号按够用处理
	accounts = []supplyAccount{{Images: 20, Uploads: -1, Missing: []int{3, 3}}}
	if plan := planImageAccounts(groups, accounts, 20, 15); plan.AccountsNeeded != 0 {
		t.Fatalf("plan = %+v, want no new accounts when uploads are unknown", plan)
	}
}

// 同一个账号的出图额度和上传次数在多个商品之间共享，不能重复计算。
func TestPlanImageAccountsSharesAccountBetweenTasks(t *testing.T) {
	groups := []DemandGroup{{Images: 15, Digests: digestsOf("a", 9)}, {Images: 15, Digests: digestsOf("b", 9)}}
	accounts := []supplyAccount{{Images: 20, Uploads: 15, Missing: []int{9, 9}}}
	plan := planImageAccounts(groups, accounts, 20, 15)
	// 账号接完 A（15 张、上传 9 次）后只剩 5 张、6 次上传，传不完 B 的 9 张参考图 → B 全部 15 张要新号
	if plan.ShortfallImages != 15 || plan.AccountsNeeded != 1 {
		t.Fatalf("plan = %+v, want 15 images short and 1 account", plan)
	}
}

// 新号上传次数有限：每个商品都要先上传参考图，一个新号服务不了太多商品。
func TestPlanImageAccountsLimitsNewAccountsByUploads(t *testing.T) {
	heavy := []DemandGroup{{Images: 5, Digests: digestsOf("a", 9)}, {Images: 5, Digests: digestsOf("b", 9)}, {Images: 5, Digests: digestsOf("c", 9)}}
	// 按出图额度只需 ⌈15/20⌉=1 个号，但 9 张参考图 × 3 个商品要 27 次上传，每号 15 次只够 1 个商品
	if plan := planImageAccounts(heavy, nil, 20, 15); plan.AccountsNeeded != 3 || plan.ShortfallImages != 15 {
		t.Fatalf("plan = %+v, want 3 accounts", plan)
	}
	light := []DemandGroup{{Images: 5, Digests: digestsOf("a", 3)}, {Images: 5, Digests: digestsOf("b", 3)}, {Images: 5, Digests: digestsOf("c", 3)}}
	if plan := planImageAccounts(light, nil, 20, 15); plan.AccountsNeeded != 1 {
		t.Fatalf("plan = %+v, want 1 account for small reference sets", plan)
	}
	// 没有参考图的纯文生图只受出图额度限制
	if plan := planImageAccounts([]DemandGroup{{Images: 100}}, nil, 20, 15); plan.AccountsNeeded != 5 {
		t.Fatalf("plan = %+v, want 5 accounts for 100 images", plan)
	}
	// 参考图多于新号上传次数时，按服务层的兜底只上传能传的部分，仍按一个商品一个号估算
	if plan := planImageAccounts([]DemandGroup{{Images: 4, Digests: digestsOf("x", 20)}}, nil, 20, 15); plan.AccountsNeeded != 1 {
		t.Fatalf("plan = %+v, want 1 account", plan)
	}
}

// 补号统计按每个商品自己的参考图判断：A 商品缓存在一个上传次数用完的账号上时，
// 只算 A 能接上；B 商品的需求要补号，不能因为按 A 判断"账号够用"就不补。
func TestAccountSupplyCountsEveryTaskReferences(t *testing.T) {
	env, tasks, supply := newTaskEnv(t)
	ctx := context.Background()
	env.config.Registration = config.Registration{DemandEnabled: boolPointer(true), MinImageQuota: intPointer(0)}
	imageA, imageB := []byte("product-a"), []byte("product-b")
	env.add(t, "cached@example.com", repository.Account{Quota: 25, UploadRemaining: intPointer(0)})
	env.accounts.References().GetOrUpload(ctx, "cached@example.com", imageA, func() (map[string]any, error) {
		return map[string]any{"file_id": "fa"}, nil
	})
	for index, image := range [][]byte{imageA, imageB} {
		if _, err := tasks.Submit(ctx, Identity{ID: "key-1", Routes: []string{"web"}}, ImageAPITaskInput{ClientTaskID: fmt.Sprintf("job-%d", index), DemandKey: fmt.Sprintf("product-%d", index), RemainingImages: 4,
			Request: ImageRequest{Prompt: "set", Count: 4, Images: [][]byte{image}}}); err != nil {
			t.Fatal(err)
		}
	}
	demand := tasks.DemandSnapshot()
	if len(demand.Groups) != 2 {
		t.Fatalf("groups = %+v, want one per product", demand.Groups)
	}
	if err := supply.tick(ctx); err != nil {
		t.Fatal(err)
	}
	status := supply.Status(ctx)
	if status["demand_shortfall_images"] != 4 || status["demand_required"] != 1 {
		t.Fatalf("status = %v, want B's 4 images short and 1 account", status)
	}
}

// 生图被限流暂停、上传冷却中的账号都不算可用额度。
func TestImageSupplyAccountsSkipsPausedAccounts(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	env.add(t, "limited@example.com", repository.Account{Quota: 25, ImageBlockedUntil: &future})
	env.add(t, "upload-cooling@example.com", repository.Account{Quota: 25, UploadRemaining: intPointer(10), UploadBlockedUntil: &future})
	env.add(t, "ok@example.com", repository.Account{Quota: 25, UploadRemaining: intPointer(10)})
	accounts, err := env.accounts.ImageSupplyAccounts(ctx, []DemandGroup{{Images: 1, Digests: []string{"d"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 2 {
		t.Fatalf("accounts = %+v, want the limited account excluded", accounts)
	}
	uploads := map[int]int{}
	for _, account := range accounts {
		uploads[account.Uploads]++
		if account.Missing[0] != 1 {
			t.Fatalf("missing = %v, want 1 uncached reference", account.Missing)
		}
	}
	if uploads[0] != 1 || uploads[10] != 1 {
		t.Fatalf("uploads = %v, want the cooling account at 0", uploads)
	}
}

// 新号存活时间短：一次只建一个号，相邻两次建号之间随机等待 30–60 秒。
func TestAccountSupplySpacesOutOrders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			json.NewEncoder(w).Encode(map[string]any{"request_id": body["request_id"], "status": "running"})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"request_id": r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:], "status": "running"})
	}))
	defer server.Close()
	env, tasks, supply := newTaskEnv(t)
	ctx := context.Background()
	env.config.Registration = config.Registration{DemandEnabled: boolPointer(true), BaseURL: server.URL, APIKey: "secret", MinImageQuota: intPointer(0)}
	clock := time.Now()
	supply.now = func() time.Time { return clock }
	tasks.Submit(ctx, Identity{ID: "key-1"}, ImageAPITaskInput{ClientTaskID: "job-1", RemainingImages: 100, Request: ImageRequest{Prompt: "cat", Count: 4}})
	count := func() int {
		orders, _ := env.repo.RegistrationOrders(ctx)
		return len(orders)
	}
	supply.tick(ctx)
	if count() != 1 {
		t.Fatalf("first tick orders = %d, want 1", count())
	}
	wait := supply.nextOrderAt.Sub(clock)
	if wait < 30*time.Second || wait > 60*time.Second {
		t.Fatalf("next order wait = %s, want 30s–60s", wait)
	}
	// 等待期内不建新号
	clock = clock.Add(wait - time.Second)
	supply.tick(ctx)
	if count() != 1 {
		t.Fatalf("orders inside the wait = %d, want 1", count())
	}
	clock = clock.Add(time.Second)
	supply.tick(ctx)
	if count() != 2 {
		t.Fatalf("orders after the wait = %d, want 2", count())
	}
	// 区间可配置，最大值小于最小值时取最小值
	settings := config.Registration{OrderIntervalMinSeconds: intPointer(10), OrderIntervalMaxSeconds: intPointer(5)}.Normalized()
	for range 20 {
		if delay := randomOrderDelay(settings); delay != 10*time.Second {
			t.Fatalf("delay = %s, want 10s", delay)
		}
	}
	defaults := config.Registration{}.Normalized()
	for range 50 {
		if delay := randomOrderDelay(defaults); delay < 30*time.Second || delay > 60*time.Second {
			t.Fatalf("default delay = %s, want 30s–60s", delay)
		}
	}
}

// 对话按需补号：巡检门槛都设为 0 时，没有请求就不建号；有请求在等对话账号时才建号，请求结束后需求消失。
func TestAccountSupplyCreatesTextAccountsOnDemand(t *testing.T) {
	env, _, supply := newTaskEnv(t)
	ctx := context.Background()
	env.config.Registration = config.Registration{DemandEnabled: boolPointer(true), TextEnabled: boolPointer(true), BaseURL: newRegistrationServer(t), APIKey: "k",
		MinImageQuota: intPointer(0), MinTextAccounts: intPointer(0), MinTextQuota: intPointer(0)}
	supply.orderDelay = func(config.RegistrationSettings) time.Duration { return 0 }
	supply.tick(ctx)
	if orders, _ := env.repo.RegistrationOrders(ctx); len(orders) != 0 {
		t.Fatalf("idle orders = %d, want none", len(orders))
	}
	done := supply.TextWaitStarted()
	supply.tick(ctx)
	orders, _ := env.repo.RegistrationOrders(ctx)
	if len(orders) != 1 || !orders[0].RequireText || orders[0].RequireImage || orders[0].Trigger != "demand" {
		t.Fatalf("orders = %+v, want one text demand order", orders)
	}
	if status := supply.Status(ctx); status["text_waiters"] != 1 || status["text_demand_required"] != 1 {
		t.Fatalf("status = %v", status)
	}
	// 注册中的订单已覆盖需求，不重复下单
	supply.tick(ctx)
	if orders, _ := env.repo.RegistrationOrders(ctx); len(orders) != 1 {
		t.Fatalf("orders = %d, want still 1 while registering", len(orders))
	}
	done()
	done()
	if supply.textWaiting() != 0 {
		t.Fatalf("waiters = %d after release", supply.textWaiting())
	}
}

// 等待对话账号的请求会登记为对话需求，结束（超时或取消）后撤销登记。
func TestTextTokenWaitRegistersDemand(t *testing.T) {
	env, _, supply := newTaskEnv(t)
	env.config.Registration = config.Registration{TextEnabled: boolPointer(true), AccountWaitSeconds: intPointer(30)}
	logs := NewLogService(env.repo)
	ai := NewAIService(env.accounts, nil, nil, logs, env.proxy, env.config)
	ai.SetSupply(supply)
	callLog := logs.NewCallLog(Identity{ID: "key-1"}, "/v1/chat/completions", "auto", "test", "", time.Now())
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ai.textTokenWithWait(ctx, map[string]bool{}, nil, "auto", callLog)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for supply.textWaiting() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("waiting request was not registered as text demand")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	wg.Wait()
	if supply.textWaiting() != 0 {
		t.Fatalf("waiters = %d after the request ended", supply.textWaiting())
	}
}

// 缺几个号就同时注册几个（不超过最大并发）：前一个还在注册时，间隔一到就发下一个建号请求。
func TestAccountSupplyRegistersShortfallInParallel(t *testing.T) {
	env, tasks, supply := newTaskEnv(t)
	ctx := context.Background()
	// warmup_seconds 很长时旧的估算只给 1 个并发，现在不再受它限制
	env.config.Registration = config.Registration{DemandEnabled: boolPointer(true), BaseURL: newRegistrationServer(t), APIKey: "k", MinImageQuota: intPointer(0), WarmupSeconds: intPointer(3600), AccountCapacity: intPointer(20)}
	clock := time.Now()
	supply.now = func() time.Time { return clock }
	tasks.Submit(ctx, Identity{ID: "key-1"}, ImageAPITaskInput{ClientTaskID: "job-1", RemainingImages: 60, Request: ImageRequest{Prompt: "cat", Count: 4}})
	active := func() int {
		orders, _ := env.repo.RegistrationOrders(ctx)
		count := 0
		for _, order := range orders {
			if orderActive(order.Status) {
				count++
			}
		}
		return count
	}
	for step := 1; step <= 4; step++ {
		supply.tick(ctx)
		want := min(step, 3)
		if got := active(); got != want {
			t.Fatalf("after %d spaced ticks registering = %d, want %d (status %v)", step, got, want, supply.Status(ctx))
		}
		clock = clock.Add(61 * time.Second)
	}
	if status := supply.Status(ctx); status["target_concurrency"] != 3 {
		t.Fatalf("target_concurrency = %v, want 3", status["target_concurrency"])
	}
}

// 验证时发现的失效账号会被移入异常列表；全是这种失败时按缺号处理（任务回队列等补号），
// 网络、代理等其他验证失败仍报验证失败。
func TestOnlyInvalidatedAccountsTreatedAsNoAccount(t *testing.T) {
	token := testToken("dead@example.com")
	invalidated := validationDiagnostic(chatgpt.ErrTokenInvalidated, token)
	unauthorized := validationDiagnostic(&chatgpt.UpstreamHTTPError{StatusCode: 401, Context: "/backend-api/me"}, token)
	proxy := validationDiagnostic(errors.New("proxyconnect tcp: connection refused"), token)
	if !onlyInvalidatedAccounts([]map[string]any{invalidated, unauthorized}) {
		t.Fatalf("invalidated-only failures should count as no account: %v %v", invalidated, unauthorized)
	}
	if onlyInvalidatedAccounts([]map[string]any{invalidated, proxy}) || onlyInvalidatedAccounts(nil) {
		t.Fatal("mixed or empty failures must still report validation failure")
	}
}

func refImages(prefix string, count int) ([][]byte, []string) {
	images, digests := make([][]byte, count), make([]string, count)
	for index := range images {
		images[index] = []byte(fmt.Sprintf("%s-image-%d", prefix, index))
		digests[index] = ReferenceDigest(images[index])
	}
	return images, digests
}

// 几个任务同时选号时，选中即预留要上传的参考图：新号 15 次上传只够一个 10 张参考图的商品，
// 第二个商品要换号或等号，不能两个一起挤上去把上传次数用光。
func TestUploadHoldsKeepConcurrentTasksOffTheSameNewAccount(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	now := time.Now()
	// 开启按需补号：没有能传完整参考图的账号时等补号，不走裁剪参考图兜底
	env.config.Registration = config.Registration{DemandEnabled: boolPointer(true)}
	fresh := env.add(t, "fresh@example.com", repository.Account{Quota: 25, UploadRemaining: intPointer(15)})
	_, digestsA := refImages("a", 10)
	_, digestsB := refImages("b", 10)
	selectionA := ImageSelection{Routes: []string{"web"}, Digests: digestsA}
	selectionB := ImageSelection{Routes: []string{"web"}, Digests: digestsB}

	ok, releaseA := env.accounts.holdReferenceUploads(fresh, selectionA, now)
	if !ok {
		t.Fatal("first product should get the fresh account")
	}
	// 同一商品的其他几张图共用这批参考图，可以继续用这个号
	if ok, releaseSame := env.accounts.holdReferenceUploads(fresh, selectionA, now); !ok {
		t.Fatal("images of the same product share the held references")
	} else {
		releaseSame()
	}
	// 另一个商品要再传 10 张，15 - 10 = 5 不够
	if env.accounts.canUploadReferences(fresh, selectionB, now) {
		t.Fatal("second product must not pile onto the fresh account")
	}
	if ok, _ := env.accounts.holdReferenceUploads(fresh, selectionB, now); ok {
		t.Fatal("hold for the second product should be refused")
	}
	// 只有这一个号时，第二个商品选不到号（回队列等补号）；有另一个号时选另一个
	if _, _, err := env.accounts.claimImageAccount(ctx, selectionB, map[string]bool{}); err == nil {
		t.Fatal("second product should find no account while the fresh one is held")
	}
	env.add(t, "other@example.com", repository.Account{Quota: 25, UploadRemaining: intPointer(15)})
	picked, _, err := env.accounts.claimImageAccount(ctx, selectionB, map[string]bool{})
	if err != nil || *picked.Email != "other@example.com" {
		t.Fatalf("second product picked %v err=%v, want other@example.com", picked.Email, err)
	}
	env.accounts.releaseImageAccount(ctx, picked)
	// 补号统计也扣掉预留
	accounts, _ := env.accounts.ImageSupplyAccounts(ctx, []DemandGroup{{Images: 4, Digests: digestsB}})
	for _, account := range accounts {
		if account.Uploads == 5 {
			releaseA()
			releaseA()
			if env.accounts.canUploadReferences(fresh, selectionB, now) != true {
				t.Fatal("released hold should give the uploads back")
			}
			return
		}
	}
	t.Fatalf("supply accounts = %+v, want the fresh account at 5 uploads", accounts)
}

// 参考图传完后已缓存、数据库里的剩余次数也已扣减，预留不再重复扣。
func TestUploadHoldsDoNotDoubleCountUploadedReferences(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	now := time.Now()
	images, digests := refImages("a", 10)
	account := env.add(t, "fresh@example.com", repository.Account{Quota: 25, UploadRemaining: intPointer(5)})
	ok, release := env.accounts.holdReferenceUploads(account, ImageSelection{Routes: []string{"web"}, Digests: digests}, now)
	if ok {
		t.Fatal("5 uploads cannot hold 10 references")
	}
	account = env.add(t, "big@example.com", repository.Account{Quota: 25, UploadRemaining: intPointer(15)})
	ok, release = env.accounts.holdReferenceUploads(account, ImageSelection{Routes: []string{"web"}, Digests: digests}, now)
	if !ok {
		t.Fatal("15 uploads should hold 10 references")
	}
	defer release()
	for _, image := range images {
		env.accounts.References().GetOrUpload(ctx, "big@example.com", image, func() (map[string]any, error) {
			return map[string]any{"file_id": "f"}, nil
		})
	}
	env.repo.UpdateAccount(ctx, "big@example.com", map[string]any{"upload_remaining": 5})
	account, _ = env.repo.AccountByEmail(ctx, "big@example.com")
	_, small := refImages("c", 5)
	if !env.accounts.canUploadReferences(account, ImageSelection{Routes: []string{"web"}, Digests: small}, now) {
		t.Fatal("uploaded references are already deducted; the remaining 5 uploads should be usable")
	}
}

// 未开启补号时保留裁剪参考图兜底，但也要扣掉其他任务已预留的上传次数。
func TestLastResortRespectsHoldsWhenSupplyIsOff(t *testing.T) {
	env := newTestEnv(t)
	now := time.Now()
	fresh := env.add(t, "fresh@example.com", repository.Account{Quota: 25, UploadRemaining: intPointer(15)})
	_, digestsA := refImages("a", 12)
	_, digestsB := refImages("b", 10)
	selectionB := ImageSelection{Routes: []string{"web"}, Digests: digestsB}
	if !env.accounts.canAttemptLastResort(fresh, selectionB, now) {
		t.Fatal("15 free uploads should allow a last-resort attempt")
	}
	ok, release := env.accounts.holdReferenceUploads(fresh, ImageSelection{Routes: []string{"web"}, Digests: digestsA}, now)
	if !ok {
		t.Fatal("hold should succeed")
	}
	defer release()
	// 15 - 12 = 3，刚好够兜底下限
	if !env.accounts.canAttemptLastResort(fresh, selectionB, now) {
		t.Fatal("3 unheld uploads should still allow a last-resort attempt")
	}
	env.config.Registration = config.Registration{DemandEnabled: boolPointer(true)}
	if env.accounts.canAttemptLastResort(fresh, selectionB, now) {
		t.Fatal("last resort must be off while account supply is enabled")
	}
}
