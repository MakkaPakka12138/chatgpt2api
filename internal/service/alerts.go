package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
)

// MailQuota 是邮箱额度接口返回的总量、已用与剩余。
type MailQuota struct {
	Left  int64 `json:"quota_left"`
	Total int64 `json:"quota_total"`
	Used  int64 `json:"quota_used"`
}

// MailQuotaStatus 是对外展示的邮箱额度；不返回接口地址，地址里通常带 API 密钥。
type MailQuotaStatus struct {
	Configured bool       `json:"configured"`
	Quota      *MailQuota `json:"quota"`
	UpdatedAt  *string    `json:"updated_at"`
	Error      string     `json:"error"`
}

// MailQuotaService 查询管理员配置的邮箱额度接口，结果缓存 30 秒。
type MailQuotaService struct {
	config    *config.Config
	client    *http.Client
	mu        sync.Mutex
	url       string
	quota     *MailQuota
	updatedAt *string
	checkedAt time.Time
	err       string
}

func NewMailQuotaService(cfg *config.Config) *MailQuotaService {
	// 不走代理、不跟随跳转，与原 Python 版一致。
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &MailQuotaService{config: cfg, client: client}
}

func (s *MailQuotaService) Get(ctx context.Context, refresh bool) MailQuotaStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	url := s.config.Alerts().MailQuotaURL
	if url != s.url {
		s.url, s.quota, s.updatedAt, s.checkedAt, s.err = url, nil, nil, time.Time{}, ""
	}
	if url != "" && (refresh || time.Since(s.checkedAt) >= 30*time.Second) {
		quota, err := s.fetch(ctx, url)
		if err != nil {
			s.err = err.Error()
		} else {
			stamp := time.Now().UTC().Format(time.RFC3339)
			s.quota, s.updatedAt, s.err = quota, &stamp, ""
		}
		s.checkedAt = time.Now()
	}
	result := MailQuotaStatus{Configured: url != "", UpdatedAt: s.updatedAt, Error: s.err}
	if s.quota != nil {
		quota := *s.quota
		result.Quota = &quota
	}
	return result
}

var errMailQuotaConnect = errors.New("无法连接额度接口，请检查 URL、网络及 API 密钥")

func (s *MailQuotaService) fetch(ctx context.Context, url string) (*MailQuota, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, errMailQuotaConnect
	}
	response, err := s.client.Do(request)
	if err != nil {
		// 请求错误里可能带着含密钥的地址，只返回固定提示。
		return nil, errMailQuotaConnect
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("额度接口返回 HTTP %d", response.StatusCode)
	}
	var payload struct {
		Code *float64                   `json:"code"`
		Data map[string]json.RawMessage `json:"data"`
	}
	if json.NewDecoder(response.Body).Decode(&payload) != nil {
		return nil, errors.New("额度接口未返回有效 JSON")
	}
	if payload.Code == nil || *payload.Code != 0 {
		return nil, errors.New("额度接口返回失败状态，请检查 URL 和 API 密钥")
	}
	if payload.Data == nil {
		return nil, errors.New("额度接口缺少 data 数据")
	}
	values := [3]int64{}
	for index, field := range []string{"quota_left", "quota_total", "quota_used"} {
		var number float64
		if json.Unmarshal(payload.Data[field], &number) != nil || math.IsInf(number, 0) || math.IsNaN(number) || number < 0 || number != math.Trunc(number) {
			return nil, errors.New("额度接口缺少有效的总量、已用或剩余额度")
		}
		values[index] = int64(number)
	}
	return &MailQuota{Left: values[0], Total: values[1], Used: values[2]}, nil
}

// AlertService 每分钟检查一次账号池与邮箱额度，只在状态翻转时发飞书卡片。
type AlertService struct {
	accounts     *AccountService
	mail         *MailQuotaService
	config       *config.Config
	client       *http.Client
	now          func() time.Time
	emptySince   time.Time
	accountAlert bool
	quotaAlert   bool
}

func NewAlertService(accounts *AccountService, mail *MailQuotaService, cfg *config.Config) *AlertService {
	return &AlertService{accounts: accounts, mail: mail, config: cfg, client: &http.Client{Timeout: 10 * time.Second}, now: time.Now}
}

func (s *AlertService) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tick(ctx)
		}
	}
}

func (s *AlertService) tick(ctx context.Context) {
	settings := s.config.Alerts()
	if !settings.Enabled || settings.WebhookURL == "" {
		return
	}
	s.checkAccounts(ctx, settings)
	s.checkMailQuota(ctx, settings)
}

func alertStamp(value time.Time) string { return value.Local().Format("2006-01-02 15:04:05") }

