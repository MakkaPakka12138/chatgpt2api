package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

type Config struct {
	APIKey         string          `yaml:"api-key" json:"-"`
	DatabaseURL    string          `yaml:"-" json:"-"`
	BaseURL        string          `yaml:"base_url" json:"base_url"`
	Proxy          string          `yaml:"proxy" json:"proxy"`
	SystemPrompt   string          `yaml:"global_system_prompt" json:"global_system_prompt"`
	DefaultModel   string          `yaml:"default_upstream_model_name" json:"default_upstream_model_name"`
	ThinkingEffort string          `yaml:"default_thinking_effort" json:"default_thinking_effort"`
	ImageModelName string          `yaml:"image_model_name" json:"image_model_name"`
	Account        AccountSettings `yaml:"account" json:"account"`
	Image          ImageSettings   `yaml:"image" json:"image"`
	ProxyRuntime   ProxyRuntime    `yaml:"proxy_runtime" json:"proxy_runtime"`
	Cache          CacheSettings   `yaml:"chat_completion_cache" json:"chat_completion_cache"`
	Resilience     Resilience      `yaml:"upstream_resilience" json:"upstream_resilience"`
	ProxyPool      ProxyPool       `yaml:"proxy_pool" json:"proxy_pool"`
	Registration   Registration    `yaml:"registration" json:"-"`
	// ImageModelAliases 是与 image_model_name 等价的生图模型名，沿用原 Python 版的白名单
	ImageModelAliases []string `yaml:"image_model_aliases" json:"image_model_aliases"`
	// MailQuotaURL 是邮箱额度查询地址，通常包含 API 密钥，只在专用接口里以“已设置”展示
	MailQuotaURL string       `yaml:"mail_quota_url" json:"-"`
	Feishu       FeishuNotify `yaml:"feishu_notify" json:"-"`
	MaxUploadMB    int64           `yaml:"max_upload_mb" json:"max_upload_mb"`
	Port           string          `yaml:"-" json:"-"`
	Bind           string          `yaml:"-" json:"-"`
	Version        string          `yaml:"-" json:"-"`
	path           string
	raw            map[string]any
	mu             sync.RWMutex
}

// 未配置对外生图模型名称时使用的名称
const defaultImageModelName = "gpt-image-2.6"

type AccountSettings struct {
	RefreshIntervalMinute int    `yaml:"refresh_interval_minute" json:"refresh_interval_minute"`
	AutoRemoveInvalid     bool   `yaml:"auto_remove_invalid" json:"auto_remove_invalid"`
	RemoveConversation    bool   `yaml:"remove_conversation_after_result" json:"remove_conversation_after_result"`
	SchedulingMode        string `yaml:"scheduling_mode" json:"scheduling_mode"`
}

// 账号调度模式：轮询（默认）或按存储顺序优先使用前面的账号。
const (
	SchedulingRoundRobin = "round_robin"
	SchedulingSequential = "sequential"
)

// Scheduling 返回归一化后的调度模式，旧配置缺失时按轮询处理。
func (s AccountSettings) Scheduling() string {
	if s.SchedulingMode == SchedulingSequential {
		return SchedulingSequential
	}
	return SchedulingRoundRobin
}

// Resilience 控制上游网络层失败的指数退避重试和统一代理的备用切换。
type Resilience struct {
	Enabled              bool    `yaml:"enabled" json:"enabled"`
	RetryAttempts        int     `yaml:"retry_attempts" json:"retry_attempts"`
	RetryBaseDelaySecs   float64 `yaml:"retry_base_delay_secs" json:"retry_base_delay_secs"`
	RetryMaxDelaySecs    float64 `yaml:"retry_max_delay_secs" json:"retry_max_delay_secs"`
	BackupProxyURL       string  `yaml:"backup_proxy_url" json:"backup_proxy_url"`
	FailoverCooldownSecs int     `yaml:"failover_cooldown_secs" json:"failover_cooldown_secs"`
}

