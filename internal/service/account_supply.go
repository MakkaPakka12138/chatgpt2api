package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
	"github.com/google/uuid"
)

// Demand 是图片任务对账号额度的需求。
type Demand struct {
	PendingImages    int
	ImageRate        float64
	ReferenceDigests []string
	// Groups 按业务任务分组的需求：每组有自己的参考图，按需补号逐组判断现有账号能否接上。
	Groups []DemandGroup
}

// DemandGroup 是一个业务任务（同一 demand_key）还需要的图片数和它的参考图。
type DemandGroup struct {
	Images  int
	Digests []string
}

const (
	orderSubmitting = "submitting"
	orderRunning    = "running"
	orderValidating = "validating"
	orderSuccess    = "success"
	orderFailed     = "failed"
	orderCancelled  = "cancelled"
)

func orderActive(status string) bool {
	return status == orderSubmitting || status == orderRunning || status == orderValidating
}

// AccountSupplyService 按需求向注册服务（C）申请托管注册，拉取凭证验证后入池。
// 本服务是补号策略的唯一决策方；请求号幂等，网络不确定时只查询或用同一请求号
// 重新提交，不会创建替代请求。
type AccountSupplyService struct {
	repo     *repository.Repository
	accounts *AccountService
	config   *config.Config
	demand   func() Demand
	client   *http.Client
	wake     chan struct{}
	mu       sync.Mutex
	failures int
	backoff  time.Time
	lastErr  string
	state    map[string]any
	now      func() time.Time
	// nextOrderAt 之前不建新号：相邻两次建号之间随机等待一段时间
	nextOrderAt time.Time
	// orderDelay 返回下一次建号前的等待时长，测试可替换
	orderDelay func(settings config.RegistrationSettings) time.Duration
	// textWaiters 是正在等待可用对话账号的请求数，用于对话按需补号
	textWaiters int
}

func NewAccountSupplyService(repo *repository.Repository, accounts *AccountService, cfg *config.Config) *AccountSupplyService {
	// 与注册服务直连，不使用系统代理环境变量
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &AccountSupplyService{repo: repo, accounts: accounts, config: cfg, demand: func() Demand { return Demand{} }, client: &http.Client{Transport: transport, Timeout: 15 * time.Second}, wake: make(chan struct{}, 1), state: map[string]any{}, now: time.Now, orderDelay: randomOrderDelay}
}

func unixOrZero(value time.Time) float64 {
	if value.IsZero() {
		return 0
	}
	return float64(value.Unix())
}

// randomOrderDelay 在设置的区间内随机取下一次建号前的等待时长。
func randomOrderDelay(settings config.RegistrationSettings) time.Duration {
	low, high := settings.OrderIntervalMinSeconds, settings.OrderIntervalMaxSeconds
	seconds := low
	if high > low {
		seconds += rand.IntN(high - low + 1)
	}
	return time.Duration(seconds) * time.Second
}

// TextWaitStarted 登记一个正在等待可用对话账号的请求，并唤醒补号；返回结束登记的函数。
func (s *AccountSupplyService) TextWaitStarted() func() {
	if s == nil {
		return func() {}
	}
	s.mu.Lock()
	s.textWaiters++
	s.mu.Unlock()
	s.Wake()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.textWaiters = max(0, s.textWaiters-1)
			s.mu.Unlock()
		})
	}
}

func (s *AccountSupplyService) textWaiting() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.textWaiters
}

// SetDemand 接入图片任务的需求快照。
func (s *AccountSupplyService) SetDemand(demand func() Demand) { s.demand = demand }

