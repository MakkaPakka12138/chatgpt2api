package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/basketikun/chatgpt2api/internal/repository"
)

// 从原 Python 版（JSON 存储）迁移：config.json → config.yaml，accounts.json → 数据库。
// 只读原文件；日志、任务记录、注册单不迁移。

// LegacyConfigReport 说明配置迁移搬了哪些项、跳过了哪些 Go 版没有的项。
type LegacyConfigReport struct {
	Migrated []string `json:"migrated"`
	Skipped  []string `json:"skipped"`
}

// legacyDirectKeys 与 Go 版 config.yaml 同名同结构的顶层项。
var legacyDirectKeys = []string{"base_url", "proxy", "global_system_prompt", "default_upstream_model_name", "default_thinking_effort", "chat_completion_cache", "upstream_resilience", "proxy_runtime", "mail_quota_url", "feishu_notify"}

// legacyImageKeys / legacyAccountKeys 是原版扁平字段到 Go 版 image、account 分组的对应关系。
var legacyImageKeys = map[string]string{"image_retention_days": "retention_days", "image_poll_timeout_secs": "poll_timeout_secs", "image_poll_interval_secs": "poll_interval_secs", "image_poll_initial_wait_secs": "poll_initial_wait_secs", "image_account_concurrency": "account_concurrency", "image_min_free_mb": "min_free_mb", "image_storage": "storage"}
var legacyAccountKeys = map[string]string{"refresh_account_interval_minute": "refresh_interval_minute", "auto_remove_invalid_accounts": "auto_remove_invalid", "account_scheduling_mode": "scheduling_mode", "image_remove_conversation_after_result": "remove_conversation_after_result"}

// legacyRegistrationDropped 是原版已不再使用的文本账号储备字段。
var legacyRegistrationDropped = []string{"text_enabled", "min_image_quota", "min_text_accounts", "min_text_quota", "text_account_capacity"}

// LegacyConfig 把原 config.json 转成 Go 版 config.yaml 的内容。
// imageModel 是对外的生图模型名，原版调用方默认使用 gpt-image-2。
func LegacyConfig(path string, imageModel string) (map[string]any, LegacyConfigReport, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, LegacyConfigReport{}, err
	}
	var source map[string]any
	if err := json.Unmarshal(data, &source); err != nil {
		return nil, LegacyConfigReport{}, fmt.Errorf("原 config.json 不是有效 JSON：%w", err)
	}
	report := LegacyConfigReport{}
	key, _ := source["auth-key"].(string)
	if strings.TrimSpace(key) == "" {
		return nil, report, errors.New("原 config.json 缺少 auth-key")
	}
	result := map[string]any{"api-key": strings.TrimSpace(key), "image_model_name": imageModel}
	handled := map[string]bool{"auth-key": true}
	for _, name := range legacyDirectKeys {
		if value, ok := source[name]; ok {
			result[name], handled[name] = value, true
			report.Migrated = append(report.Migrated, name)
		}
	}
	group := func(target string, mapping map[string]string) {
		values := map[string]any{}
		for from, to := range mapping {
			if value, ok := source[from]; ok {
				values[to], handled[from] = value, true
				report.Migrated = append(report.Migrated, from)
			}
		}
		if len(values) > 0 {
			result[target] = values
		}
	}
	group("image", legacyImageKeys)
	group("account", legacyAccountKeys)
	if registration, ok := source["registration"].(map[string]any); ok {
		copied := map[string]any{}
		for name, value := range registration {
			copied[name] = value
		}
		for _, name := range legacyRegistrationDropped {
			delete(copied, name)
		}
		result["registration"], handled["registration"] = copied, true
		report.Migrated = append(report.Migrated, "registration")
	}
	for name := range source {
		if !handled[name] {
			report.Skipped = append(report.Skipped, name)
		}
	}
	sort.Strings(report.Migrated)
	sort.Strings(report.Skipped)
	return result, report, nil
}

// LegacyAccountReport 是账号迁移结果。
type LegacyAccountReport struct {
	Total       int      `json:"total"`
	Added       int      `json:"added"`
	Updated     int      `json:"updated"`
	Quarantined int      `json:"quarantined"`
	Skipped     []string `json:"skipped"`
}

