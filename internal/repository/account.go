package repository

import (
	"context"
	"errors"
	"slices"
	"time"

	"gorm.io/gorm"
)

type Account struct {
	ID            int64   `gorm:"primaryKey"`
	AccessToken   string  `gorm:"type:text;not null"`
	RefreshToken  string  `gorm:"type:text;not null"`
	IDToken       string  `gorm:"type:text;not null"`
	Email         *string `gorm:"size:255;uniqueIndex"`
	UserID        *string `gorm:"size:255"`
	AccountID     string  `gorm:"size:255;not null"`
	Type          string  `gorm:"size:32;not null;default:free"`
	IsCodex       bool    `gorm:"not null;default:false"`
	Status        string  `gorm:"size:32;not null;default:正常"`
	Quota         int     `gorm:"not null;default:0"`
	Proxy         string  `gorm:"type:text;not null"`
	Remaining     int     `gorm:"not null;default:0"`
	ResetAfter    *string `gorm:"size:64"`
	Success       int     `gorm:"not null;default:0"`
	Fail          int     `gorm:"not null;default:0"`
	LastUsedAt    *string `gorm:"size:32"`
	LastRefreshAt *string `gorm:"size:32"`
	LastError     *string `gorm:"type:text"`
	CreatedAt     string  `gorm:"size:32;not null"`
	ImageInflight int     `gorm:"not null;default:0"`
	// 网页端文件上传额度与生图额度分开记录；nil 表示上游未返回，未知
	UploadRemaining    *int    `gorm:"column:upload_remaining"`
	UploadResetAt      *string `gorm:"size:64"`
	UploadBlockedUntil *string `gorm:"size:64"`
	UploadLastError    *string `gorm:"type:text"`
	// 自动隔离：移出调度池但保留全部凭据，等待在异常账号页验证恢复或手动删除
	QuarantinedAt    *string `gorm:"size:64;index"`
	QuarantineEvent  *string `gorm:"size:64"`
	QuarantineReason *string `gorm:"type:text"`
	// LimitsProgress 保存 conversation/init 返回的全部额度项，供号池展示对话次数
	LimitsProgress []map[string]any `gorm:"type:text;serializer:json"`
	// RegistrationRequestID 是注册服务（C）托管注册的请求号，用于入池后对账
	RegistrationRequestID *string `gorm:"size:64;index"`
	// 对话额度：刷新时记下当时的累计对话次数，剩余额度 = 上游剩余 - 刷新后本地已用次数
	TextUsageTotal     int     `gorm:"not null;default:0"`
	TextUsageAtRefresh int     `gorm:"not null;default:0"`
	TextBlockedUntil   *string `gorm:"size:64"`
	TextLastError      *string `gorm:"type:text"`
	// 生图对话被上游限流（/f/conversation 返回 429，如每小时消息上限）时暂停该账号的生图调度
	ImageBlockedUntil *string `gorm:"size:64"`
	ImageLastError    *string `gorm:"type:text"`
}

func (Account) TableName() string { return "accounts" }

const (
	StatusNormal   = "正常"
	StatusLimited  = "限流"
	StatusAbnormal = "异常"
	StatusDisabled = "禁用"
)

// notQuarantined 限定在调度池内的账号。
func notQuarantined(db *gorm.DB) *gorm.DB { return db.Where("quarantined_at IS NULL") }

func (r *Repository) AccountPage(ctx context.Context, page int, pageSize int, query string, accountType string, status string) ([]Account, int64, []string, error) {
	db := notQuarantined(r.db.WithContext(ctx).Model(&Account{}))
	if query != "" {
		operator := "LIKE"
		if r.db.Dialector.Name() == "postgres" {
			operator = "ILIKE"
		}
		db = db.Where("email "+operator+" ?", "%"+query+"%")
	}
	if accountType != "" {
		db = db.Where("type = ?", accountType)
	}
	if status != "" {
		db = db.Where("status = ?", status)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, nil, err
	}
	var items []Account
	if err := db.Order("id").Offset((page - 1) * pageSize).Limit(pageSize).Find(&items).Error; err != nil {
		return nil, 0, nil, err
	}
	var types []string
	if err := notQuarantined(r.db.WithContext(ctx).Model(&Account{})).Distinct().Order("type").Pluck("type", &types).Error; err != nil {
		return nil, 0, nil, err
	}
	return items, total, types, nil
}

// Accounts 返回调度池内（未隔离）的全部账号。
func (r *Repository) Accounts(ctx context.Context) ([]Account, error) {
	var items []Account
	err := notQuarantined(r.db.WithContext(ctx)).Order("id").Find(&items).Error
	return items, err
}