func (s *AccountSupplyService) Wake() {
	if s == nil {
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Status 返回补号状态与最近 20 条注册记录，不含服务密钥。
func (s *AccountSupplyService) Status(ctx context.Context) map[string]any {
	orders, _ := s.repo.RegistrationOrders(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	result := map[string]any{}
	for key, value := range s.state {
		result[key] = value
	}
	inflight := 0
	for _, order := range orders {
		if orderActive(order.Status) {
			inflight++
		}
	}
	if len(orders) > 20 {
		orders = orders[len(orders)-20:]
	}
	result["last_error"], result["backoff_until"], result["registration_inflight"], result["registrations"] = s.lastErr, 0.0, inflight, orders
	if !s.backoff.IsZero() {
		result["backoff_until"] = float64(s.backoff.Unix())
	}
	return result
}

func (s *AccountSupplyService) Run(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		if err := s.tick(ctx); err != nil && ctx.Err() == nil {
			s.mu.Lock()
			s.lastErr = redactDiagnostic(err.Error(), 500)
			s.mu.Unlock()
			log.Printf(`{"event":"account_supply_tick_failed"}`)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.wake:
		}
	}
}

type registrationResult struct {
	RequestID string         `json:"request_id"`
	Status    string         `json:"status"`
	RunID     any            `json:"run_id"`
	Error     any            `json:"error"`
	Account   map[string]any `json:"account"`
}

// request 调用注册服务：返回 nil 表示 429（稍后再试）。
func (s *AccountSupplyService) request(ctx context.Context, settings config.RegistrationSettings, order repository.RegistrationOrder, method string) (*registrationResult, error) {
	var body io.Reader
	target := order.BaseURL + "/api/integration/registrations/" + order.RequestID
	if method == http.MethodPost {
		payload := map[string]any{
			"request_id":         order.RequestID,
			"want_refresh_token": settings.WantRefreshToken,
			// 邮箱类型在创建订单时定下：一批补号里第一个用 icloud，其余用 outlook
			"mailbox_type": orderMailboxType(order),
		}
		data, _ := json.Marshal(payload)
		body, target = bytes.NewReader(data), order.BaseURL+"/api/integration/registrations"
	}
	request, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+settings.APIKey)
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := s.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode == http.StatusTooManyRequests:
		return nil, nil
	case response.StatusCode == http.StatusNotFound && method == http.MethodGet:
		// 网络结果不确定后用同一个请求号重新提交，绝不换新请求号
		if settings.Enabled {
			return s.request(ctx, settings, order, http.MethodPost)
		}
		return &registrationResult{RequestID: order.RequestID, Status: "not_submitted"}, nil
	case response.StatusCode >= 400:
		return nil, fmt.Errorf("注册服务返回 HTTP %d，请检查连接、邮箱来源及服务密钥", response.StatusCode)
	}
	var result registrationResult
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return nil, err
	}
	if result.RequestID != order.RequestID {
		return nil, errors.New("注册服务返回了不匹配的 request_id")
	}
	return &result, nil
}

func (s *AccountSupplyService) finish(order *repository.RegistrationOrder, message string) {
	order.UpdatedAt = float64(s.now().Unix())
	s.mu.Lock()
	defer s.mu.Unlock()
	if message != "" {
		order.Status, order.Error = orderFailed, redactDiagnostic(message, 500)
		s.failures++
		s.lastErr = order.Error
		return
	}
	order.Status, order.Error = orderSuccess, ""
	s.failures, s.lastErr = 0, ""
}

