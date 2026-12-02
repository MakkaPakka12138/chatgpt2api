package repository

import (
	"context"
	"errors"

	"gorm.io/gorm"
)

// ProxyNode 是代理池里的一个出口；URL 含凭据，只在服务端使用。
type ProxyNode struct {
	ID             string  `gorm:"type:varchar(32);primaryKey" json:"id"`
	Name           string  `gorm:"size:80;not null" json:"name"`
	URL            string  `gorm:"type:text;not null" json:"-"`
	Enabled        bool    `gorm:"not null;default:true" json:"enabled"`
	MaxConcurrency int     `gorm:"not null;default:2" json:"max_concurrency"`
	Status         string  `gorm:"size:16;not null;default:unknown" json:"status"`
	Failures       int     `gorm:"not null;default:0" json:"failures"`
	Recoveries     int     `gorm:"not null;default:0" json:"recoveries"`
	CheckedAt      float64 `gorm:"not null;default:0" json:"checked_at"`
	NextCheckAt    float64 `gorm:"not null;default:0" json:"next_check_at"`
	ExitIP         string  `gorm:"size:64;not null;default:''" json:"exit_ip"`
	LatencyMS      int64   `gorm:"not null;default:0" json:"latency_ms"`
	Category       string  `gorm:"size:32;not null;default:''" json:"category"`
	HTTPStatus     int     `gorm:"not null;default:0" json:"http_status"`
	Revision       int     `gorm:"not null;default:0" json:"revision"`
	CreatedAt      string  `gorm:"size:64;not null" json:"created_at"`
}

func (ProxyNode) TableName() string { return "proxy_pool_nodes" }

// ProxyBinding 记录账号（按邮箱）的代理池选择；邮箱在 token 刷新后保持不变。
type ProxyBinding struct {
	Email  string `gorm:"size:255;primaryKey"`
	Mode   string `gorm:"size:16;not null"`
	NodeID string `gorm:"size:32;not null;default:''"`
}

func (ProxyBinding) TableName() string { return "proxy_pool_bindings" }

func (r *Repository) ProxyNodes(ctx context.Context) ([]ProxyNode, error) {
	var items []ProxyNode
	err := r.db.WithContext(ctx).Order("created_at, id").Find(&items).Error
	return items, err
}

func (r *Repository) SaveProxyNode(ctx context.Context, item ProxyNode) error {
	return r.db.WithContext(ctx).Save(&item).Error
}

func (r *Repository) DeleteProxyNode(ctx context.Context, id string) error {
	return r.db.WithContext(ctx).Delete(&ProxyNode{}, "id = ?", id).Error
}

func (r *Repository) ProxyBindings(ctx context.Context) ([]ProxyBinding, error) {
	var items []ProxyBinding
	err := r.db.WithContext(ctx).Find(&items).Error
	return items, err
}

func (r *Repository) SaveProxyBinding(ctx context.Context, item ProxyBinding) error {
	return r.db.WithContext(ctx).Save(&item).Error
}

func (r *Repository) DeleteProxyBindings(ctx context.Context, emails []string) error {
	if len(emails) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Where("email IN ?", emails).Delete(&ProxyBinding{}).Error
}

// MoveProxyBindings 把绑定在 from 节点上的账号整体迁到 to（空表示回退统一代理）。
func (r *Repository) MoveProxyBindings(ctx context.Context, from []string, to string) (int64, error) {
	if len(from) == 0 {
		return 0, nil
	}
	result := r.db.WithContext(ctx).Model(&ProxyBinding{}).Where("node_id IN ?", from).Update("node_id", to)
	return result.RowsAffected, result.Error
}

// ReferenceCleanupJob 是等待参考图缓存释放后再删除的上游会话。
type ReferenceCleanupJob struct {
	ID             int64    `gorm:"primaryKey"`
	Email          string   `gorm:"size:255;not null;uniqueIndex:idx_reference_cleanup,priority:1"`
	ConversationID string   `gorm:"size:255;not null;uniqueIndex:idx_reference_cleanup,priority:2"`
	FileIDs        []string `gorm:"type:text;not null;serializer:json"`
	Attempts       int      `gorm:"not null;default:0"`
	NextAttempt    float64  `gorm:"not null;default:0"`
}

func (ReferenceCleanupJob) TableName() string { return "reference_cleanup_jobs" }

func (r *Repository) SaveReferenceCleanupJob(ctx context.Context, item ReferenceCleanupJob) error {
	var current ReferenceCleanupJob
	err := r.db.WithContext(ctx).Where("email = ? AND conversation_id = ?", item.Email, item.ConversationID).First(&current).Error
	if err == nil {
		item.ID = current.ID
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	return r.db.WithContext(ctx).Save(&item).Error
}

func (r *Repository) ReferenceCleanupJobs(ctx context.Context) ([]ReferenceCleanupJob, error) {
	var items []ReferenceCleanupJob
	err := r.db.WithContext(ctx).Order("id").Find(&items).Error
	return items, err
}

func (r *Repository) DeleteReferenceCleanupJob(ctx context.Context, id int64) error {
	return r.db.WithContext(ctx).Delete(&ReferenceCleanupJob{}, id).Error
}

// ResetReferenceCleanupJobs 重启后上传缓存已清空，未完成的清理重新开始计数。
func (r *Repository) ResetReferenceCleanupJobs(ctx context.Context) error {
	return r.db.WithContext(ctx).Model(&ReferenceCleanupJob{}).Where("1 = 1").Updates(map[string]any{"attempts": 0, "next_attempt": 0}).Error
}