// LegacyAccounts 读取原 accounts.json 并转换为 Go 版账号，保留状态、额度、上传余量、
// 隔离信息与注册单号。无法解析 access_token 的记录跳过并在报告里列出。
func LegacyAccounts(path string) ([]repository.Account, LegacyAccountReport, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, LegacyAccountReport{}, err
	}
	var source []map[string]any
	if err := json.Unmarshal(data, &source); err != nil {
		return nil, LegacyAccountReport{}, fmt.Errorf("原 accounts.json 不是账号数组：%w", err)
	}
	report := LegacyAccountReport{Total: len(source), Skipped: []string{}}
	result := make([]repository.Account, 0, len(source))
	for index, raw := range source {
		label := legacyText(raw["email"])
		if label == "" {
			label = fmt.Sprintf("第 %d 条", index+1)
		}
		item, err := legacyAccount(raw)
		if err != nil {
			report.Skipped = append(report.Skipped, label+"："+err.Error())
			continue
		}
		if item.QuarantinedAt != nil {
			report.Quarantined++
		}
		result = append(result, item)
	}
	return result, report, nil
}

func legacyAccount(raw map[string]any) (repository.Account, error) {
	item := repository.Account{AccessToken: legacyText(raw["access_token"]), RefreshToken: legacyText(raw["refresh_token"]), IDToken: legacyText(raw["id_token"]), Proxy: legacyText(raw["proxy"])}
	if item.AccessToken == "" {
		return item, errors.New("缺少 access_token")
	}
	if err := applyTokenClaims(&item); err != nil {
		return item, err
	}
	if plan := legacyText(raw["type"]); plan != "" {
		item.Type = strings.ToLower(plan)
	}
	item.Status = legacyText(raw["status"])
	switch item.Status {
	case repository.StatusNormal, repository.StatusLimited, repository.StatusAbnormal, repository.StatusDisabled:
	default:
		item.Status = repository.StatusNormal
	}
	item.Quota = legacyInt(raw["quota"])
	item.Remaining = item.Quota
	item.Success, item.Fail = legacyInt(raw["success"]), legacyInt(raw["fail"])
	item.ResetAfter = legacyTime(raw["restore_at"])
	item.LastUsedAt = legacyTime(raw["last_used_at"])
	item.LastRefreshAt = legacyTime(raw["last_token_refresh_at"])
	item.LastError = legacyOptional(raw["last_refresh_error"])
	if created := legacyTime(raw["created_at"]); created != nil {
		item.CreatedAt = *created
	} else {
		item.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if value, ok := raw["upload_remaining"].(float64); ok {
		remaining := int(value)
		item.UploadRemaining = &remaining
	}
	item.UploadResetAt = legacyTime(raw["upload_reset_at"])
	item.UploadBlockedUntil = legacyTime(raw["upload_blocked_until"])
	item.UploadLastError = legacyOptional(raw["upload_last_error"])
	if quarantined := legacyTime(raw["quarantined_at"]); quarantined != nil {
		item.QuarantinedAt = quarantined
		item.QuarantineEvent = legacyOptional(raw["quarantine_event"])
		item.QuarantineReason = legacyOptional(raw["quarantine_reason"])
		if item.QuarantineEvent == nil {
			item.QuarantineEvent = stringPointer("legacy_import")
		}
	}
	if progress, ok := raw["limits_progress"].([]any); ok {
		for _, entry := range progress {
			if value, ok := entry.(map[string]any); ok {
				item.LimitsProgress = append(item.LimitsProgress, value)
			}
		}
	}
	item.RegistrationRequestID = legacyOptional(raw["registration_request_id"])
	return item, nil
}

func legacyText(value any) string {
	text, _ := value.(string)
	text = strings.TrimSpace(text)
	if text == "null" || text == "None" {
		return ""
	}
	return text
}

func legacyOptional(value any) *string {
	if text := legacyText(value); text != "" {
		return &text
	}
	return nil
}

func legacyInt(value any) int {
	switch current := value.(type) {
	case float64:
		return int(current)
	case string:
		var number int
		fmt.Sscan(current, &number)
		return number
	}
	return 0
}

// legacyTime 统一转为 RFC3339 UTC。原版无时区的时间（2006-01-02 15:04:05）按 UTC 处理，
// 与原容器默认时区一致。
func legacyTime(value any) *string {
	text := legacyText(value)
	if text == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999", "2006-01-02 15:04:05.999999", "2006-01-02 15:04:05"} {
		if parsed, err := time.Parse(layout, text); err == nil {
			formatted := parsed.UTC().Format(time.RFC3339)
			return &formatted
		}
	}
	return &text
}