func (s *AccountSupplyService) reconcile(ctx context.Context, settings config.RegistrationSettings, order *repository.RegistrationOrder) error {
	method := http.MethodGet
	if order.Status == orderSubmitting && settings.Enabled {
		method = http.MethodPost
	}
	result, err := s.request(ctx, settings, *order, method)
	if err != nil || result == nil {
		return err
	}
	if result.Status == "not_submitted" {
		order.Status, order.UpdatedAt = orderCancelled, float64(s.now().Unix())
		return nil
	}
	order.Status, order.UpdatedAt = orderRunning, float64(s.now().Unix())
	if result.RunID != nil {
		order.RunID = fmt.Sprint(result.RunID)
	}
	switch result.Status {
	case "failed":
		message := "注册失败"
		if result.Error != nil {
			message = fmt.Sprint(result.Error)
		}
		s.finish(order, message)
	case "done":
		token, _ := result.Account["access_token"].(string)
		if token == "" {
			// POST 不返回凭证，下一次 GET 才拉取
			order.Status = orderValidating
			return nil
		}
		if _, err := s.accounts.AccountByRegistration(ctx, order.RequestID); errors.Is(err, repository.ErrNotFound) {
			requestID := order.RequestID
			refresh, _ := result.Account["refresh_token"].(string)
			idToken, _ := result.Account["id_token"].(string)
			if _, _, _, _, err := s.accounts.Add(ctx, []repository.Account{{AccessToken: token, RefreshToken: refresh, IDToken: idToken, RegistrationRequestID: &requestID}}); err != nil {
				return err
			}
		}
		account, err := s.accounts.AccountByRegistration(ctx, order.RequestID)
		imageReady := err == nil && account.QuarantinedAt == nil && account.Status == repository.StatusNormal && account.Quota > 0
		textReady := err == nil && TextQuotaState(account, s.now()) == TextQuotaReady
		requireImage := order.RequireImage || !order.RequireText
		if err == nil && (!requireImage || imageReady) && (!order.RequireText || textReady) {
			s.finish(order, "")
			return nil
		}
		// 新账号已被隔离就不可能再通过验证，直接结束订单，不再每轮重复刷新、重复隔离
		if err == nil && account.QuarantinedAt != nil {
			s.finish(order, "新账号入池验证时已失效，已移入异常列表")
			return nil
		}
		if err == nil && (account.Status != repository.StatusNormal || order.RequireText && !textReady) {
			s.accounts.Refresh(ctx, []string{account.AccessToken})
		}
		order.Status = orderValidating
		if s.now().Sub(time.Unix(int64(order.CreatedAt), 0)) >= time.Duration(settings.AccountWaitSeconds)*time.Second {
			kind := "生图"
			if order.RequireText {
				kind = "对话"
				if requireImage {
					kind = "图片及对话"
				}
			}
			s.finish(order, "新账号未通过"+kind+"额度验证")
		}
	}
	return nil
}

// mailboxTypeForPosition 决定新订单用哪种邮箱：没有其他注册在进行时的第一个订单用 icloud，
// 同批其余订单及已有注册进行中时新增的订单用 outlook。
func mailboxTypeForPosition(position int) string {
	if position == 0 {
		return "icloud"
	}
	return "outlook"
}

// orderMailboxType 返回订单的邮箱类型；升级前创建的旧订单没有记录时按补号来源推断：
// 巡检补号用 icloud，按需补号用 outlook。
func orderMailboxType(order repository.RegistrationOrder) string {
	if order.MailboxType != "" {
		return order.MailboxType
	}
	if order.Trigger == "patrol" {
		return "icloud"
	}
	return "outlook"
}

// orderTrigger 判断第 position 个订单填的是哪块缺口：
// 先满足巡检缺口（最低可用账号数/储备额度），超出部分才算按需补号；
// 只跑对话补号（TextEnabled）的订单按巡检补号处理。
func orderTrigger(position int, settings config.RegistrationSettings, textRequired, patrolRequired int) string {
	if settings.TextEnabled && textRequired > position {
		return "patrol"
	}
	if settings.PatrolEnabled && position < patrolRequired {
		return "patrol"
	}
	return "demand"
}

