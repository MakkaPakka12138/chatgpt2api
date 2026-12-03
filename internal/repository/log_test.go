package repository

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestLogFilters(t *testing.T) {
	repo, err := Open("sqlite:///" + filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	entries := []Log{
		{ID: "a", Time: now, Summary: "图生图调用完成", Detail: map[string]any{"status": "success", "model": "gpt-image-2.5-sunburst", "key_name": "管理员", "account_email": "One@Example.com", "request_text": "a red cat"}},
		{ID: "b", Time: now.Add(-time.Minute), Summary: "对话调用失败", Detail: map[string]any{"status": "failed", "model": "gpt-6", "key_name": "control", "account_email": "two@example.com"}},
		{ID: "c", Time: now.Add(-2 * time.Minute), Summary: "刷新账号", Detail: map[string]any{"status": "running"}},
	}
	for _, item := range entries {
		if err := repo.SaveLog(ctx, item); err != nil {
			t.Fatal(err)
		}
	}
	// 状态更新后筛选列随之更新
	if err := repo.UpdateLog(ctx, "c", "刷新账号完成", map[string]any{"status": "success", "account_email": "three@example.com"}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		filter LogFilter
		want   []string
	}{
		{LogFilter{}, []string{"a", "b", "c"}},
		{LogFilter{Status: "success"}, []string{"a", "c"}},
		{LogFilter{Model: "2.5"}, []string{"a"}},
		{LogFilter{KeyName: "CONTROL"}, []string{"b"}},
		{LogFilter{Account: "one@"}, []string{"a"}},
		{LogFilter{Keyword: "red cat"}, []string{"a"}},
		{LogFilter{Keyword: "对话"}, []string{"b"}},
		{LogFilter{Keyword: "THREE@"}, []string{"c"}},
		{LogFilter{Status: "success", Account: "three"}, []string{"c"}},
	}
	for _, item := range cases {
		logs, total, err := repo.Logs(ctx, item.filter, 1, 10)
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, log := range logs {
			ids = append(ids, log.ID)
		}
		if int(total) != len(item.want) || len(ids) != len(item.want) {
			t.Fatalf("filter %+v = %v, want %v", item.filter, ids, item.want)
		}
		for index := range ids {
			if ids[index] != item.want[index] {
				t.Fatalf("filter %+v = %v, want %v", item.filter, ids, item.want)
			}
		}
	}
	if item, err := repo.LogByID(ctx, "b"); err != nil || item.Detail["model"] != "gpt-6" {
		t.Fatalf("log = %+v, %v", item, err)
	}
	if _, err := repo.LogByID(ctx, "missing"); err != ErrNotFound {
		t.Fatalf("missing log err = %v", err)
	}
}
