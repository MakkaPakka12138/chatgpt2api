package repository

import (
	"context"
	"path/filepath"
	"testing"
)

func openTestRepo(t *testing.T) *Repository {
	t.Helper()
	repo, err := Open("sqlite:///" + filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	return repo
}

func saveAccount(t *testing.T, repo *Repository, email string, values Account) Account {
	t.Helper()
	values.Email = &email
	if values.AccessToken == "" {
		values.AccessToken = "token-" + email
	}
	if values.Status == "" {
		values.Status = StatusNormal
	}
	if values.Type == "" {
		values.Type = "free"
	}
	values.AccountID, values.CreatedAt = "acc", "2026-11-22T00:00:00Z"
	if _, _, err := repo.SaveAccounts(context.Background(), []Account{values}); err != nil {
		t.Fatal(err)
	}
	item, err := repo.AccountByEmail(context.Background(), email)
	if err != nil {
		t.Fatal(err)
	}
	return item
}

func TestImageCandidatesFilters(t *testing.T) {
	repo := openTestRepo(t)
	ctx := context.Background()
	email := "a@example.com"
	saveAccount(t, repo, email, Account{Quota: 5})

	for _, test := range []struct {
		name     string
		routes   []string
		plans    []string
		excluded []string
		want     int
	}{
		{"available", []string{"web"}, nil, nil, 1},
		{"excluded", []string{"web"}, nil, []string{email}, 0},
		{"codex route needs codex account", []string{"codex"}, nil, nil, 0},
		{"plan mismatch", []string{"web"}, []string{"plus"}, nil, 0},
	} {
		items, err := repo.ImageCandidates(ctx, test.routes, test.plans, test.excluded, false)
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		if len(items) != test.want {
			t.Errorf("%s: got %d candidates, want %d", test.name, len(items), test.want)
		}
	}

	if _, err := repo.UpdateAccount(ctx, email, map[string]any{"quota": 0}); err != nil {
		t.Fatal(err)
	}
	if items, err := repo.ImageCandidates(ctx, []string{"web"}, nil, nil, false); err != nil || len(items) != 0 {
		t.Fatalf("quota exhausted: candidates = %d, err = %v", len(items), err)
	}
}

func TestClaimImageAccountRespectsConcurrency(t *testing.T) {
	repo := openTestRepo(t)
	ctx := context.Background()
	account := saveAccount(t, repo, "a@example.com", Account{Quota: 5})
	for index := 0; index < 2; index++ {
		if _, ok, err := repo.ClaimImageAccount(ctx, account.ID, []string{"web"}, nil, 2); err != nil || !ok {
			t.Fatalf("claim %d: ok=%v err=%v", index, ok, err)
		}
	}
	if _, ok, _ := repo.ClaimImageAccount(ctx, account.ID, []string{"web"}, nil, 2); ok {
		t.Fatal("claim beyond concurrency limit succeeded")
	}
}

func TestSequentialOrderingUsesStorageOrder(t *testing.T) {
	repo := openTestRepo(t)
	ctx := context.Background()
	used := "2026-11-01T00:00:00Z"
	saveAccount(t, repo, "first@example.com", Account{Quota: 5, LastUsedAt: &[]string{"2026-12-01T00:00:00Z"}[0]})
	saveAccount(t, repo, "second@example.com", Account{Quota: 5, LastUsedAt: &used})
	sequential, _ := repo.ImageCandidates(ctx, []string{"web"}, nil, nil, true)
	roundRobin, _ := repo.ImageCandidates(ctx, []string{"web"}, nil, nil, false)
	if *sequential[0].Email != "first@example.com" {
		t.Fatalf("sequential picked %s first", *sequential[0].Email)
	}
	if *roundRobin[0].Email != "second@example.com" {
		t.Fatalf("round robin picked %s first", *roundRobin[0].Email)
	}
	text, err := repo.NextTextAccount(ctx, nil, nil, true)
	if err != nil || *text.Email != "first@example.com" {
		t.Fatalf("sequential text account = %v, %v", text.Email, err)
	}
}

func TestQuarantineKeepsCredentialsOutOfPool(t *testing.T) {
	repo := openTestRepo(t)
	ctx := context.Background()
	email := "a@example.com"
	saveAccount(t, repo, email, Account{Quota: 5, RefreshToken: "refresh"})
	if moved, err := repo.QuarantineAccount(ctx, email, "test", "reason", "2026-12-01T00:00:00Z"); err != nil || !moved {
		t.Fatalf("quarantine: %v %v", moved, err)
	}
	// 重复隔离不算新移入，也不覆盖首次隔离时间与来源
	if moved, err := repo.QuarantineAccount(ctx, email, "again", "later", "2026-12-02T00:00:00Z"); err != nil || moved {
		t.Fatalf("repeat quarantine: %v %v", moved, err)
	}
	if account, _ := repo.AccountByEmail(ctx, email); *account.QuarantinedAt != "2026-12-01T00:00:00Z" || *account.QuarantineEvent != "test" {
		t.Fatalf("first quarantine overwritten: %s %s", *account.QuarantinedAt, *account.QuarantineEvent)
	}
	if items, _ := repo.Accounts(ctx); len(items) != 0 {
		t.Fatalf("quarantined account still in pool: %d", len(items))
	}
	if items, _, _, _ := repo.AccountPage(ctx, 1, 10, "", "", ""); len(items) != 0 {
		t.Fatal("quarantined account listed in the pool page")
	}
	abnormal, err := repo.AbnormalAccounts(ctx)
	if err != nil || len(abnormal) != 1 || abnormal[0].RefreshToken != "refresh" {
		t.Fatalf("abnormal list = %#v, %v", abnormal, err)
	}
	summary, _ := repo.AccountSummary(ctx)
	if summary["quarantined"] != 1 || summary["total"] != 0 {
		t.Fatalf("summary = %v", summary)
	}
	// 恢复后的正常账号不能被异常列表的删除误删
	if err := repo.ClearQuarantine(ctx, email, map[string]any{"status": StatusNormal}); err != nil {
		t.Fatal(err)
	}
	if removed, _ := repo.DeleteAbnormalAccounts(ctx, []string{email}); removed != 0 {
		t.Fatal("deleted a recovered account")
	}
}

func TestReserveUploadOnlyWhenKnown(t *testing.T) {
	repo := openTestRepo(t)
	ctx := context.Background()
	saveAccount(t, repo, "unknown@example.com", Account{Quota: 5})
	one := 1
	saveAccount(t, repo, "known@example.com", Account{Quota: 5, UploadRemaining: &one})
	if reserved, _ := repo.ReserveUpload(ctx, "unknown@example.com"); reserved {
		t.Fatal("reserved an unknown upload quota")
	}
	if reserved, _ := repo.ReserveUpload(ctx, "known@example.com"); !reserved {
		t.Fatal("did not reserve a known upload quota")
	}
	if reserved, _ := repo.ReserveUpload(ctx, "known@example.com"); reserved {
		t.Fatal("reserved beyond the known upload quota")
	}
	repo.RestoreUpload(ctx, "known@example.com")
	item, _ := repo.AccountByEmail(ctx, "known@example.com")
	if item.UploadRemaining == nil || *item.UploadRemaining != 1 {
		t.Fatalf("upload remaining after restore = %v", item.UploadRemaining)
	}
}