// ProxyPool 是可选代理池的开关与健康检测间隔；节点和账号绑定保存在数据库。
type ProxyPool struct {
	Enabled              bool `yaml:"enabled" json:"enabled"`
	CheckIntervalSeconds int  `yaml:"check_interval_seconds" json:"check_interval_seconds"`
}

// Registration 是账号储备与注册服务（C）联动的策略。两个补号开关互相独立：
// 按需补号看待生成图片缺多少额度，巡查补号把可用账号补到最低储备。
type Registration struct {
	BaseURL               string `yaml:"base_url" json:"base_url"`
	APIKey                string `yaml:"api_key" json:"api_key"`
	DemandEnabled         *bool  `yaml:"demand_enabled,omitempty" json:"demand_enabled"`
	PatrolEnabled         *bool  `yaml:"patrol_enabled,omitempty" json:"patrol_enabled"`
	LegacyEnabled         *bool  `yaml:"enabled,omitempty" json:"enabled"`
	// TextEnabled 对话补号：维护可用对话账号数和剩余对话总额度，默认关闭
	TextEnabled           *bool  `yaml:"text_enabled,omitempty" json:"text_enabled"`
	MinImageQuota         *int   `yaml:"min_image_quota,omitempty" json:"min_image_quota"`
	MinTextAccounts       *int   `yaml:"min_text_accounts,omitempty" json:"min_text_accounts"`
	MinTextQuota          *int   `yaml:"min_text_quota,omitempty" json:"min_text_quota"`
	TextAccountCapacity   *int   `yaml:"text_account_capacity,omitempty" json:"text_account_capacity"`
	WantRefreshToken      bool   `yaml:"want_refresh_token" json:"want_refresh_token"`
	MinReadyAccounts      *int   `yaml:"min_ready_accounts,omitempty" json:"min_ready_accounts"`
	MinReadyQuota         *int   `yaml:"min_ready_quota,omitempty" json:"min_ready_quota"`
	MaxConcurrency        *int   `yaml:"max_concurrency,omitempty" json:"max_concurrency"`
	GenerationConcurrency *int   `yaml:"generation_concurrency,omitempty" json:"generation_concurrency"`
	AccountCapacity       *int   `yaml:"account_capacity,omitempty" json:"account_capacity"`
	RegistrationSeconds   *int   `yaml:"registration_seconds,omitempty" json:"registration_seconds"`
	SuccessRatePercent    *int   `yaml:"success_rate_percent,omitempty" json:"success_rate_percent"`
	WarmupSeconds         *int   `yaml:"warmup_seconds,omitempty" json:"warmup_seconds"`
	AccountWaitSeconds    *int   `yaml:"account_wait_seconds,omitempty" json:"account_wait_seconds"`
	FailureBackoffSeconds *int   `yaml:"failure_backoff_seconds,omitempty" json:"failure_backoff_seconds"`
	// AccountUploadCapacity 新号的文件上传次数（实测免费号多为 15），按需补号据此估算新号能服务几个商品
	AccountUploadCapacity *int `yaml:"account_upload_capacity,omitempty" json:"account_upload_capacity"`
	// 相邻两次建号之间随机等待 [OrderIntervalMinSeconds, OrderIntervalMaxSeconds] 秒，避免一次性建一批号
	OrderIntervalMinSeconds *int `yaml:"order_interval_min_seconds,omitempty" json:"order_interval_min_seconds"`
	OrderIntervalMaxSeconds *int `yaml:"order_interval_max_seconds,omitempty" json:"order_interval_max_seconds"`
	// 新注册的账号入池后静置 [NewAccountWarmupMinSeconds, NewAccountWarmupMaxSeconds] 秒（每个账号随机、固定）再派单；
	// 实测入池后马上使用的新号大多在第一次对话时被作废。上限设为 0 关闭静置期。
	NewAccountWarmupMinSeconds *int `yaml:"new_account_warmup_min_seconds,omitempty" json:"new_account_warmup_min_seconds"`
	NewAccountWarmupMaxSeconds *int `yaml:"new_account_warmup_max_seconds,omitempty" json:"new_account_warmup_max_seconds"`
}

