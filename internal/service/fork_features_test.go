package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
	chatgpt "github.com/basketikun/chatgpt2api/internal/upstream"
)

func testToken(email string) string {
	payload, _ := json.Marshal(map[string]any{"https://api.openai.com/profile": map[string]any{"email": email}, "https://api.openai.com/auth": map[string]any{"chatgpt_plan_type": "free"}})
	return "header." + base64.RawURLEncoding.EncodeToString(payload) + ".signature"
}

type testEnv struct {
	repo     *repository.Repository
	config   *config.Config
	proxy    *ProxyService
	pool     *ProxyPoolService
	accounts *AccountService
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	cfg := &config.Config{Image: config.ImageSettings{AccountConcurrency: 1}}
	proxy := NewProxyService(cfg)
	pool := NewProxyPoolService(repo, cfg, func(context.Context, string) ProbeResult { return ProbeResult{OK: true, Category: "ok"} })
	proxy.SetPool(pool)
	return &testEnv{repo: repo, config: cfg, proxy: proxy, pool: pool, accounts: NewAccountService(repo, proxy)}
}

func (e *testEnv) add(t *testing.T, email string, values repository.Account) repository.Account {
	t.Helper()
	values.Email, values.AccessToken, values.AccountID, values.CreatedAt = &email, testToken(email), "acc", "2026-11-22T00:00:00Z"
	if values.Status == "" {
		values.Status = repository.StatusNormal
	}
	if values.Type == "" {
		values.Type = "free"
	}
	if values.Quota == 0 {
		values.Quota = 5
	}
	if _, _, err := e.repo.SaveAccounts(context.Background(), []repository.Account{values}); err != nil {
		t.Fatal(err)
	}
	item, _ := e.repo.AccountByEmail(context.Background(), email)
	return item
}

func intPointer(value int) *int { return &value }

func TestReferenceCacheUploadsOncePerAccount(t *testing.T) {
	cache := NewReferenceCache()
	var uploads atomic.Int32
	release := make(chan struct{})
	upload := func() (map[string]any, error) {
		uploads.Add(1)
		<-release
		return map[string]any{"file_id": "file-1"}, nil
	}
	var wait sync.WaitGroup
	results := make([]bool, 3)
	for index := range 3 {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			_, reused, err := cache.GetOrUpload(context.Background(), "a@example.com", []byte("image"), upload)
			if err != nil {
				t.Error(err)
			}
			results[index] = reused
		}(index)
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wait.Wait()
	if uploads.Load() != 1 {
		t.Fatalf("uploaded %d times, want 1", uploads.Load())
	}
	reusedCount := 0
	for _, reused := range results {
		if reused {
			reusedCount++
		}
	}
	if reusedCount != 2 {
		t.Fatalf("reused %d times, want 2", reusedCount)
	}
	if cache.Missing("a@example.com", []string{ReferenceDigest([]byte("image"))}) != 0 {
		t.Fatal("cached image still reported missing")
	}
	if cache.Missing("b@example.com", []string{ReferenceDigest([]byte("image"))}) != 1 {
		t.Fatal("file IDs must not be shared across accounts")
	}
	if !cache.Protected("a@example.com", []string{"file-1"}) {
		t.Fatal("cached file is not protected")
	}
	cache.Release("a@example.com", []string{"file-1", "file-1", "file-1"})
	cache.Invalidate("a@example.com", nil)
	if cache.Protected("a@example.com", []string{"file-1"}) {
		t.Fatal("released and invalidated file is still protected")
	}
}