// QuarantinedCount 返回被自动隔离、保留在异常列表中的账号数。
func (r *Repository) QuarantinedCount(ctx context.Context) (int64, error) {
	var count int64
	err := r.db.WithContext(ctx).Model(&Account{}).Where("quarantined_at IS NOT NULL").Count(&count).Error
	return count, err
}

// AbnormalAccounts 返回已隔离以及仍在号池中但被标为异常的账号。
func (r *Repository) AbnormalAccounts(ctx context.Context) ([]Account, error) {
	var items []Account
	err := r.db.WithContext(ctx).Where("quarantined_at IS NOT NULL OR status = ?", StatusAbnormal).Order("id").Find(&items).Error
	return items, err
}

// QuarantineAccount 把账号移出调度池，保留凭据与原有资料。只有本次真正移入隔离才返回 true；
// 已在隔离中的账号保留首次隔离的时间、来源与原因，避免重复验证把首次异常时间覆盖掉。
func (r *Repository) QuarantineAccount(ctx context.Context, email string, event string, reason string, now string) (bool, error) {
	result := r.db.WithContext(ctx).Model(&Account{}).Where("email = ? AND quarantined_at IS NULL", email).Updates(map[string]any{
		"status": StatusAbnormal, "quota": 0, "image_inflight": 0,
		"quarantined_at": now, "quarantine_event": event, "quarantine_reason": reason,
	})
	if result.Error != nil || result.RowsAffected > 0 {
		return result.RowsAffected > 0, result.Error
	}
	return false, r.db.WithContext(ctx).Model(&Account{}).Where("email = ?", email).Updates(map[string]any{
		"status": StatusAbnormal, "quota": 0, "image_inflight": 0,
	}).Error
}

// ClearQuarantine 把隔离账号放回号池；调用方负责状态，验证通过前保持异常。
func (r *Repository) ClearQuarantine(ctx context.Context, email string, values map[string]any) error {
	if values == nil {
		values = map[string]any{}
	}
	values["quarantined_at"], values["quarantine_event"], values["quarantine_reason"] = nil, nil, nil
	return r.db.WithContext(ctx).Model(&Account{}).Where("email = ?", email).Updates(values).Error
}

// DeleteAbnormalAccounts 只删除仍处于隔离或异常状态的记录，保护已恢复的正常账号。
func (r *Repository) DeleteAbnormalAccounts(ctx context.Context, emails []string) (int64, error) {
	result := r.db.WithContext(ctx).Where("email IN ? AND (quarantined_at IS NOT NULL OR status = ?)", emails, StatusAbnormal).Delete(&Account{})
	return result.RowsAffected, result.Error
}

// ReserveUpload 原子地预占一次已知上传额度；额度未知时不预占。
func (r *Repository) ReserveUpload(ctx context.Context, email string) (bool, error) {
	result := r.db.WithContext(ctx).Model(&Account{}).Where("email = ? AND upload_remaining IS NOT NULL AND upload_remaining > 0", email).Update("upload_remaining", gorm.Expr("upload_remaining - 1"))
	return result.RowsAffected > 0, result.Error
}

// RestoreUpload 归还一次未实际创建文件的预占额度。
func (r *Repository) RestoreUpload(ctx context.Context, email string) error {
	return r.db.WithContext(ctx).Model(&Account{}).Where("email = ? AND upload_remaining IS NOT NULL", email).Update("upload_remaining", gorm.Expr("upload_remaining + 1")).Error
}

func (r *Repository) AccountTypeCounts(ctx context.Context) (map[string]int64, error) {
	var rows []struct {
		Type  string
		Count int64
	}
	if err := notQuarantined(r.db.WithContext(ctx).Model(&Account{})).Select("type, count(*) AS count").Where("status NOT IN ?", []string{"禁用", "异常"}).Group("type").Scan(&rows).Error; err != nil {
		return nil, err
	}
	result := make(map[string]int64, len(rows))
	for _, row := range rows {
		result[row.Type] = row.Count
	}
	return result, nil
}

func (r *Repository) ActiveAccounts(ctx context.Context) ([]Account, error) {
	var items []Account
	err := notQuarantined(r.db.WithContext(ctx)).Where("status NOT IN ?", []string{"禁用", "异常"}).Order("id").Find(&items).Error
	return items, err
}