// RegistrationSettings 是归一化后的注册联动设置。
type RegistrationSettings struct {
	BaseURL               string `json:"base_url"`
	APIKey                string `json:"api_key"`
	HasAPIKey             bool   `json:"has_api_key"`
	Enabled               bool   `json:"enabled"`
	DemandEnabled         bool   `json:"demand_enabled"`
	PatrolEnabled         bool   `json:"patrol_enabled"`
	TextEnabled           bool   `json:"text_enabled"`
	WantRefreshToken      bool   `json:"want_refresh_token"`
	MinImageQuota         int    `json:"min_image_quota"`
	MinTextAccounts       int    `json:"min_text_accounts"`
	MinTextQuota          int    `json:"min_text_quota"`
	TextAccountCapacity   int    `json:"text_account_capacity"`
	MinReadyAccounts      int    `json:"min_ready_accounts"`
	MinReadyQuota         int    `json:"min_ready_quota"`
	MaxConcurrency        int    `json:"max_concurrency"`
	GenerationConcurrency int    `json:"generation_concurrency"`
	AccountCapacity       int    `json:"account_capacity"`
	RegistrationSeconds   int    `json:"registration_seconds"`
	SuccessRatePercent    int    `json:"success_rate_percent"`
	WarmupSeconds         int    `json:"warmup_seconds"`
	AccountWaitSeconds    int    `json:"account_wait_seconds"`
	FailureBackoffSeconds int    `json:"failure_backoff_seconds"`
	AccountUploadCapacity   int `json:"account_upload_capacity"`
	OrderIntervalMinSeconds int `json:"order_interval_min_seconds"`
	OrderIntervalMaxSeconds int `json:"order_interval_max_seconds"`
	NewAccountWarmupMinSeconds int `json:"new_account_warmup_min_seconds"`
	NewAccountWarmupMaxSeconds int `json:"new_account_warmup_max_seconds"`
}

func clampSetting(value *int, fallback int, minimum int, maximum int) int {
	if value == nil {
		return fallback
	}
	return min(maximum, max(minimum, *value))
}

// Normalized 补齐默认值；旧配置只有 enabled 时两个补号开关都跟随它。
func (r Registration) Normalized() RegistrationSettings {
	legacy := r.LegacyEnabled != nil && *r.LegacyEnabled
	result := RegistrationSettings{BaseURL: strings.TrimRight(strings.TrimSpace(r.BaseURL), "/"), APIKey: strings.TrimSpace(r.APIKey), DemandEnabled: legacy, PatrolEnabled: legacy, WantRefreshToken: r.WantRefreshToken}
	if r.DemandEnabled != nil {
		result.DemandEnabled = *r.DemandEnabled
	}
	if r.PatrolEnabled != nil {
		result.PatrolEnabled = *r.PatrolEnabled
	}
	result.TextEnabled = r.TextEnabled != nil && *r.TextEnabled
	result.Enabled = result.DemandEnabled || result.PatrolEnabled || result.TextEnabled
	result.HasAPIKey = result.APIKey != ""
	result.MinReadyAccounts = clampSetting(r.MinReadyAccounts, 5, 0, 100)
	result.MinReadyQuota = clampSetting(r.MinReadyQuota, 3, 1, 25)
	result.MinImageQuota = clampSetting(r.MinImageQuota, 30, 0, 1000000)
	result.MinTextAccounts = clampSetting(r.MinTextAccounts, 5, 0, 100)
	result.MinTextQuota = clampSetting(r.MinTextQuota, 100, 0, 1000000)
	result.TextAccountCapacity = clampSetting(r.TextAccountCapacity, 50, 1, 10000)
	result.MaxConcurrency = clampSetting(r.MaxConcurrency, 3, 1, 20)
	result.GenerationConcurrency = clampSetting(r.GenerationConcurrency, 3, 1, 16)
	result.AccountCapacity = clampSetting(r.AccountCapacity, 25, 1, 1000)
	result.RegistrationSeconds = clampSetting(r.RegistrationSeconds, 90, 1, 900)
	result.SuccessRatePercent = clampSetting(r.SuccessRatePercent, 80, 1, 100)
	result.WarmupSeconds = clampSetting(r.WarmupSeconds, 300, 30, 3600)
	result.AccountWaitSeconds = clampSetting(r.AccountWaitSeconds, 900, 30, 7200)
	result.FailureBackoffSeconds = clampSetting(r.FailureBackoffSeconds, 300, 10, 3600)
	result.AccountUploadCapacity = clampSetting(r.AccountUploadCapacity, 15, 1, 1000)
	result.OrderIntervalMinSeconds = clampSetting(r.OrderIntervalMinSeconds, 30, 0, 3600)
	result.OrderIntervalMaxSeconds = max(result.OrderIntervalMinSeconds, clampSetting(r.OrderIntervalMaxSeconds, 60, 0, 3600))
	result.NewAccountWarmupMaxSeconds = clampSetting(r.NewAccountWarmupMaxSeconds, 600, 0, 7200)
	result.NewAccountWarmupMinSeconds = min(result.NewAccountWarmupMaxSeconds, clampSetting(r.NewAccountWarmupMinSeconds, 150, 0, 7200))
	return result
}

