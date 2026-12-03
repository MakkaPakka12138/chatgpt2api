package repository

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
)

type Log struct {
	ID         string         `gorm:"type:varchar(32);primaryKey"`
	Time       time.Time      `gorm:"not null;index:idx_logs_time_status,priority:1"`
	Status     string         `gorm:"size:16;not null;default:'';index:idx_logs_time_status,priority:2"`
	Model      string         `gorm:"size:255;not null;default:''"`
	KeyName    string         `gorm:"size:255;not null;default:''"`
	Account    string         `gorm:"size:255;not null;default:''"`
	DurationMS float64        `gorm:"not null;default:0"`
	Summary    string         `gorm:"type:text;not null"`
	Detail     map[string]any `gorm:"not null;serializer:json"`
}

func (Log) TableName() string { return "logs" }

// LogFilter 是日志列表的筛选条件；文本条件按包含匹配，忽略大小写。
type LogFilter struct {
	StartDate string
	EndDate   string
	StartAt   *time.Time
	EndBefore *time.Time
	Status    string
	Keyword   string
	Model     string
	KeyName   string
	Account   string
}

// Logs 按时间范围和筛选条件分页。startAt/endBefore 是浏览器按本地日期换算出的 UTC 时刻，
// 结束边界为排他边界；旧的 start_date/end_date 参数继续兼容。
func (r *Repository) Logs(ctx context.Context, filter LogFilter, page int, pageSize int) ([]Log, int64, error) {
	db := r.db.WithContext(ctx).Model(&Log{})
	if filter.StartAt != nil {
		db = db.Where("time >= ?", filter.StartAt.UTC())
	} else if filter.StartDate != "" {
		db = db.Where("time >= ?", filter.StartDate)
	}
	if filter.EndBefore != nil {
		db = db.Where("time < ?", filter.EndBefore.UTC())
	} else if filter.EndDate != "" {
		end, err := time.Parse("2006-01-02", filter.EndDate)
		if err != nil {
			return nil, 0, err
		}
		db = db.Where("time < ?", end.AddDate(0, 0, 1).Format("2006-01-02"))
	}
	if filter.Status != "" {
		db = db.Where("status = ?", filter.Status)
	}
	contains := func(column string, value string) {
		if value != "" {
			db = db.Where("LOWER("+column+") LIKE ?", "%"+strings.ToLower(value)+"%")
		}
	}
	contains("model", filter.Model)
	contains("key_name", filter.KeyName)
	contains("account", filter.Account)
	if filter.Keyword != "" {
		detail := "detail"
		if r.db.Dialector.Name() == "postgres" {
			detail = "CAST(detail AS TEXT)"
		}
		pattern := "%" + strings.ToLower(filter.Keyword) + "%"
		db = db.Where("(LOWER(summary) LIKE ? OR LOWER("+detail+") LIKE ? OR id = ?)", pattern, pattern, filter.Keyword)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var items []Log
	if err := db.Order("time DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&items).Error; err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

func (r *Repository) LogByID(ctx context.Context, id string) (Log, error) {
	var item Log
	if err := r.db.WithContext(ctx).Where("id = ?", id).First(&item).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return Log{}, ErrNotFound
		}
		return Log{}, err
	}
	return item, nil
}

func (r *Repository) SaveLog(ctx context.Context, item Log) error {
	item.Status, item.Model, item.DurationMS, item.KeyName, item.Account = logColumns(item.Detail)
	return r.db.WithContext(ctx).Save(&item).Error
}

func (r *Repository) UpdateLog(ctx context.Context, id string, summary string, detail map[string]any) error {
	status, model, duration, keyName, account := logColumns(detail)
	// Update through the model so Gorm applies Detail's JSON serializer.
	result := r.db.WithContext(ctx).Model(&Log{}).Where("id = ?", id).Updates(Log{Summary: summary, Detail: detail, Status: status, Model: model, DurationMS: duration, KeyName: keyName, Account: account})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// logColumns 把概览统计和筛选用的状态、模型、耗时、令牌名称、账号从详情里取出来单独存列
func logColumns(detail map[string]any) (string, string, float64, string, string) {
	status, _ := detail["status"].(string)
	model, _ := detail["model"].(string)
	keyName, _ := detail["key_name"].(string)
	account, _ := detail["account_email"].(string)
	duration := 0.0
	switch value := detail["duration_ms"].(type) {
	case int64:
		duration = float64(value)
	case float64:
		duration = value
	}
	return status, model, duration, keyName, account
}

func (r *Repository) DeleteLogsBefore(ctx context.Context, cutoff time.Time) error {
	return r.db.WithContext(ctx).Where("time < ?", cutoff).Delete(&Log{}).Error
}

func (r *Repository) DeleteLogs(ctx context.Context, ids []string) (int64, error) {
	result := r.db.WithContext(ctx).Where("id IN ?", ids).Delete(&Log{})
	return result.RowsAffected, result.Error
}
