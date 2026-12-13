package repository

import (
	"context"
	"errors"

	"gorm.io/gorm"
)

// ImageAPITask 是 /api/image-tasks 异步任务（按调用方 client_task_id 幂等）。
// 任务字段较多且随版本演进，整条记录以 JSON 保存，常用条件单独成列。
type ImageAPITask struct {
	Key       string         `gorm:"column:task_key;type:varchar(255);primaryKey"`
	OwnerID   string         `gorm:"size:255;not null;index"`
	Status    string         `gorm:"size:16;not null;index"`
	UpdatedAt string         `gorm:"size:64;not null"`
	Record    map[string]any `gorm:"type:text;not null;serializer:json"`
}

func (ImageAPITask) TableName() string { return "image_api_tasks" }

func (r *Repository) ImageAPITasks(ctx context.Context) ([]ImageAPITask, error) {
	var items []ImageAPITask
	err := r.db.WithContext(ctx).Find(&items).Error
	return items, err
}

func (r *Repository) SaveImageAPITask(ctx context.Context, item ImageAPITask) error {
	return r.db.WithContext(ctx).Save(&item).Error
}

func (r *Repository) DeleteImageAPITasks(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Where("task_key IN ?", keys).Delete(&ImageAPITask{}).Error
}

// RegistrationOrder 是向注册服务提交的一次托管注册。活跃请求在超时后也不会丢弃，
// 避免网络不确定时重复注册。
type RegistrationOrder struct {
	RequestID string  `gorm:"type:varchar(64);primaryKey" json:"request_id"`
	BaseURL   string  `gorm:"type:text;not null" json:"-"`
	Status    string  `gorm:"size:16;not null;index" json:"status"`
	RunID     string  `gorm:"size:255;not null;default:''" json:"run_id,omitempty"`
	Error     string  `gorm:"type:text;not null" json:"error,omitempty"`
	CreatedAt float64 `gorm:"not null" json:"created_at"`
	UpdatedAt float64 `gorm:"not null" json:"updated_at"`
	// 入池验证要求：生图额度、对话额度（对话补号产生的订单）；两者都为 false 的旧记录按需要生图额度处理
	RequireImage bool `gorm:"not null;default:false" json:"require_image"`
	RequireText  bool `gorm:"not null;default:false" json:"require_text"`
	// Trigger 记录这个订单来自哪类补号：demand=按需补号，patrol=巡检补号。
	// 邮箱类型见 MailboxType。
	Trigger string `gorm:"size:16;not null;default:''" json:"trigger,omitempty"`
	// MailboxType 是创建订单时定下的注册邮箱类型（icloud/outlook）；旧记录为空时按 Trigger 推断。
	MailboxType string `gorm:"size:16;not null;default:''" json:"mailbox_type,omitempty"`
}

func (RegistrationOrder) TableName() string { return "registration_orders" }

func (r *Repository) RegistrationOrders(ctx context.Context) ([]RegistrationOrder, error) {
	var items []RegistrationOrder
	err := r.db.WithContext(ctx).Order("created_at").Find(&items).Error
	return items, err
}

func (r *Repository) SaveRegistrationOrder(ctx context.Context, item RegistrationOrder) error {
	return r.db.WithContext(ctx).Save(&item).Error
}

func (r *Repository) DeleteRegistrationOrders(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Where("request_id IN ?", ids).Delete(&RegistrationOrder{}).Error
}

// AccountByRegistration 找到某次托管注册导入的账号（token 可能已轮换）。
func (r *Repository) AccountByRegistration(ctx context.Context, requestID string) (Account, error) {
	var item Account
	if err := r.db.WithContext(ctx).Where("registration_request_id = ?", requestID).First(&item).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return Account{}, ErrNotFound
		}
		return Account{}, err
	}
	return item, nil
}