// Public 返回不含服务密钥的设置。
func (s RegistrationSettings) Public() RegistrationSettings {
	s.APIKey = ""
	return s
}

func validateRegistration(settings RegistrationSettings) error {
	if settings.MinReadyQuota > settings.AccountCapacity {
		return errors.New("每号储备额度不能超过新账号预计额度")
	}
	if settings.BaseURL != "" {
		parsed, err := url.Parse(settings.BaseURL)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return errors.New("注册服务地址必须是 HTTP(S) 服务根地址，凭证请填写在服务密钥中")
		}
	}
	if settings.Enabled && (settings.BaseURL == "" || settings.APIKey == "") {
		return errors.New("启用自动补号前请填写注册服务地址和服务密钥")
	}
	return nil
}

// UpdateRegistration 合并并保存注册联动设置：密钥留空保留原值，clear_api_key 清除；
// 只传 enabled 的旧调用方等价于两个补号开关一起开关。
func (c *Config) UpdateRegistration(changes map[string]any) (RegistrationSettings, error) {
	c.mu.RLock()
	previous, _ := c.raw["registration"].(map[string]any)
	c.mu.RUnlock()
	merged := map[string]any{}
	for key, value := range previous {
		merged[key] = value
	}
	// 只传 enabled 的旧调用方：两个图片补号开关跟随它；关闭时也停止对话补号，开启不隐式启用对话补号
	if _, ok := changes["enabled"]; ok {
		_, demand := changes["demand_enabled"]
		_, patrol := changes["patrol_enabled"]
		_, text := changes["text_enabled"]
		if !demand && !patrol && !text {
			changes["demand_enabled"], changes["patrol_enabled"] = changes["enabled"], changes["enabled"]
			if enabled, _ := changes["enabled"].(bool); !enabled {
				changes["text_enabled"] = false
			}
		}
	}
	clearKey, _ := changes["clear_api_key"].(bool)
	for key, value := range changes {
		switch key {
		case "api_key":
			if text, _ := value.(string); strings.TrimSpace(text) != "" {
				merged[key] = strings.TrimSpace(text)
			}
		case "enabled", "has_api_key", "clear_api_key":
		default:
			merged[key] = value
		}
	}
	delete(merged, "enabled")
	if clearKey {
		merged["api_key"] = ""
	}
	data, err := yaml.Marshal(merged)
	if err != nil {
		return RegistrationSettings{}, err
	}
	var parsed Registration
	if err := yaml.Unmarshal(data, &parsed); err != nil {
		return RegistrationSettings{}, errors.New("注册联动设置格式不正确")
	}
	settings := parsed.Normalized()
	if err := validateRegistration(settings); err != nil {
		return RegistrationSettings{}, err
	}
	if _, err := c.Update(map[string]any{"registration": merged}); err != nil {
		return RegistrationSettings{}, err
	}
	return settings, nil
}

