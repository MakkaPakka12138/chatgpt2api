package repository

import (
	"context"
	"testing"
)

func TestLimitsProgressMapUpdateRoundTrip(t *testing.T) {
	repo := openTestRepo(t)
	ctx := context.Background()
	saveAccount(t, repo, "a@example.com", Account{Quota: 5})
	encoded := `[{"feature_name":"reason","remaining":12,"reset_after":"2026-12-04T00:00:00Z"}]`
	if _, err := repo.UpdateAccount(ctx, "a@example.com", map[string]any{"limits_progress": encoded}); err != nil {
		t.Fatal(err)
	}
	item, err := repo.AccountByEmail(ctx, "a@example.com")
	if err != nil {
		t.Fatalf("account unreadable after limits update: %v", err)
	}
	if len(item.LimitsProgress) != 1 || item.LimitsProgress[0]["feature_name"] != "reason" {
		t.Fatalf("limits_progress = %#v", item.LimitsProgress)
	}
	items, err := repo.Accounts(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("list after limits update: %v", err)
	}
}