func TestReferenceCacheDoesNotCacheFailuresAndExpires(t *testing.T) {
	cache := NewReferenceCache()
	now := time.Now()
	cache.now = func() time.Time { return now }
	if _, _, err := cache.GetOrUpload(context.Background(), "a", []byte("x"), func() (map[string]any, error) { return nil, errors.New("boom") }); err == nil {
		t.Fatal("expected upload error")
	}
	if cache.Missing("a", []string{ReferenceDigest([]byte("x"))}) != 1 {
		t.Fatal("failed upload was cached")
	}
	cache.GetOrUpload(context.Background(), "a", []byte("x"), func() (map[string]any, error) { return map[string]any{"file_id": "f"}, nil })
	now = now.Add(time.Hour + time.Second)
	if cache.Missing("a", []string{ReferenceDigest([]byte("x"))}) != 1 {
		t.Fatal("cache entry did not expire after one hour")
	}
}

func TestUploadRemainingExpiresAtReset(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	past, future := "2026-11-30T23:00:00Z", "2026-12-01T01:00:00Z"
	if value := uploadRemaining(repository.Account{UploadRemaining: intPointer(5), UploadResetAt: &past}, now); value != nil {
		t.Fatalf("expired quota = %v, want unknown", *value)
	}
	if value := uploadRemaining(repository.Account{UploadRemaining: intPointer(5), UploadResetAt: &future}, now); value == nil || *value != 5 {
		t.Fatal("future reset should keep the known quota")
	}
}

func TestClaimPrefersHighUploadQuotaThenFallback(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.add(t, "low@example.com", repository.Account{UploadRemaining: intPointer(5)})
	env.add(t, "high@example.com", repository.Account{UploadRemaining: intPointer(30)})
	selection := ImageSelection{Routes: []string{"web"}, Digests: []string{"d1", "d2"}}
	account, lastResort, err := env.accounts.claimImageAccount(ctx, selection, map[string]bool{})
	if err != nil || lastResort || *account.Email != "high@example.com" {
		t.Fatalf("picked %v lastResort=%v err=%v, want high quota account", account.Email, lastResort, err)
	}
	// high 的并发槽位已满，备用的低额度账号可以覆盖本次上传
	account, lastResort, err = env.accounts.claimImageAccount(ctx, selection, map[string]bool{})
	if err != nil || lastResort || *account.Email != "low@example.com" {
		t.Fatalf("picked %v lastResort=%v err=%v, want low quota fallback", account.Email, lastResort, err)
	}
}

func TestClaimLastResortAndTruncation(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.add(t, "tiny@example.com", repository.Account{UploadRemaining: intPointer(2)})
	env.add(t, "three@example.com", repository.Account{UploadRemaining: intPointer(3)})
	digests := []string{"d1", "d2", "d3", "d4"}
	account, lastResort, err := env.accounts.claimImageAccount(ctx, ImageSelection{Routes: []string{"web"}, Digests: digests}, map[string]bool{})
	if err != nil || !lastResort || *account.Email != "three@example.com" {
		t.Fatalf("picked %v lastResort=%v err=%v, want last resort with 3 uploads", account.Email, lastResort, err)
	}
	if keep := env.accounts.ReferenceKeepCount(ctx, "three@example.com", digests); keep != 3 {
		t.Fatalf("keep = %d, want 3", keep)
	}
	if keep := env.accounts.ReferenceKeepCount(ctx, "tiny@example.com", digests); keep != 2 {
		t.Fatalf("keep = %d, want 2 (caller skips truncation below 3)", keep)
	}
	_, _, err = env.accounts.claimImageAccount(ctx, ImageSelection{Routes: []string{"web"}, Digests: digests}, map[string]bool{"three@example.com": true})
	var selectionErr *AccountSelectionError
	if !errors.As(err, &selectionErr) || selectionErr.Code != "insufficient_quota" {
		t.Fatalf("expected no available account, got %v", err)
	}
}