func defaultResilience() Resilience {
	return Resilience{RetryAttempts: 2, RetryBaseDelaySecs: 1, RetryMaxDelaySecs: 8, FailoverCooldownSecs: 60}
}

// Normalized 把越界或缺失的值收敛到允许范围。
func (r Resilience) Normalized() Resilience {
	defaults := defaultResilience()
	if r.RetryAttempts < 0 {
		r.RetryAttempts = defaults.RetryAttempts
	}
	r.RetryAttempts = min(5, r.RetryAttempts)
	if r.RetryBaseDelaySecs <= 0 {
		r.RetryBaseDelaySecs = defaults.RetryBaseDelaySecs
	}
	r.RetryBaseDelaySecs = min(10, max(0.5, r.RetryBaseDelaySecs))
	if r.RetryMaxDelaySecs <= 0 {
		r.RetryMaxDelaySecs = defaults.RetryMaxDelaySecs
	}
	r.RetryMaxDelaySecs = max(r.RetryBaseDelaySecs, min(60, max(1, r.RetryMaxDelaySecs)))
	if r.FailoverCooldownSecs <= 0 {
		r.FailoverCooldownSecs = defaults.FailoverCooldownSecs
	}
	r.FailoverCooldownSecs = min(600, max(10, r.FailoverCooldownSecs))
	r.BackupProxyURL = strings.TrimSpace(r.BackupProxyURL)
	return r
}

// Normalized 返回检测间隔在 60–3600 秒之间的代理池设置。
func (p ProxyPool) Normalized() ProxyPool {
	if p.CheckIntervalSeconds <= 0 {
		p.CheckIntervalSeconds = 300
	}
	p.CheckIntervalSeconds = min(3600, max(60, p.CheckIntervalSeconds))
	return p
}

func validateBackupProxy(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	if !strings.Contains(value, "://") {
		value = "http://" + value
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return errors.New("备用代理地址格式无效")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return errors.New("备用代理地址必须以 http://、https://、socks5:// 或 socks5h:// 开头，并包含主机名")
	}
	if parsed.Hostname() == "" {
		return errors.New("备用代理地址必须以 http://、https://、socks5:// 或 socks5h:// 开头，并包含主机名")
	}
	return nil
}

type ImageSettings struct {
	RetentionDays          int          `yaml:"retention_days" json:"retention_days"`
	PollTimeoutSeconds     int          `yaml:"poll_timeout_secs" json:"poll_timeout_secs"`
	PollIntervalSeconds    float64      `yaml:"poll_interval_secs" json:"poll_interval_secs"`
	PollInitialWaitSeconds float64      `yaml:"poll_initial_wait_secs" json:"poll_initial_wait_secs"`
	AccountConcurrency     int          `yaml:"account_concurrency" json:"account_concurrency"`
	AccountRetries         int          `yaml:"account_retries" json:"account_retries"`
	CodexModel             string       `yaml:"codex_model" json:"codex_model"`
	CodexImageModel        string       `yaml:"codex_image_model" json:"codex_image_model"`
	MinFreeMB              int          `yaml:"min_free_mb" json:"min_free_mb"`
	Storage                ImageStorage `yaml:"storage" json:"storage"`
}

type ImageStorage struct {
	Enabled        bool   `yaml:"enabled" json:"enabled"`
	Mode           string `yaml:"mode" json:"mode"`
	WebDAVURL      string `yaml:"webdav_url" json:"webdav_url"`
	WebDAVUsername string `yaml:"webdav_username" json:"webdav_username"`
	WebDAVPassword string `yaml:"webdav_password" json:"-"`
	WebDAVRootPath string `yaml:"webdav_root_path" json:"webdav_root_path"`
	PublicBaseURL  string `yaml:"public_base_url" json:"public_base_url"`
}

type ProxyRuntime struct {
	Enabled          bool              `yaml:"enabled" json:"enabled"`
	EgressMode       string            `yaml:"egress_mode" json:"egress_mode"`
	ProxyURL         string            `yaml:"proxy_url" json:"proxy_url"`
	ResourceProxyURL string            `yaml:"resource_proxy_url" json:"resource_proxy_url"`
	Clearance        ClearanceSettings `yaml:"clearance" json:"clearance"`
}