func (s *AlertService) checkAccounts(ctx context.Context, settings config.AlertSettings) {
	stats, err := s.accounts.Summary(ctx)
	if err != nil {
		return
	}
	now := s.now()
	if active := stats["active"]; active > 0 {
		s.emptySince = time.Time{}
		if s.accountAlert {
			s.accountAlert = false
			s.send(ctx, settings, "chatgpt2api 恢复：已有可用账号", fmt.Sprintf("**正常账号：%d**\n- 恢复时间：%s", active, alertStamp(now)), "green")
		}
		return
	}
	if s.emptySince.IsZero() {
		s.emptySince = now
		return
	}
	if s.accountAlert || now.Sub(s.emptySince) < time.Duration(settings.AccountEmptyMinutes)*time.Minute {
		return
	}
	s.accountAlert = true
	content := fmt.Sprintf("**已连续 %d 分钟没有可用账号**\n- 账号总数：%d\n- 限流：%d｜异常：%d｜禁用：%d\n- 剩余图片额度：%d\n- 触发时间：%s",
		int(now.Sub(s.emptySince).Minutes()), stats["total"]+stats["quarantined"], stats["limited"], stats["abnormal"]+stats["quarantined"], stats["disabled"], stats["quota"], alertStamp(now))
	s.send(ctx, settings, "chatgpt2api 告警：没有可用账号", content, "red")
}

func (s *AlertService) checkMailQuota(ctx context.Context, settings config.AlertSettings) {
	status := s.mail.Get(ctx, false)
	if status.Quota == nil || status.Quota.Total <= 0 {
		// 未配置额度接口或读不到总量时不参与判定。
		return
	}
	quota := *status.Quota
	percent := float64(quota.Left) * 100 / float64(quota.Total)
	limit := float64(settings.MailQuotaPercent)
	now := s.now()
	if percent >= limit {
		if s.quotaAlert {
			s.quotaAlert = false
			s.send(ctx, settings, "chatgpt2api 恢复：邮箱额度已回升", fmt.Sprintf("**剩余额度：%d / %d（%.1f%%）**\n- 恢复时间：%s", quota.Left, quota.Total, percent, alertStamp(now)), "green")
		}
		return
	}
	if s.quotaAlert {
		return
	}
	s.quotaAlert = true
	content := fmt.Sprintf("**剩余额度：%d / %d（%.1f%%）**，低于 %.0f%%\n- 已用额度：%d\n- 触发时间：%s", quota.Left, quota.Total, percent, limit, quota.Used, alertStamp(now))
	s.send(ctx, settings, "chatgpt2api 告警：邮箱额度不足", content, "red")
}

// Test 发送一条测试卡片，返回飞书的拒绝原因。
func (s *AlertService) Test(ctx context.Context) error {
	settings := s.config.Alerts()
	if settings.WebhookURL == "" {
		return errors.New("请先填写飞书机器人地址")
	}
	return s.post(ctx, settings, "chatgpt2api 测试通知", fmt.Sprintf("飞书告警已连通\n- 发送时间：%s", alertStamp(s.now())), "blue")
}

func (s *AlertService) send(ctx context.Context, settings config.AlertSettings, title string, content string, template string) {
	if err := s.post(ctx, settings, title, content, template); err != nil {
		log.Printf("feishu notify failed: %v", err)
	}
}

// feishuSign 以「时间戳\n密钥」为 HMAC-SHA256 密钥对空串签名后 base64。
func feishuSign(timestamp string, secret string) string {
	mac := hmac.New(sha256.New, []byte(timestamp+"\n"+secret))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func (s *AlertService) post(ctx context.Context, settings config.AlertSettings, title string, content string, template string) error {
	payload := map[string]any{"msg_type": "interactive", "card": map[string]any{
		"header":   map[string]any{"template": template, "title": map[string]any{"tag": "plain_text", "content": title}},
		"elements": []any{map[string]any{"tag": "div", "text": map[string]any{"tag": "lark_md", "content": content}}},
	}}
	if settings.Secret != "" {
		timestamp := strconv.FormatInt(s.now().Unix(), 10)
		payload["timestamp"], payload["sign"] = timestamp, feishuSign(timestamp, settings.Secret)
	}
	body, _ := json.Marshal(payload)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, settings.WebhookURL, bytes.NewReader(body))
	if err != nil {
		return errors.New("飞书机器人地址无效")
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := s.client.Do(request)
	if err != nil {
		return errors.New("无法连接飞书机器人地址")
	}
	defer response.Body.Close()
	var result struct {
		Code       *int   `json:"code"`
		StatusCode *int   `json:"StatusCode"`
		Msg        string `json:"msg"`
	}
	json.NewDecoder(response.Body).Decode(&result)
	code := result.Code
	if code == nil {
		code = result.StatusCode
	}
	if code == nil || *code != 0 {
		message := result.Msg
		if len([]rune(message)) > 120 {
			message = string([]rune(message)[:120])
		}
		if message == "" {
			message = fmt.Sprintf("HTTP %d", response.StatusCode)
		}
		return fmt.Errorf("飞书拒绝了消息：%s", message)
	}
	return nil
}