func TestUploadCooldownExcludesNewUploadsButNotCachedReferences(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.add(t, "a@example.com", repository.Account{})
	env.accounts.MarkUploadLimited(ctx, "a@example.com", "limit", 2760)
	account, _ := env.repo.AccountByEmail(ctx, "a@example.com")
	selection := ImageSelection{Routes: []string{"web"}, Digests: []string{ReferenceDigest([]byte("img"))}}
	if env.accounts.canUploadReferences(account, selection, time.Now()) {
		t.Fatal("account in upload cooldown accepted new uploads")
	}
	if _, err := env.accounts.ReserveUpload(ctx, "a@example.com"); chatgpt.AsUploadLimit(err) == nil {
		t.Fatalf("reserve during cooldown = %v, want upload limit", err)
	}
	env.accounts.References().GetOrUpload(ctx, "a@example.com", []byte("img"), func() (map[string]any, error) { return map[string]any{"file_id": "f"}, nil })
	if !env.accounts.canUploadReferences(account, selection, time.Now()) {
		t.Fatal("fully cached references should not need upload quota")
	}
	if account.Quota != 5 || account.Status != repository.StatusNormal {
		t.Fatal("upload cooldown must not change image quota or status")
	}
}

func TestReserveAndFinishUpload(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.add(t, "a@example.com", repository.Account{UploadRemaining: intPointer(2)})
	reserved, err := env.accounts.ReserveUpload(ctx, "a@example.com")
	if err != nil || !reserved {
		t.Fatalf("reserve: %v %v", reserved, err)
	}
	env.accounts.FinishUpload(ctx, "a@example.com", reserved, false)
	account, _ := env.repo.AccountByEmail(ctx, "a@example.com")
	if *account.UploadRemaining != 2 {
		t.Fatalf("unused reservation not returned: %d", *account.UploadRemaining)
	}
	reserved, _ = env.accounts.ReserveUpload(ctx, "a@example.com")
	env.accounts.FinishUpload(ctx, "a@example.com", reserved, true)
	account, _ = env.repo.AccountByEmail(ctx, "a@example.com")
	if *account.UploadRemaining != 1 {
		t.Fatalf("consumed upload not deducted: %d", *account.UploadRemaining)
	}
}

func TestRemoveInvalidQuarantinesInsteadOfDeleting(t *testing.T) {
	env := newTestEnv(t)
	env.config.Account.AutoRemoveInvalid = true
	ctx := context.Background()
	env.add(t, "a@example.com", repository.Account{RefreshToken: "refresh"})
	logs := NewLogService(env.repo)
	env.accounts.SetLogs(logs)
	env.accounts.RemoveInvalid(ctx, testToken("a@example.com"), "test", "Bearer secret-token failed")
	// 已隔离账号再次失效只保留一条“移入隔离”日志
	env.accounts.RemoveInvalid(ctx, testToken("a@example.com"), "again", "failed again")
	if _, total, _ := env.repo.Logs(ctx, repository.LogFilter{}, 1, 10); total != 1 {
		t.Fatalf("quarantine logs = %d, want 1", total)
	}
	items, err := env.accounts.AbnormalAccounts(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("abnormal accounts = %v, %v", items, err)
	}
	if _, ok := items[0]["refresh_token"]; ok {
		t.Fatal("abnormal list exposes refresh token")
	}
	if reason := *items[0]["quarantine_reason"].(*string); strings.Contains(reason, "secret-token") {
		t.Fatalf("quarantine reason not redacted: %s", reason)
	}
	account, _ := env.repo.AccountByEmail(ctx, "a@example.com")
	if account.RefreshToken != "refresh" || account.QuarantinedAt == nil {
		t.Fatal("quarantined account lost credentials or quarantine marker")
	}
	if removed, _ := env.accounts.DeleteAbnormal(ctx, []string{testToken("a@example.com")}); removed != 1 {
		t.Fatal("abnormal account not deleted")
	}
}