func (s *AccountSupplyService) tick(ctx context.Context) error {
	settings := s.config.Registration.Normalized()
	demand := s.demand()
	orders, err := s.repo.RegistrationOrders(ctx)
	if err != nil {
		return err
	}
	// 已被注册服务接受的请求即使暂停自动补号也继续对账入池
	for index := range orders {
		if !orderActive(orders[index].Status) {
			continue
		}
		if err := s.reconcile(ctx, settings, &orders[index]); err != nil {
			s.mu.Lock()
			s.lastErr = redactDiagnostic(err.Error(), 500, settings.APIKey)
			s.mu.Unlock()
		}
		s.repo.SaveRegistrationOrder(ctx, orders[index])
	}
	pool, err := s.accounts.ImageCapacitySnapshot(ctx, []string{"web"}, nil, demand.ReferenceDigests, settings.MinReadyQuota, true)
	if err != nil {
		return err
	}
	pending := 0
	for _, order := range orders {
		if orderActive(order.Status) {
			pending++
		}
	}
	textPool, err := s.accounts.TextCapacitySnapshot(ctx)
	if err != nil {
		return err
	}
	capacity := float64(settings.AccountCapacity)
	// 巡查补号：补足最低可用账号数及储备额度
	patrolRequired := max(max(0, settings.MinReadyAccounts-pool.ReadyAccounts), int(math.Ceil(float64(max(0, settings.MinReadyAccounts*settings.MinReadyQuota-pool.RemainingTotal))/capacity)))
	// 按需补号：逐个任务判断现有账号能否接上（出图额度、上传次数、参考图缓存），
	// 接不住的部分再按新号的出图额度和上传次数估算要建几个号
	demandRequired := int(math.Ceil(float64(max(0, demand.PendingImages-pool.RemainingTotal)) / capacity))
	shortfallImages := max(0, demand.PendingImages-pool.RemainingTotal)
	if len(demand.Groups) > 0 {
		supplyAccounts, err := s.accounts.ImageSupplyAccounts(ctx, demand.Groups)
		if err != nil {
			return err
		}
		plan := planImageAccounts(demand.Groups, supplyAccounts, settings.AccountCapacity, settings.AccountUploadCapacity)
		demandRequired, shortfallImages = plan.AccountsNeeded, plan.ShortfallImages
	}
	// 图片总额度储备跟随任一图片补号开关，空闲时也保持一定余量
	imageQuotaRequired := 0
	if settings.MinImageQuota > 0 {
		imageQuotaRequired = int(math.Ceil(float64(max(0, settings.MinImageQuota+1-pool.RemainingTotal)) / capacity))
	}
	imageRequired := 0
	if settings.PatrolEnabled {
		imageRequired = patrolRequired
	}
	if settings.DemandEnabled {
		imageRequired = max(imageRequired, demandRequired)
	}
	if settings.PatrolEnabled || settings.DemandEnabled {
		imageRequired = max(imageRequired, imageQuotaRequired)
	}
	// 对话补号：可用对话账号数与剩余对话总额度；额度未知的账号先等刷新确认，避免上游不报告额度时持续注册
	textAccountRequired := max(0, settings.MinTextAccounts-textPool.ReadyAccounts-textPool.UnknownAccounts)
	textQuotaRequired := 0
	if settings.MinTextQuota > 0 && (textPool.KnownAccounts > 0 || textPool.UnknownAccounts == 0) {
		textQuotaRequired = int(math.Ceil(float64(max(0, settings.MinTextQuota+1-textPool.RemainingTotal)) / float64(settings.TextAccountCapacity)))
	}
	textPatrolRequired := max(textAccountRequired, textQuotaRequired)
	// 对话按需补号：有请求在等可用对话账号（说明现有账号都接不了）时，按等待请求数补号，
	// 每号可承接 TextAccountCapacity 次对话；注册中的订单在下面从缺口里扣除，不会重复下单
	textWaiters := s.textWaiting()
	textDemandRequired := 0
	if textWaiters > 0 {
		textDemandRequired = int(math.Ceil(float64(textWaiters) / float64(settings.TextAccountCapacity)))
	}
	textRequired := max(textPatrolRequired, textDemandRequired)
	required := imageRequired
	if settings.TextEnabled {
		required = max(required, textRequired)
	}
	deficit := max(0, required-pending)
	probability := float64(settings.SuccessRatePercent) / 100
	steady := int(math.Ceil(demand.ImageRate * float64(settings.RegistrationSeconds) / (capacity * probability)))
	warmup := int(math.Ceil(float64(required*settings.RegistrationSeconds) / (probability * float64(settings.WarmupSeconds))))
	concurrency := min(settings.MaxConcurrency, required, max(steady, warmup))
	now := s.now()
	s.mu.Lock()
	if s.failures >= 3 {
		s.backoff = now.Add(time.Duration(settings.FailureBackoffSeconds) * time.Second)
		s.failures = 0
	}
	backingOff := now.Before(s.backoff)
	s.state = map[string]any{"enabled": settings.Enabled, "minimum": settings.MinReadyAccounts, "patrol_enabled": settings.PatrolEnabled, "demand_enabled": settings.DemandEnabled, "patrol_required": patrolRequired, "demand_required": demandRequired,
		"min_image_quota": settings.MinImageQuota, "image_quota_required": imageQuotaRequired,
		"text_enabled": settings.TextEnabled, "text_required": textRequired, "text_account_required": textAccountRequired, "text_quota_required": textQuotaRequired,
		"min_text_accounts": settings.MinTextAccounts, "min_text_quota": settings.MinTextQuota,
		"text_waiters": textWaiters, "text_demand_required": textDemandRequired, "demand_shortfall_images": shortfallImages,
		"account_upload_capacity": settings.AccountUploadCapacity, "next_order_at": unixOrZero(s.nextOrderAt),
		"ready_text_accounts": textPool.ReadyAccounts, "unknown_text_accounts": textPool.UnknownAccounts, "remaining_text_quota": textPool.RemainingTotal,
		"ready_accounts": pool.ReadyAccounts, "remaining_images": pool.RemainingTotal, "pending_images": demand.PendingImages, "registration_inflight": pending, "needed_accounts": deficit, "target_concurrency": concurrency, "updated_at": float64(now.Unix())}
	s.mu.Unlock()
	// 每次最多建一个号，建号后随机等待一段时间（默认 30–60 秒）再建下一个：
	// 新号存活时间短，集中建一批容易在用上之前就失效
	if settings.Enabled && settings.BaseURL != "" && settings.APIKey != "" && !backingOff && min(deficit, concurrency-pending) > 0 && !now.Before(s.nextOrderAt) {
		// 新订单按缺口归属决定入池验证要求：图片缺口内要求生图额度，对话缺口内要求对话额度
		position := pending
		order := repository.RegistrationOrder{RequestID: strings.ReplaceAll(uuid.NewString(), "-", ""), BaseURL: settings.BaseURL, Status: orderSubmitting, CreatedAt: float64(now.Unix()), UpdatedAt: float64(now.Unix()),
			RequireImage: imageRequired > position, RequireText: settings.TextEnabled && textRequired > position,
			Trigger: orderTrigger(position, settings, textPatrolRequired, patrolRequired), MailboxType: mailboxTypeForPosition(position)}
		if err := s.repo.SaveRegistrationOrder(ctx, order); err != nil {
			return err
		}
		s.mu.Lock()
		s.nextOrderAt = now.Add(s.orderDelay(settings))
		s.mu.Unlock()
	}
	// 只保留最近 100 条已结束记录；活跃请求超时后也不丢弃
	finished := []string{}
	for _, order := range orders {
		if !orderActive(order.Status) {
			finished = append(finished, order.RequestID)
		}
	}
	if len(finished) > 100 {
		return s.repo.DeleteRegistrationOrders(ctx, finished[:len(finished)-100])
	}
	return nil
}

// ErrRegistrationNotConfigured 表示还没保存注册服务地址或密钥。
var ErrRegistrationNotConfigured = errors.New("请先保存注册服务地址和服务密钥")

// CheckConnection 用已保存的地址和密钥检查注册服务，不触发注册。
func (s *AccountSupplyService) CheckConnection(ctx context.Context) (map[string]any, error) {
	settings := s.config.Registration.Normalized()
	if settings.BaseURL == "" || settings.APIKey == "" {
		return nil, ErrRegistrationNotConfigured
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, settings.BaseURL+"/api/integration/status", nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+settings.APIKey)
	response, err := s.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("连接注册服务失败：%s", redactDiagnostic(err.Error(), 200, settings.APIKey))
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("注册服务返回 HTTP %d", response.StatusCode)
	}
	result := map[string]any{}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return nil, err
	}
	return result, nil
}

// InflightRegistrations 返回仍在进行中的托管注册数。
func (s *AccountSupplyService) InflightRegistrations(ctx context.Context) int {
	orders, _ := s.repo.RegistrationOrders(ctx)
	count := 0
	for _, order := range orders {
		if orderActive(order.Status) {
			count++
		}
	}
	return count
}
