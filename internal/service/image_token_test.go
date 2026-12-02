package service

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
)

// 没有任何可用账号时应该立即返回额度错误，而不是每秒轮询直到客户端超时。
func TestImageTokenFailsFastWithoutAccounts(t *testing.T) {
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	accounts := NewAccountService(repo, NewProxyService(&config.Config{}))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	started := time.Now()
	_, err = accounts.ImageToken(ctx, ImageSelection{Routes: []string{"web"}})
	var selectionErr *AccountSelectionError
	if !errors.As(err, &selectionErr) || selectionErr.Code != "insufficient_quota" || selectionErr.Status != 429 {
		t.Fatalf("expected insufficient_quota selection error, got %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("ImageToken waited %s without accounts", elapsed)
	}
}