// NextTextAccount 轮询模式取最久未使用的可用账号，顺序模式取存储顺序最前的可用账号；
// types 为 nil 表示不限套餐
func (r *Repository) NextTextAccount(ctx context.Context, types []string, excludedEmails []string, sequential bool) (Account, error) {
	db := notQuarantined(r.db.WithContext(ctx)).Where("access_token <> '' AND status NOT IN ?", []string{"禁用", "异常"})
	if types != nil {
		db = db.Where("type IN ?", types)
	}
	if len(excludedEmails) > 0 {
		db = db.Where("email NOT IN ?", excludedEmails)
	}
	order := "COALESCE(last_used_at, '') ASC, id ASC"
	if sequential {
		order = "id ASC"
	}
	var item Account
	if err := db.Order(order).First(&item).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return Account{}, ErrNotFound
		}
		return Account{}, err
	}
	return item, nil
}

// TextCandidates 返回可用于对话的全部候选账号，排序规则与 NextTextAccount 相同，
// 由调用方再按对话额度状态挑选。
func (r *Repository) TextCandidates(ctx context.Context, types []string, excludedEmails []string, sequential bool) ([]Account, error) {
	db := notQuarantined(r.db.WithContext(ctx)).Where("access_token <> '' AND status NOT IN ?", []string{"禁用", "异常"})
	if types != nil {
		db = db.Where("type IN ?", types)
	}
	if len(excludedEmails) > 0 {
		db = db.Where("email NOT IN ?", excludedEmails)
	}
	order := "COALESCE(last_used_at, '') ASC, id ASC"
	if sequential {
		order = "id ASC"
	}
	var items []Account
	err := db.Order(order).Find(&items).Error
	return items, err
}

// MarkTextUsed 记录一次成功的对话：更新最近使用时间并累加对话次数。
func (r *Repository) MarkTextUsed(ctx context.Context, email string, now string) error {
	result := r.db.WithContext(ctx).Model(&Account{}).Where("email = ?", email).Updates(map[string]any{"last_used_at": now, "text_usage_total": gorm.Expr("text_usage_total + 1")})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *Repository) AccountByEmail(ctx context.Context, email string) (Account, error) {
	var item Account
	if err := r.db.WithContext(ctx).Where("email = ?", email).First(&item).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return Account{}, ErrNotFound
		}
		return Account{}, err
	}
	return item, nil
}

func (r *Repository) AccountByID(ctx context.Context, id int64) (Account, error) {
	var item Account
	if err := r.db.WithContext(ctx).First(&item, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return Account{}, ErrNotFound
		}
		return Account{}, err
	}
	return item, nil
}

func (r *Repository) SaveAccounts(ctx context.Context, items []Account) (int, int, error) {
	added, updated := 0, 0
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, item := range items {
			var current Account
			err := tx.Where("email = ?", item.Email).First(&current).Error
			if err == nil {
				item.ID = current.ID
				updated++
			} else if errors.Is(err, gorm.ErrRecordNotFound) {
				added++
			} else {
				return err
			}
			if err := tx.Save(&item).Error; err != nil {
				return err
			}
		}
		return nil
	})
	return added, updated, err
}

func (r *Repository) DeleteAccounts(ctx context.Context, emails []string) (int64, error) {
	result := r.db.WithContext(ctx).Where("email IN ?", emails).Delete(&Account{})
	return result.RowsAffected, result.Error
}

func (r *Repository) UpdateAccount(ctx context.Context, email string, values map[string]any) (Account, error) {
	result := r.db.WithContext(ctx).Model(&Account{}).Where("email = ?", email).Updates(values)
	if result.Error != nil {
		return Account{}, result.Error
	}
	if result.RowsAffected == 0 {
		return Account{}, ErrNotFound
	}
	return r.AccountByEmail(ctx, email)
}

func (r *Repository) ReplaceAccountToken(ctx context.Context, email string, item Account) (Account, error) {
	values := map[string]any{
		"access_token":    item.AccessToken,
		"refresh_token":   item.RefreshToken,
		"id_token":        item.IDToken,
		"email":           item.Email,
		"user_id":         item.UserID,
		"account_id":      item.AccountID,
		"type":            item.Type,
		"is_codex":        item.IsCodex,
		"proxy":           item.Proxy,
		"last_refresh_at": item.LastRefreshAt,
		"last_error":      item.LastError,
	}
	result := r.db.WithContext(ctx).Model(&Account{}).Where("email = ?", email).Updates(values)
	if result.Error != nil {
		return Account{}, result.Error
	}
	if result.RowsAffected == 0 {
		return Account{}, ErrNotFound
	}
	return r.AccountByEmail(ctx, email)
}

