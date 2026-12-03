package config

import (
	"errors"
	"net/url"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// FeishuNotify 是飞书告警机器人设置，字段与原 Python 版 config.json 的 feishu_notify 一致。
// Enabled 缺省视为开启，没有填 webhook 时不会发送。
type FeishuNotify struct {
	Enabled             *bool  `yaml:"enabled,omitempty" json:"enabled"`
	WebhookURL          string `yaml:"webhook_url" json:"webhook_url"`
	Secret              string `yaml:"secret" json:"secret"`
	AccountEmptyMinutes int    `yaml:"account_empty_minutes,omitempty" json:"account_empty_minutes"`
	MailQuotaPercent    int    `yaml:"mail_quota_percent,omitempty" json:"mail_quota_percent"`
}

// AlertSettings 是归一化后的告警设置；环境变量 FEISHU_WEBHOOK_URL、FEISHU_SECRET 优先。
type AlertSettings struct {
	Enabled             bool   `json:"enabled"`
	WebhookURL          string `json:"-"`
	Secret              string `json:"-"`
	MailQuotaURL        string `json:"-"`
	HasWebhook          bool   `json:"has_webhook"`
	HasSecret           bool   `json:"has_secret"`
	HasMailQuotaURL     bool   `json:"has_mail_quota_url"`
	WebhookFromEnv      bool   `json:"webhook_from_env"`
	AccountEmptyMinutes int    `json:"account_empty_minutes"`
	MailQuotaPercent    int    `json:"mail_quota_percent"`
}

func defaultImageModelAliases() []string {
	return []string{"gpt-image-2", "gpt-image-2.5-sunburst", "gpt-image-2.5-flare", "gpt-image-2.6-sunburst", "gpt-image-2.6-flare"}
}

// Alerts 返回当前告警与邮箱额度设置。
func (c *Config) Alerts() AlertSettings {
	c.mu.RLock()
	defer c.mu.RUnlock()
	feishu := c.Feishu
	result := AlertSettings{Enabled: feishu.Enabled == nil || *feishu.Enabled, WebhookURL: strings.TrimSpace(feishu.WebhookURL), Secret: strings.TrimSpace(feishu.Secret), MailQuotaURL: strings.TrimSpace(c.MailQuotaURL)}
	if value := strings.TrimSpace(os.Getenv("FEISHU_WEBHOOK_URL")); value != "" {
		result.WebhookURL, result.WebhookFromEnv = value, true
	}
	if value := strings.TrimSpace(os.Getenv("FEISHU_SECRET")); value != "" {
		result.Secret = value
	}
	result.AccountEmptyMinutes = clampSetting(positive(feishu.AccountEmptyMinutes), 10, 1, 1440)
	result.MailQuotaPercent = clampSetting(positive(feishu.MailQuotaPercent), 10, 1, 99)
	result.HasWebhook, result.HasSecret, result.HasMailQuotaURL = result.WebhookURL != "", result.Secret != "", result.MailQuotaURL != ""
	return result
}

func positive(value int) *int {
	if value <= 0 {
		return nil
	}
	return &value
}

// AlertChanges 是告警设置的修改；密钥类字段为 nil 或空串时保留原值，Clear* 为 true 时清除。
type AlertChanges struct {
	Enabled             *bool   `json:"enabled"`
	WebhookURL          *string `json:"webhook_url"`
	Secret              *string `json:"secret"`
	MailQuotaURL        *string `json:"mail_quota_url"`
	ClearWebhook        bool    `json:"clear_webhook"`
	ClearSecret         bool    `json:"clear_secret"`
	ClearMailQuotaURL   bool    `json:"clear_mail_quota_url"`
	AccountEmptyMinutes *int    `json:"account_empty_minutes"`
	MailQuotaPercent    *int    `json:"mail_quota_percent"`
}

func validateHTTPURL(value string, field string) error {
	if value == "" {
		return nil
	}
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return errors.New(field + "必须是 http 或 https 地址")
	}
	return nil
}

// UpdateAlerts 合并保存飞书告警与邮箱额度设置并写回 config.yaml。
func (c *Config) UpdateAlerts(changes AlertChanges) (AlertSettings, error) {
	c.mu.Lock()
	feishu := c.Feishu
	mailURL := c.MailQuotaURL
	if changes.Enabled != nil {
		feishu.Enabled = changes.Enabled
	}
	if changes.WebhookURL != nil && strings.TrimSpace(*changes.WebhookURL) != "" {
		feishu.WebhookURL = strings.TrimSpace(*changes.WebhookURL)
	}
	if changes.ClearWebhook {
		feishu.WebhookURL = ""
	}
	if changes.Secret != nil && strings.TrimSpace(*changes.Secret) != "" {
		feishu.Secret = strings.TrimSpace(*changes.Secret)
	}
	if changes.ClearSecret {
		feishu.Secret = ""
	}
	if changes.MailQuotaURL != nil && strings.TrimSpace(*changes.MailQuotaURL) != "" {
		mailURL = strings.TrimSpace(*changes.MailQuotaURL)
	}
	if changes.ClearMailQuotaURL {
		mailURL = ""
	}
	if changes.AccountEmptyMinutes != nil {
		if *changes.AccountEmptyMinutes < 1 || *changes.AccountEmptyMinutes > 1440 {
			c.mu.Unlock()
			return AlertSettings{}, errors.New("无可用账号告警时长需在 1 到 1440 分钟之间")
		}
		feishu.AccountEmptyMinutes = *changes.AccountEmptyMinutes
	}
	if changes.MailQuotaPercent != nil {
		if *changes.MailQuotaPercent < 1 || *changes.MailQuotaPercent > 99 {
			c.mu.Unlock()
			return AlertSettings{}, errors.New("邮箱额度告警比例需在 1% 到 99% 之间")
		}
		feishu.MailQuotaPercent = *changes.MailQuotaPercent
	}
	if err := validateHTTPURL(feishu.WebhookURL, "飞书机器人地址"); err != nil {
		c.mu.Unlock()
		return AlertSettings{}, err
	}
	if err := validateHTTPURL(mailURL, "邮箱额度接口"); err != nil {
		c.mu.Unlock()
		return AlertSettings{}, err
	}
	encoded, err := yaml.Marshal(feishu)
	if err == nil {
		var raw map[string]any
		if err = yaml.Unmarshal(encoded, &raw); err == nil {
			c.raw["feishu_notify"], c.raw["mail_quota_url"] = raw, mailURL
			var data []byte
			if data, err = yaml.Marshal(c.raw); err == nil {
				err = os.WriteFile(c.path, data, 0600)
			}
		}
	}
	if err == nil {
		c.Feishu, c.MailQuotaURL = feishu, mailURL
	}
	c.mu.Unlock()
	if err != nil {
		return AlertSettings{}, err
	}
	return c.Alerts(), nil
}