type ClearanceSettings struct {
	Mode            string `yaml:"mode" json:"mode"`
	CFCookies       string `yaml:"cf_cookies" json:"-"`
	CFClearance     string `yaml:"cf_clearance" json:"-"`
	UserAgent       string `yaml:"user_agent" json:"user_agent"`
	FlareSolverrURL string `yaml:"flaresolverr_url" json:"flaresolverr_url"`
	TimeoutSeconds  int    `yaml:"timeout_sec" json:"timeout_sec"`
	RefreshInterval int    `yaml:"refresh_interval" json:"refresh_interval"`
}

type CacheSettings struct {
	Enabled                bool `yaml:"enabled" json:"enabled"`
	TTLSeconds             int  `yaml:"ttl_seconds" json:"ttl_seconds"`
	MaxEntries             int  `yaml:"max_entries" json:"max_entries"`
	StreamCache            bool `yaml:"stream_cache" json:"stream_cache"`
	NormalizeMessages      bool `yaml:"normalize_messages" json:"normalize_messages"`
	DropAdjacentDuplicates bool `yaml:"drop_adjacent_duplicates" json:"drop_adjacent_duplicates"`
	DropAssistantHistory   bool `yaml:"drop_assistant_history" json:"drop_assistant_history"`
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	cfg := &Config{DefaultModel: "auto", ThinkingEffort: "auto", MaxUploadMB: 50, Port: "3000", Version: "0.0.0", path: path, raw: map[string]any{}, Account: AccountSettings{RefreshIntervalMinute: 5, AutoRemoveInvalid: true}, Image: ImageSettings{RetentionDays: 30, PollTimeoutSeconds: 300, PollIntervalSeconds: 5, PollInitialWaitSeconds: 10, AccountConcurrency: 3, AccountRetries: 2, CodexModel: "gpt-6-luna", CodexImageModel: "gpt-image-2.6", MinFreeMB: 500, Storage: ImageStorage{Mode: "local", WebDAVRootPath: "chatgpt2api/images"}}, Cache: CacheSettings{Enabled: true, TTLSeconds: 60, MaxEntries: 256, StreamCache: true, NormalizeMessages: true, DropAdjacentDuplicates: true}}
	if len(data) > 0 {
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, err
		}
		if err := yaml.Unmarshal(data, &cfg.raw); err != nil {
			return nil, err
		}
	}
	if cfg.ImageModelName == "" {
		cfg.ImageModelName = defaultImageModelName
	}
	if _, ok := cfg.raw["upstream_resilience"]; !ok {
		cfg.Resilience = defaultResilience()
	}
	if _, ok := cfg.raw["image_model_aliases"]; !ok {
		cfg.ImageModelAliases = defaultImageModelAliases()
	}
	cfg.DatabaseURL = os.Getenv("DATABASE_URL")
	if cfg.DatabaseURL == "" {
		cfg.DatabaseURL = "sqlite:///" + filepath.Join("data", "chatgpt2api.db")
	}
	if value := os.Getenv("CHATGPT2API_AUTH_KEY"); value != "" {
		cfg.APIKey = value
	}
	if value := os.Getenv("PORT"); value != "" {
		cfg.Port = value
	}
	// 监听地址。默认空 = 监听全部网卡(0.0.0.0)，与历史行为一致。
	// 需要收紧到回环时设 BIND_ADDR=127.0.0.1；端口仍由 PORT 决定，不要写进 BIND_ADDR。
	if value := strings.TrimSpace(os.Getenv("BIND_ADDR")); value != "" {
		if err := validateBind(value); err != nil {
			return nil, err
		}
		cfg.Bind = value
	}
	if data, err := os.ReadFile("VERSION"); err == nil && strings.TrimSpace(string(data)) != "" {
		cfg.Version = strings.TrimSpace(string(data))
	}
	if cfg.APIKey == "" {
		return nil, errors.New("请先在 config.yaml 或 CHATGPT2API_AUTH_KEY 中设置管理员密钥")
	}
	return cfg, nil
}