func (r *Repository) TouchAccount(ctx context.Context, email string, now string) error {
	result := r.db.WithContext(ctx).Model(&Account{}).Where("email = ?", email).Update("last_used_at", now)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func imageAccountScope(db *gorm.DB, routes []string, plans []string) *gorm.DB {
	db = notQuarantined(db).Where("status = ? AND quota > 0", StatusNormal)
	if !slices.Contains(routes, "web") {
		db = db.Where("is_codex = ?", true)
	}
	if len(plans) > 0 {
		db = db.Where("type IN ?", plans)
	}
	return db
}

// ImageCandidates 返回有生图额度、未尝试过的账号，包括并发已满的账号。
// 顺序模式按存储顺序，轮询模式按最久未使用排序；上传额度分层由调用方处理。
func (r *Repository) ImageCandidates(ctx context.Context, routes []string, plans []string, excludedEmails []string, sequential bool) ([]Account, error) {
	db := imageAccountScope(r.db.WithContext(ctx), routes, plans)
	if len(excludedEmails) > 0 {
		db = db.Where("email NOT IN ?", excludedEmails)
	}
	order := "COALESCE(last_used_at, '') ASC, id ASC"
	if sequential {
		order = "id ASC"
	}
	var items []Account
	err := db.Order(order).Limit(500).Find(&items).Error
	return items, err
}

// ClaimImageAccount 在并发槽位未满时原子地占用一个槽位。
func (r *Repository) ClaimImageAccount(ctx context.Context, id int64, routes []string, plans []string, concurrency int) (Account, bool, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	claim := imageAccountScope(r.db.WithContext(ctx).Model(&Account{}), routes, plans).Where("id = ? AND image_inflight < ?", id, concurrency)
	result := claim.Updates(map[string]any{"image_inflight": gorm.Expr("image_inflight + ?", 1), "last_used_at": now})
	if result.Error != nil || result.RowsAffected == 0 {
		return Account{}, false, result.Error
	}
	item, err := r.AccountByID(ctx, id)
	if err != nil {
		return Account{}, false, err
	}
	return item, true, nil
}

func (r *Repository) ReleaseImageAccount(ctx context.Context, email string, success bool, now string) (Account, error) {
	values := map[string]any{
		"image_inflight": gorm.Expr("CASE WHEN image_inflight > 0 THEN image_inflight - 1 ELSE 0 END"),
		"last_used_at":   now,
	}
	if success {
		values["success"] = gorm.Expr("success + 1")
		values["quota"] = gorm.Expr("CASE WHEN quota > 0 THEN quota - 1 ELSE 0 END")
		values["remaining"] = gorm.Expr("CASE WHEN remaining > 0 THEN remaining - 1 ELSE 0 END")
		values["status"] = gorm.Expr("CASE WHEN quota <= 1 THEN ? WHEN status = ? THEN ? ELSE status END", "限流", "限流", "正常")
	} else {
		values["fail"] = gorm.Expr("fail + 1")
	}
	result := r.db.WithContext(ctx).Model(&Account{}).Where("email = ?", email).Updates(values)
	if result.Error != nil {
		return Account{}, result.Error
	}
	if result.RowsAffected == 0 {
		return Account{}, ErrNotFound
	}
	return r.AccountByEmail(ctx, email)
}

func (r *Repository) ReleaseImageAccountByID(ctx context.Context, id int64) error {
	result := r.db.WithContext(ctx).Model(&Account{}).Where("id = ?", id).Update("image_inflight", gorm.Expr("CASE WHEN image_inflight > 0 THEN image_inflight - 1 ELSE 0 END"))
	return result.Error
}

func (r *Repository) ResetAccountImageInflight(ctx context.Context) error {
	return r.db.WithContext(ctx).Model(&Account{}).Where("image_inflight > 0").Update("image_inflight", 0).Error
}

func (r *Repository) AccountSummary(ctx context.Context) (map[string]int64, error) {
	var rows []struct {
		Status string
		Count  int64
		Quota  int64
	}
	if err := notQuarantined(r.db.WithContext(ctx).Model(&Account{})).Select("status, count(*) AS count, coalesce(sum(remaining), 0) AS quota").Group("status").Scan(&rows).Error; err != nil {
		return nil, err
	}
	var inflight int64
	if err := notQuarantined(r.db.WithContext(ctx).Model(&Account{})).Select("coalesce(sum(image_inflight), 0)").Scan(&inflight).Error; err != nil {
		return nil, err
	}
	quarantined, err := r.QuarantinedCount(ctx)
	if err != nil {
		return nil, err
	}
	result := map[string]int64{"total": 0, "active": 0, "limited": 0, "abnormal": 0, "disabled": 0, "quota": 0, "inflight": inflight, "quarantined": quarantined}
	for _, row := range rows {
		result["total"] += row.Count
		switch row.Status {
		case "正常":
			result["active"], result["quota"] = row.Count, row.Quota
		case "限流":
			result["limited"] = row.Count
		case "异常":
			result["abnormal"] = row.Count
		case "禁用":
			result["disabled"] = row.Count
		}
	}
	return result, nil
}
