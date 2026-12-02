package service

import (
	"context"
	"encoding/json"
	"log"
	"sync"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
)

const poolStatusInterval = 5 * time.Minute

// PoolStatusService 每 5 分钟从本地账号状态生成号池汇总快照；查询只读缓存，
// 不访问 ChatGPT，不返回账号 token、密码、邮箱或代理凭据。
type PoolStatusService struct {
	repo    *repository.Repository
	config  *config.Config
	mu      sync.Mutex
	cache   map[string]any
	updated time.Time
	now     func() time.Time
}

func NewPoolStatusService(repo *repository.Repository, cfg *config.Config) *PoolStatusService {
	return &PoolStatusService{repo: repo, config: cfg, now: time.Now}
}

func (s *PoolStatusService) Refresh(ctx context.Context) error {
	items, err := s.repo.Accounts(ctx)
	if err != nil {
		return err
	}
	quarantined, err := s.repo.QuarantinedCount(ctx)
	if err != nil {
		return err
	}
	now := s.now()
	statuses, byType, bySource := map[string]int{}, map[string]int{}, map[string]int{}
	images := map[string]any{"remaining_total": 0, "eligible_accounts": 0, "inflight": 0, "success_total": 0, "fail_total": 0, "next_reset_at": nil}
	uploads := map[string]any{"known_remaining_total": 0, "available_known_remaining": 0, "unknown_accounts": 0, "low_accounts": 0, "blocked_accounts": 0, "eligible_accounts": 0, "not_applicable_accounts": 0, "switch_threshold": uploadSwitchThreshold, "next_reset_at": nil}
	add := func(target map[string]any, key string, value int) { target[key] = target[key].(int) + value }
	var imageReset, uploadReset time.Time
	earliest := func(current *time.Time, value time.Time) {
		if value.After(now) && (current.IsZero() || value.Before(*current)) {
			*current = value
		}
	}
	for _, item := range items {
		statuses[item.Status]++
		accountType := item.Type
		if accountType == "" {
			accountType = "unknown"
		}
		byType[accountType]++
		source := "web"
		if item.IsCodex {
			source = "codex"
		}
		bySource[source]++
		add(images, "inflight", item.ImageInflight)
		add(images, "success_total", item.Success)
		add(images, "fail_total", item.Fail)
		imageEligible := item.Status == repository.StatusNormal && item.Quota > 0
		if imageEligible {
			add(images, "remaining_total", item.Quota)
			add(images, "eligible_accounts", 1)
		}
		if reset, ok := parseAccountTime(item.ResetAfter); ok {
			earliest(&imageReset, reset)
		}
		if item.IsCodex {
			add(uploads, "not_applicable_accounts", 1)
			continue
		}
		remaining := uploadRemaining(item, now)
		blockedUntil, blocked := uploadBlocked(item, now)
		if blocked {
			earliest(&uploadReset, blockedUntil)
			add(uploads, "blocked_accounts", 1)
		} else if reset, ok := parseAccountTime(item.UploadResetAt); ok {
			earliest(&uploadReset, reset)
		}
		if remaining == nil {
			add(uploads, "unknown_accounts", 1)
		} else {
			add(uploads, "known_remaining_total", *remaining)
			if *remaining < uploadSwitchThreshold {
				add(uploads, "low_accounts", 1)
			}
		}
		if imageEligible && !blocked && (remaining == nil || *remaining >= uploadSwitchThreshold) {
			add(uploads, "eligible_accounts", 1)
			if remaining != nil {
				add(uploads, "available_known_remaining", *remaining)
			}
		}
	}
	if !imageReset.IsZero() {
		images["next_reset_at"] = imageReset.UTC().Format(time.RFC3339)
	}
	if !uploadReset.IsZero() {
		uploads["next_reset_at"] = uploadReset.UTC().Format(time.RFC3339)
	}
	status := "degraded"
	if images["eligible_accounts"].(int) > 0 {
		status = "ok"
	}
	result := map[string]any{
		"status":          status,
		"version":         s.config.Version,
		"scheduling_mode": s.config.Account.Scheduling(),
		"accounts": map[string]any{
			"total": len(items) + int(quarantined), "in_pool": len(items), "quarantined": quarantined,
			"normal": statuses[repository.StatusNormal], "limited": statuses[repository.StatusLimited], "abnormal": statuses[repository.StatusAbnormal], "disabled": statuses[repository.StatusDisabled],
			"by_type": byType, "by_source": bySource,
		},
		"images":                            images,
		"uploads":                           uploads,
		"cache":                             map[string]any{"updated_at": now.UTC().Format(time.RFC3339), "refresh_interval_seconds": int(poolStatusInterval.Seconds())},
		"upstream_refresh_interval_minutes": s.config.Account.RefreshIntervalMinute,
	}
	s.mu.Lock()
	s.cache, s.updated = result, now
	s.mu.Unlock()
	return nil
}

// Get 返回缓存快照的副本；超过两个刷新周期未更新时 stale 为 true，保留上一次成功快照。
func (s *PoolStatusService) Get(ctx context.Context) (map[string]any, error) {
	s.mu.Lock()
	initialized := s.cache != nil
	s.mu.Unlock()
	if !initialized {
		if err := s.Refresh(ctx); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	data, _ := json.Marshal(s.cache)
	age := s.now().Sub(s.updated).Seconds()
	s.mu.Unlock()
	result := map[string]any{}
	json.Unmarshal(data, &result)
	cache := result["cache"].(map[string]any)
	cache["age_seconds"] = float64(int(max(0, age)*100)) / 100
	cache["stale"] = age > 2*poolStatusInterval.Seconds()
	return result, nil
}

func (s *PoolStatusService) Run(ctx context.Context) {
	ticker := time.NewTicker(poolStatusInterval)
	defer ticker.Stop()
	for {
		if err := s.Refresh(ctx); err != nil && ctx.Err() == nil {
			log.Printf(`{"event":"pool_status_cache_refresh_failed"}`)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
