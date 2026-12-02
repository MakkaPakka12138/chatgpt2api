package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/basketikun/chatgpt2api/internal/repository"
)

// 新参考图优先使用上传余量至少为该值的账号；低于该值的账号作为备用。
const uploadSwitchThreshold = 20

// 最后兜底至少要能上传 3 张，少于 3 张不做参考图裁剪。
const lastResortMinUploads = 3

type referenceKey struct{ email, digest string }
type referenceFileKey struct{ email, fileID string }

type referenceEntry struct {
	expires time.Time
	value   map[string]any
}

// ReferenceCache 让同一账号、相同图片内容只上传一次：并发提交的相同参考图只执行一次
// 上传，其余等待；失败的上传不缓存。文件 ID 属于上游账号，不跨账号共享。
// 仅保存在当前进程内，最多 512 条、有效期 1 小时。
type ReferenceCache struct {
	mu       sync.Mutex
	ttl      time.Duration
	capacity int
	now      func() time.Time
	entries  map[referenceKey]referenceEntry
	pending  map[referenceKey]chan struct{}
	active   map[referenceFileKey]int
}

func NewReferenceCache() *ReferenceCache {
	return &ReferenceCache{ttl: time.Hour, capacity: 512, now: time.Now, entries: map[referenceKey]referenceEntry{}, pending: map[referenceKey]chan struct{}{}, active: map[referenceFileKey]int{}}
}

func ReferenceDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (c *ReferenceCache) prune() {
	now := c.now()
	for key, entry := range c.entries {
		if !entry.expires.After(now) {
			delete(c.entries, key)
		}
	}
}

// Missing 返回该账号还需要新上传的去重图片数（已缓存或正在上传的不计）。
func (c *ReferenceCache) Missing(email string, digests []string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prune()
	missing := 0
	seen := map[string]bool{}
	for _, digest := range digests {
		if seen[digest] {
			continue
		}
		seen[digest] = true
		key := referenceKey{email, digest}
		if _, ok := c.entries[key]; !ok && c.pending[key] == nil {
			missing++
		}
	}
	return missing
}

// Covered 返回不需要新上传的图片摘要：已缓存或正在上传。
func (c *ReferenceCache) Covered(email string, digests []string) map[string]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prune()
	result := map[string]bool{}
	for _, digest := range digests {
		key := referenceKey{email, digest}
		if _, ok := c.entries[key]; ok || c.pending[key] != nil {
			result[digest] = true
		}
	}
	return result
}

// Invalidate 清除账号的缓存；fileIDs 为空时清除该账号全部缓存。
func (c *ReferenceCache) Invalidate(email string, fileIDs []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	wanted := map[string]bool{}
	for _, id := range fileIDs {
		wanted[id] = true
	}
	for key, entry := range c.entries {
		if key.email == email && (len(fileIDs) == 0 || wanted[fmt.Sprint(entry.value["file_id"])]) {
			delete(c.entries, key)
		}
	}
}

// Protected 判断会话涉及的文件是否仍被缓存或有生成请求持有；为真时不能删除会话。
func (c *ReferenceCache) Protected(email string, fileIDs []string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prune()
	wanted := map[string]bool{}
	for _, id := range fileIDs {
		wanted[id] = true
		if c.active[referenceFileKey{email, id}] > 0 {
			return true
		}
	}
	for key, entry := range c.entries {
		if key.email == email && wanted[fmt.Sprint(entry.value["file_id"])] {
			return true
		}
	}
	return false
}

// Release 结束生成请求对文件的持有。
func (c *ReferenceCache) Release(email string, fileIDs []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range fileIDs {
		key := referenceFileKey{email, id}
		if c.active[key] <= 1 {
			delete(c.active, key)
		} else {
			c.active[key]--
		}
	}
}

func (c *ReferenceCache) retain(email string, value map[string]any) {
	if id, _ := value["file_id"].(string); id != "" {
		c.active[referenceFileKey{email, id}]++
	}
}

// GetOrUpload 命中缓存时直接复用（reused=true），否则执行 upload 并缓存结果。
// 读取缓存与持有计数在同一把锁内完成，避免清理与并发复用之间的竞态。
func (c *ReferenceCache) GetOrUpload(ctx context.Context, email string, data []byte, upload func() (map[string]any, error)) (map[string]any, bool, error) {
	key := referenceKey{email, ReferenceDigest(data)}
	for {
		c.mu.Lock()
		c.prune()
		if entry, ok := c.entries[key]; ok {
			c.retain(email, entry.value)
			c.mu.Unlock()
			return maps.Clone(entry.value), true, nil
		}
		wait := c.pending[key]
		if wait == nil {
			done := make(chan struct{})
			c.pending[key] = done
			c.mu.Unlock()
			result, err := upload()
			c.mu.Lock()
			delete(c.pending, key)
			close(done)
			if err == nil {
				if len(c.entries) >= c.capacity {
					var oldest referenceKey
					first := true
					for current, entry := range c.entries {
						if first || entry.expires.Before(c.entries[oldest].expires) {
							oldest, first = current, false
						}
					}
					delete(c.entries, oldest)
				}
				c.entries[key] = referenceEntry{expires: c.now().Add(c.ttl), value: maps.Clone(result)}
				c.retain(email, result)
			}
			c.mu.Unlock()
			return result, false, err
		}
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-wait:
		}
	}
}

func parseAccountTime(value *string) (time.Time, bool) {
	if value == nil || *value == "" {
		return time.Time{}, false
	}
	parsed, err := accountTime(*value)
	return parsed, err == nil
}

// uploadRemaining 返回已知上传余量；恢复时间已过时旧余量失效，返回 nil（未知／待验证）。
func uploadRemaining(account repository.Account, now time.Time) *int {
	if reset, ok := parseAccountTime(account.UploadResetAt); ok && !reset.After(now) {
		return nil
	}
	if account.UploadRemaining == nil {
		return nil
	}
	value := max(0, *account.UploadRemaining)
	return &value
}

func uploadBlocked(account repository.Account, now time.Time) (time.Time, bool) {
	until, ok := parseAccountTime(account.UploadBlockedUntil)
	return until, ok && until.After(now)
}