func TestProxyPoolRoutingAndMigration(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.config.ProxyPool.Enabled = true
	probeOK := map[string]bool{}
	env.pool.probe = func(_ context.Context, proxyURL string) ProbeResult {
		if probeOK[proxyURL] {
			return ProbeResult{OK: true, Category: "ok", ExitIP: proxyURL[len(proxyURL)-1:]}
		}
		return ProbeResult{Category: "network_error"}
	}
	firstURL, secondURL := "http://10.0.0.1:8001", "http://10.0.0.2:8002"
	probeOK[firstURL], probeOK[secondURL] = true, true
	first, err := env.pool.SaveNode(ctx, "", ProxyNodeInput{Name: "first", URL: &firstURL, MaxConcurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	second, _ := env.pool.SaveNode(ctx, "", ProxyNodeInput{Name: "second", URL: &secondURL, MaxConcurrency: 1})
	env.pool.Check(ctx, first)
	env.pool.Check(ctx, second)
	account := env.add(t, "a@example.com", repository.Account{})
	dedicated := env.add(t, "b@example.com", repository.Account{Proxy: "http://dedicated:9000"})
	route := env.pool.Route(ctx, account)
	if route == nil || route.NodeID == "" {
		t.Fatal("account without dedicated proxy was not assigned a pool node")
	}
	if env.pool.Route(ctx, dedicated) != nil || env.proxy.AccountProxy(dedicated) != "http://dedicated:9000" {
		t.Fatal("dedicated proxy was overridden by the pool")
	}
	if !env.pool.Reserve(ctx, account) || env.pool.Reserve(ctx, account) {
		t.Fatal("node concurrency limit not enforced")
	}
	env.pool.Release("a@example.com")
	assigned := route.NodeID
	failedURL := firstURL
	if assigned == second {
		failedURL = secondURL
	}
	probeOK[failedURL] = false
	for range proxyPoolFailureThreshold {
		env.pool.Check(ctx, assigned)
	}
	moved := env.pool.Route(ctx, account)
	if moved == nil || moved.NodeID == assigned {
		t.Fatalf("binding not migrated after confirmed failure: %#v", moved)
	}
	// 关闭代理池后恢复原有路由
	env.config.ProxyPool.Enabled = false
	if env.proxy.AccountProxy(account) != "" {
		t.Fatal("disabled pool still routes the account")
	}
}

func TestUnifiedProxyFailover(t *testing.T) {
	cfg := &config.Config{Proxy: "http://primary:8000", Resilience: config.Resilience{Enabled: true, BackupProxyURL: "http://backup:8001", FailoverCooldownSecs: 60}}
	proxy := NewProxyService(cfg)
	if url, _ := proxy.proxy("", false, true); url != "http://primary:8000" {
		t.Fatalf("initial route = %s", url)
	}
	proxy.ReportTransport("", false, errors.New("proxyconnect tcp: dial tcp: connection refused"))
	if url, source := proxy.proxy("", false, true); url != "http://backup:8001" || source != "backup" {
		t.Fatalf("after failure route = %s (%s), want backup", url, source)
	}
	if url, _ := proxy.proxy("http://dedicated:9", false, true); url != "http://dedicated:9" {
		t.Fatal("dedicated proxy must not take part in failover")
	}
	if !proxy.FailoverStatus()["active"].(bool) {
		t.Fatal("failover status not active")
	}
	proxy.ReportTransport("", false, errors.New("dial tcp: connection refused"))
	if url, _ := proxy.proxy("", false, true); url != "http://primary:8000" {
		t.Fatalf("backup failure should return to primary, got %s", url)
	}
}

func TestPoolStatusSnapshot(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.add(t, "a@example.com", repository.Account{Quota: 4, UploadRemaining: intPointer(30)})
	env.add(t, "b@example.com", repository.Account{Quota: 2, UploadRemaining: intPointer(5)})
	env.add(t, "c@example.com", repository.Account{Status: repository.StatusLimited, Quota: 0})
	env.add(t, "d@example.com", repository.Account{IsCodex: true, Quota: 1})
	env.repo.QuarantineAccount(ctx, "c@example.com", "test", "", "2026-12-01T00:00:00Z")
	status := NewPoolStatusService(env.repo, env.config)
	result, err := status.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(result)
	text := string(data)
	for _, expected := range []string{`"status":"ok"`, `"in_pool":3`, `"quarantined":1`, `"total":4`, `"remaining_total":7`, `"low_accounts":1`, `"eligible_accounts":1`, `"not_applicable_accounts":1`} {
		if !strings.Contains(text, expected) {
			t.Errorf("pool status missing %s: %s", expected, text)
		}
	}
	if strings.Contains(text, "@example.com") || strings.Contains(text, "header.") {
		t.Fatal("pool status leaked account identifiers")
	}
}

func TestReferenceCleanupWaitsForProtectedFiles(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	cleanup := NewReferenceCleanup(env.repo, env.accounts, env.proxy)
	deleted := []string{}
	cleanup.delete = func(_ context.Context, _ string, conversationID string) error {
		deleted = append(deleted, conversationID)
		return nil
	}
	env.accounts.References().GetOrUpload(ctx, "a@example.com", []byte("img"), func() (map[string]any, error) { return map[string]any{"file_id": "f1"}, nil })
	cleanup.Defer(ctx, "a@example.com", "conv-1", []string{"f1"})
	cleanup.Sweep(ctx)
	if len(deleted) != 0 {
		t.Fatal("conversation deleted while its file was cached and in use")
	}
	env.accounts.References().Release("a@example.com", []string{"f1"})
	env.accounts.References().Invalidate("a@example.com", nil)
	cleanup.Sweep(ctx)
	if len(deleted) != 1 {
		t.Fatal("conversation not deleted after its files were released")
	}
	jobs, _ := env.repo.ReferenceCleanupJobs(ctx)
	if len(jobs) != 0 {
		t.Fatal("finished cleanup job not removed")
	}
}

func TestNetworkTraceFields(t *testing.T) {
	trace := NewNetworkTrace()
	first := trace.StartAttempt("secret-token")
	done := first.Step("conversation_submit", "POST", "https://chatgpt.com/backend-api/f/conversation")
	done(0, errors.New("dial tcp: lookup chatgpt.com: no such host"))
	first.Set(map[string]any{"status": "failed", "retry_action": "reconnect"})
	first.Finish(trace.RequestID)
	second := trace.StartAttempt("secret-token")
	second.Set(map[string]any{"status": "success"})
	second.Finish(trace.RequestID)
	fields := trace.Fields()
	data, _ := json.Marshal(fields)
	text := string(data)
	if strings.Contains(text, "secret-token") {
		t.Fatal("trace leaked the token")
	}
	for _, expected := range []string{`"retry_count":1`, `"recovered":true`, `"error_category":"dns_failed"`, `"stage":"conversation_submit"`} {
		if !strings.Contains(text, expected) {
			t.Errorf("trace missing %s: %s", expected, text)
		}
	}
}

func TestTimeRangeUsesExclusiveUTCBounds(t *testing.T) {
	timeRange, err := ParseTimeRange("2026-09-30T15:00:00Z", "2026-10-01T15:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	if !timeRange.Contains("2026-10-01 05:10:58") {
		t.Fatal("legacy naive time should be parsed as UTC")
	}
	if timeRange.Contains("2026-10-01T15:00:00Z") {
		t.Fatal("end bound must be exclusive")
	}
	if !timeRange.Contains("2026-10-01T23:59:00+09:00") {
		t.Fatal("offset time should keep its instant")
	}
	if _, err := ParseTimeRange("2026-10-01T00:00:00", ""); err == nil {
		t.Fatal("time range without timezone accepted")
	}
}

func TestValidationDiagnosticRedactsSecrets(t *testing.T) {
	token := testToken("a@example.com")
	diagnostic := validationDiagnostic(errors.New("proxyconnect tcp http://user:pass@proxy:8080 Bearer "+token+" failed"), token)
	text := diagnostic["error"].(string)
	if strings.Contains(text, "user:pass") || strings.Contains(text, token) {
		t.Fatalf("diagnostic leaked secrets: %s", text)
	}
	if diagnostic["category"] != "proxy_connection" {
		t.Fatalf("category = %v", diagnostic["category"])
	}
}