// validateBind 只接受裸的监听地址（IP 或主机名），端口必须通过 PORT 配置。
// 否则 net.JoinHostPort 会把 "127.0.0.1:8080" 当成主机名，启动时只报难以理解的解析错误。
func validateBind(value string) error {
	if _, err := netip.ParseAddr(value); err == nil {
		return nil
	}
	if strings.ContainsAny(value, ":/[]") {
		return fmt.Errorf("BIND_ADDR 只填写监听地址（IP 或主机名），不要包含端口或方括号；端口请用 PORT 配置：%q", value)
	}
	if strings.ContainsAny(value, " \t\r\n%") {
		return fmt.Errorf("BIND_ADDR 不是合法的监听地址：%q", value)
	}
	return nil
}

func (c *Config) Public() map[string]any {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.publicLocked()
}

func (c *Config) Update(values map[string]any) (map[string]any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	image, _ := c.raw["image"].(map[string]any)
	if image == nil {
		image = map[string]any{}
	}
	account, _ := c.raw["account"].(map[string]any)
	if account == nil {
		account = map[string]any{}
	}
	imageFields := map[string]string{"image_retention_days": "retention_days", "image_poll_timeout_secs": "poll_timeout_secs", "image_poll_interval_secs": "poll_interval_secs", "image_poll_initial_wait_secs": "poll_initial_wait_secs", "image_account_concurrency": "account_concurrency", "image_account_retries": "account_retries", "image_codex_model": "codex_model", "image_codex_image_model": "codex_image_model", "image_min_free_mb": "min_free_mb"}
	if value, ok := values["account_scheduling_mode"]; ok && value != SchedulingRoundRobin && value != SchedulingSequential {
		return nil, errors.New("账号调度模式必须为轮询或顺序使用")
	}
	if value, ok := values["upstream_resilience"].(map[string]any); ok {
		backup, _ := value["backup_proxy_url"].(string)
		if err := validateBackupProxy(backup); err != nil {
			return nil, err
		}
	}
	accountFields := map[string]string{"refresh_account_interval_minute": "refresh_interval_minute", "auto_remove_invalid_accounts": "auto_remove_invalid", "remove_conversation_after_result": "remove_conversation_after_result", "account_scheduling_mode": "scheduling_mode"}
	for field, key := range imageFields {
		if value, ok := values[field]; ok {
			image[key] = value
			delete(values, field)
		}
	}
	for field, key := range accountFields {
		if value, ok := values[field]; ok {
			account[key] = value
			delete(values, field)
		}
	}
	if value, ok := values["image_storage"]; ok {
		if storage, ok := value.(map[string]any); ok {
			previous, _ := image["storage"].(map[string]any)
			if storage["webdav_password"] == nil || storage["webdav_password"] == "" {
				storage["webdav_password"] = previous["webdav_password"]
			}
			delete(storage, "has_webdav_password")
		}
		image["storage"] = value
		delete(values, "image_storage")
	}
	c.raw["image"], c.raw["account"] = image, account
	for key, value := range values {
		if key != "api-key" && key != "mail_quota_url" && key != "feishu_notify" {
			if key == "proxy_runtime" {
				value = preserveClearance(c.raw[key], value)
			}
			c.raw[key] = value
		}
	}
	data, err := yaml.Marshal(c.raw)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(c.path, data, 0600); err != nil {
		return nil, err
	}
	var current Config
	if err := yaml.Unmarshal(data, &current); err != nil {
		return nil, err
	}
	c.Proxy, c.BaseURL, c.SystemPrompt, c.DefaultModel, c.ThinkingEffort, c.Account, c.Image, c.ProxyRuntime, c.Cache = current.Proxy, current.BaseURL, current.SystemPrompt, current.DefaultModel, current.ThinkingEffort, current.Account, current.Image, current.ProxyRuntime, current.Cache
	c.Resilience, c.ProxyPool, c.Registration = defaultResilience(), current.ProxyPool, current.Registration
	c.ImageModelAliases, c.MailQuotaURL, c.Feishu = current.ImageModelAliases, current.MailQuotaURL, current.Feishu
	if _, ok := c.raw["image_model_aliases"]; !ok {
		c.ImageModelAliases = defaultImageModelAliases()
	}
	if _, ok := c.raw["upstream_resilience"]; ok {
		c.Resilience = current.Resilience
	}
	c.ImageModelName = current.ImageModelName
	if current.MaxUploadMB > 0 {
		c.MaxUploadMB = current.MaxUploadMB
	}
	if c.ImageModelName == "" {
		c.ImageModelName = defaultImageModelName
	}
	return c.publicLocked(), nil
}

func (c *Config) publicLocked() map[string]any {
	result := publicCopy(c.raw)
	delete(result, "image")
	delete(result, "account")
	delete(result, "mail_quota_url")
	delete(result, "feishu_notify")
	result["image_model_name"] = c.ImageModelName
	result["image_model_aliases"] = c.ImageModelAliases
	result["image_retention_days"] = c.Image.RetentionDays
	result["image_poll_timeout_secs"] = c.Image.PollTimeoutSeconds
	result["image_poll_interval_secs"] = c.Image.PollIntervalSeconds
	result["image_poll_initial_wait_secs"] = c.Image.PollInitialWaitSeconds
	result["image_account_concurrency"] = c.Image.AccountConcurrency
	result["image_account_retries"] = c.Image.AccountRetries
	result["image_codex_model"] = c.Image.CodexModel
	result["image_codex_image_model"] = c.Image.CodexImageModel
	result["image_min_free_mb"] = c.Image.MinFreeMB
	result["refresh_account_interval_minute"] = c.Account.RefreshIntervalMinute
	result["auto_remove_invalid_accounts"] = c.Account.AutoRemoveInvalid
	result["remove_conversation_after_result"] = c.Account.RemoveConversation
	result["account_scheduling_mode"] = c.Account.Scheduling()
	result["upstream_resilience"] = c.Resilience.Normalized()
	result["proxy_pool"] = c.ProxyPool.Normalized()
	result["registration"] = c.Registration.Normalized().Public()
	storage := map[string]any{}
	data, _ := yaml.Marshal(c.Image.Storage)
	yaml.Unmarshal(data, &storage)
	storage["has_webdav_password"] = c.Image.Storage.WebDAVPassword != ""
	delete(storage, "webdav_password")
	result["image_storage"] = storage
	maskSecrets(result)
	return result
}
func publicCopy(values map[string]any) map[string]any {
	data, _ := yaml.Marshal(values)
	result := map[string]any{}
	yaml.Unmarshal(data, &result)
	delete(result, "api-key")
	return result
}
func maskSecrets(values map[string]any) {
	if runtime, ok := values["proxy_runtime"].(map[string]any); ok {
		if clearance, ok := runtime["clearance"].(map[string]any); ok {
			cookies, _ := clearance["cf_cookies"].(string)
			token, _ := clearance["cf_clearance"].(string)
			clearance["has_cf_cookies"] = cookies != ""
			clearance["has_cf_clearance"] = token != ""
			delete(clearance, "cf_cookies")
			delete(clearance, "cf_clearance")
		}
	}
}
func preserveClearance(current any, incoming any) any {
	next, ok := incoming.(map[string]any)
	if !ok {
		return incoming
	}
	previous, _ := current.(map[string]any)
	previousClearance, _ := previous["clearance"].(map[string]any)
	clearance, _ := next["clearance"].(map[string]any)
	if clearance == nil {
		return incoming
	}
	if clearance["has_cf_cookies"] == true && clearance["cf_cookies"] == nil {
		clearance["cf_cookies"] = previousClearance["cf_cookies"]
	}
	if clearance["has_cf_clearance"] == true && clearance["cf_clearance"] == nil {
		clearance["cf_clearance"] = previousClearance["cf_clearance"]
	}
	delete(clearance, "has_cf_cookies")
	delete(clearance, "has_cf_clearance")
	return next
}

