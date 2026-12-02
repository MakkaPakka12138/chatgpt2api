package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
	fhttp "github.com/bogdanfinn/fhttp"
	"github.com/google/uuid"
)

const (
	proxyPoolFailureThreshold = 3
	proxyPoolCooldownSeconds  = 300
	proxyPoolRetrySeconds     = 30
	proxyPoolRecoveryChecks   = 2
)

// ProxyRoute 是账号本次会话使用的代理路线。URL 为空表示使用统一代理。
type ProxyRoute struct {
	URL    string
	NodeID string
	Source string
	Name   string
}

// ProxyProbe 检测一个代理出口：查询出口 IP，并访问 ChatGPT CSRF 接口验证目标可达。
type ProxyProbe func(ctx context.Context, proxyURL string) ProbeResult

type ProbeResult struct {
	OK         bool
	ExitIP     string
	Category   string
	HTTPStatus int
	LatencyMS  int64
}

type proxyPoolEvent struct {
	Time     float64 `json:"time"`
	FromID   string  `json:"from_id"`
	ToID     string  `json:"to_id"`
	Accounts int64   `json:"accounts"`
	Reason   string  `json:"reason"`
}

// ProxyPoolService 管理可选代理池：持久化的账号绑定、健康检测、确认故障后的
// 整组迁移，以及同一出口 IP 的生图并发上限。默认关闭，关闭时不改变原有路由。
type ProxyPoolService struct {
	repo     *repository.Repository
	config   *config.Config
	probe    ProxyProbe
	now      func() time.Time
	mu       sync.Mutex
	loaded   bool
	nodes    []repository.ProxyNode
	bindings map[string]repository.ProxyBinding
	leases   map[string][]string
	checking map[string]bool
	suspects map[string]bool
	events   []proxyPoolEvent
	wake     chan struct{}
}

func NewProxyPoolService(repo *repository.Repository, cfg *config.Config, probe ProxyProbe) *ProxyPoolService {
	return &ProxyPoolService{repo: repo, config: cfg, probe: probe, now: time.Now, bindings: map[string]repository.ProxyBinding{}, leases: map[string][]string{}, checking: map[string]bool{}, suspects: map[string]bool{}, wake: make(chan struct{}, 1)}
}

func (s *ProxyPoolService) Enabled() bool { return s != nil && s.config.ProxyPool.Enabled }

func (s *ProxyPoolService) load(ctx context.Context) error {
	if s.loaded {
		return nil
	}
	nodes, err := s.repo.ProxyNodes(ctx)
	if err != nil {
		return err
	}
	bindings, err := s.repo.ProxyBindings(ctx)
	if err != nil {
		return err
	}
	s.nodes = nodes
	for _, binding := range bindings {
		s.bindings[binding.Email] = binding
	}
	s.loaded = true
	return nil
}

func (s *ProxyPoolService) node(id string) *repository.ProxyNode {
	for index := range s.nodes {
		if s.nodes[index].ID == id {
			return &s.nodes[index]
		}
	}
	return nil
}

func healthyNode(node *repository.ProxyNode) bool {
	return node != nil && node.Enabled && node.Status == "healthy"
}

// choose 选择绑定账号最少的健康节点；排除指定节点及同一故障出口 IP。
func (s *ProxyPoolService) choose(excluded string, excludedIP string) *repository.ProxyNode {
	counts := map[string]int{}
	for _, binding := range s.bindings {
		counts[binding.NodeID]++
	}
	var best *repository.ProxyNode
	for index := range s.nodes {
		node := &s.nodes[index]
		if !healthyNode(node) || node.ID == excluded || excludedIP != "" && node.ExitIP == excludedIP {
			continue
		}
		if best == nil || counts[node.ID] < counts[best.ID] || counts[node.ID] == counts[best.ID] && node.ID < best.ID {
			best = node
		}
	}
	return best
}

// migrate 把绑定在故障出口（含同一出口 IP 的其他入口）上的账号整组迁到同一个健康备用节点；
// 没有备用时回退统一代理，之后可重新自动分配。
func (s *ProxyPoolService) migrate(ctx context.Context, nodeID string, reason string) {
	failed := s.node(nodeID)
	bad := []string{nodeID}
	badIP := ""
	if failed != nil {
		badIP = failed.ExitIP
	}
	if badIP != "" {
		for index := range s.nodes {
			if s.nodes[index].ExitIP == badIP && s.nodes[index].ID != nodeID && !healthyNode(&s.nodes[index]) {
				bad = append(bad, s.nodes[index].ID)
			}
		}
	}
	target := s.choose(nodeID, badIP)
	targetID := ""
	if target != nil {
		targetID = target.ID
	}
	moved := int64(0)
	for email, binding := range s.bindings {
		for _, id := range bad {
			if binding.NodeID == id {
				binding.NodeID = targetID
				s.bindings[email] = binding
				moved++
				break
			}
		}
	}
	if moved == 0 {
		return
	}
	if _, err := s.repo.MoveProxyBindings(ctx, bad, targetID); err != nil {
		log.Printf("proxy pool migrate failed: %v", err)
	}
	s.events = append(s.events, proxyPoolEvent{Time: float64(s.now().Unix()), FromID: nodeID, ToID: targetID, Accounts: moved, Reason: reason})
	if len(s.events) > 50 {
		s.events = s.events[len(s.events)-50:]
	}
}

// Configure 开关代理池并设置检测间隔，写入 config.yaml。
func (s *ProxyPoolService) Configure(enabled bool, interval int) error {
	settings := config.ProxyPool{Enabled: enabled, CheckIntervalSeconds: interval}.Normalized()
	if _, err := s.config.Update(map[string]any{"proxy_pool": map[string]any{"enabled": settings.Enabled, "check_interval_seconds": settings.CheckIntervalSeconds}}); err != nil {
		return err
	}
	s.signal()
	return nil
}

type ProxyNodeInput struct {
	Name           string  `json:"name"`
	URL            *string `json:"url"`
	Enabled        *bool   `json:"enabled"`
	MaxConcurrency int     `json:"max_concurrency"`
}

// SaveNode 新增或修改节点；修改时 URL 留空表示保留原值。
func (s *ProxyPoolService) SaveNode(ctx context.Context, id string, input ProxyNodeInput) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(ctx); err != nil {
		return "", err
	}
	var node *repository.ProxyNode
	if id != "" {
		if node = s.node(id); node == nil {
			return "", errors.New("代理不存在")
		}
	}
	address := ""
	if node != nil {
		address = node.URL
	}
	if input.URL != nil && strings.TrimSpace(*input.URL) != "" {
		address = normalizeProxyURL(strings.TrimSpace(*input.URL))
	}
	parsed, err := url.Parse(address)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https" && parsed.Scheme != "socks5h") || parsed.Hostname() == "" || parsed.Port() == "" {
		return "", errors.New("请填写有效代理地址及端口")
	}
	name := strings.TrimSpace(input.Name)
	if name == "" {
		return "", errors.New("请填写代理名称")
	}
	if len([]rune(name)) > 80 {
		name = string([]rune(name)[:80])
	}
	for index := range s.nodes {
		if s.nodes[index].URL == address && (node == nil || s.nodes[index].ID != node.ID) {
			return "", errors.New("这个代理地址已经存在")
		}
	}
	enabled := input.Enabled == nil || *input.Enabled
	if node == nil {
		s.nodes = append(s.nodes, repository.ProxyNode{ID: strings.ReplaceAll(uuid.NewString(), "-", ""), Status: "unknown", CreatedAt: s.now().UTC().Format(time.RFC3339Nano)})
		node = &s.nodes[len(s.nodes)-1]
	} else if address != node.URL {
		node.Status, node.CheckedAt, node.NextCheckAt, node.ExitIP, node.Failures, node.Recoveries = "unknown", 0, 0, "", 0, 0
	}
	node.Name, node.URL, node.Enabled = name, address, enabled
	node.MaxConcurrency = min(20, max(1, input.MaxConcurrency))
	if input.MaxConcurrency == 0 {
		node.MaxConcurrency = 2
	}
	node.Revision++
	if !enabled && s.Enabled() {
		s.migrate(ctx, node.ID, "disabled")
	}
	if err := s.repo.SaveProxyNode(ctx, *node); err != nil {
		return "", err
	}
	s.signal()
	return node.ID, nil
}

func (s *ProxyPoolService) DeleteNode(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(ctx); err != nil {
		return err
	}
	node := s.node(id)
	if node == nil {
		return errors.New("代理不存在")
	}
	node.Enabled = false
	s.migrate(ctx, id, "deleted")
	for index := range s.nodes {
		if s.nodes[index].ID == id {
			s.nodes = append(s.nodes[:index], s.nodes[index+1:]...)
			break
		}
	}
	return s.repo.DeleteProxyNode(ctx, id)
}

// Assign 设置账号选择：auto（自动分配）、global（统一代理）、legacy（原有专属代理）或节点 ID。
func (s *ProxyPoolService) Assign(ctx context.Context, email string, choice string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(ctx); err != nil {
		return err
	}
	binding := repository.ProxyBinding{Email: email, Mode: choice}
	switch choice {
	case "auto", "global", "legacy":
	default:
		node := s.node(choice)
		if node == nil {
			return errors.New("代理不存在，请刷新列表")
		}
		if !healthyNode(node) {
			return errors.New("该代理尚未检测通过或已停用")
		}
		binding.Mode, binding.NodeID = "manual", choice
	}
	s.bindings[email] = binding
	return s.repo.SaveProxyBinding(ctx, binding)
}

// Drop 删除账号时清除绑定和占用。
func (s *ProxyPoolService) Drop(ctx context.Context, emails []string) {
	if s == nil || len(emails) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.load(ctx) != nil {
		return
	}
	for _, email := range emails {
		delete(s.bindings, email)
		delete(s.leases, email)
	}
	s.repo.DeleteProxyBindings(ctx, emails)
}

// Route 返回账号当前路线；nil 表示代理池不接管（保持原有专属代理或统一代理优先级）。
func (s *ProxyPoolService) Route(ctx context.Context, account repository.Account) *ProxyRoute {
	if !s.Enabled() || account.Email == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.load(ctx) != nil {
		return nil
	}
	return s.routeLocked(ctx, account)
}

func (s *ProxyPoolService) routeLocked(ctx context.Context, account repository.Account) *ProxyRoute {
	email := *account.Email
	binding, ok := s.bindings[email]
	if !ok {
		if account.Proxy != "" {
			return nil
		}
		binding = repository.ProxyBinding{Email: email, Mode: "auto"}
	}
	switch binding.Mode {
	case "legacy":
		return nil
	case "global":
		return &ProxyRoute{Source: "global", Name: "统一代理"}
	}
	node := s.node(binding.NodeID)
	if !healthyNode(node) {
		node = s.choose("", "")
		next := binding
		next.NodeID = ""
		if node != nil {
			next.NodeID = node.ID
		}
		if current, exists := s.bindings[email]; !exists || current != next {
			s.bindings[email] = next
			s.repo.SaveProxyBinding(ctx, next)
		}
	}
	if node == nil {
		return &ProxyRoute{Source: "global", Name: "统一代理（池内暂无可用代理）"}
	}
	return &ProxyRoute{URL: node.URL, NodeID: node.ID, Source: "pool", Name: node.Name}
}

// Describe 返回号池列表展示的代理信息，不含凭据。
func (s *ProxyPoolService) Describe(ctx context.Context, account repository.Account) map[string]any {
	route := s.Route(ctx, account)
	result := map[string]any{"pool_enabled": s.Enabled(), "node_id": "", "assigned_id": "", "assigned_name": "", "exit_ip": "", "status": "fallback"}
	if s == nil || account.Email == nil {
		result["choice"], result["name"] = "legacy", "专属代理"
		return result
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	binding, ok := s.bindings[*account.Email]
	choice := binding.Mode
	if binding.Mode == "manual" {
		choice = binding.NodeID
	}
	if !ok || choice == "" {
		choice = "auto"
		if account.Proxy != "" {
			choice = "legacy"
		}
	}
	result["choice"] = choice
	if assigned := s.node(binding.NodeID); assigned != nil {
		result["assigned_id"], result["assigned_name"] = assigned.ID, assigned.Name
	}
	switch {
	case route != nil:
		result["name"] = route.Name
		if node := s.node(route.NodeID); node != nil {
			result["node_id"], result["exit_ip"], result["status"] = node.ID, node.ExitIP, node.Status
		}
	case account.Proxy != "":
		result["name"] = "专属代理"
	default:
		result["name"] = "统一代理"
	}
	return result
}

func (s *ProxyPoolService) bucket(nodeID string) string {
	if node := s.node(nodeID); node != nil && node.ExitIP != "" {
		return node.ExitIP
	}
	return nodeID
}

// Reserve 占用账号当前池内节点的一个生图并发槽位；同一出口 IP 的节点共享最小上限。
// 不走代理池的账号总是成功。
func (s *ProxyPoolService) Reserve(ctx context.Context, account repository.Account) bool {
	if !s.Enabled() || account.Email == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.load(ctx) != nil {
		return true
	}
	route := s.routeLocked(ctx, account)
	if route == nil || route.NodeID == "" {
		return true
	}
	bucket := s.bucket(route.NodeID)
	count := 0
	for _, leases := range s.leases {
		for _, id := range leases {
			if s.bucket(id) == bucket {
				count++
			}
		}
	}
	limit := 0
	for index := range s.nodes {
		if s.bucket(s.nodes[index].ID) == bucket && (limit == 0 || s.nodes[index].MaxConcurrency < limit) {
			limit = s.nodes[index].MaxConcurrency
		}
	}
	if limit > 0 && count >= limit {
		return false
	}
	email := *account.Email
	s.leases[email] = append(s.leases[email], route.NodeID)
	return true
}

func (s *ProxyPoolService) Release(email string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if leases := s.leases[email]; len(leases) > 1 {
		s.leases[email] = leases[1:]
	} else {
		delete(s.leases, email)
	}
}

// Suspect 实际请求出现连接错误时安排提前检测；单次错误不会直接迁移账号。
func (s *ProxyPoolService) Suspect(proxyURL string) {
	if !s.Enabled() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for index := range s.nodes {
		node := &s.nodes[index]
		if node.URL == proxyURL && !s.suspects[node.ID] && float64(s.now().Unix())-node.CheckedAt >= proxyPoolRetrySeconds {
			s.suspects[node.ID] = true
			node.NextCheckAt = 0
			s.signal()
		}
	}
}

// Check 立即检测一个节点：连续 3 次确认异常后进入冷却并迁移绑定账号，
// 冷却后连续 2 次通过才恢复；上游 500 不单独判定代理故障。
func (s *ProxyPoolService) Check(ctx context.Context, id string) error {
	s.mu.Lock()
	if err := s.load(ctx); err != nil {
		s.mu.Unlock()
		return err
	}
	node := s.node(id)
	if node == nil {
		s.mu.Unlock()
		return errors.New("代理不存在")
	}
	if s.checking[id] {
		s.mu.Unlock()
		return nil
	}
	s.checking[id] = true
	snapshot := *node
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.checking, id)
		s.mu.Unlock()
	}()
	result := s.probe(ctx, snapshot.URL)
	s.mu.Lock()
	defer s.mu.Unlock()
	node = s.node(id)
	if node == nil || node.Revision != snapshot.Revision {
		return nil
	}
	now := float64(s.now().Unix())
	node.CheckedAt, node.LatencyMS, node.Category, node.HTTPStatus = now, result.LatencyMS, result.Category, result.HTTPStatus
	if result.ExitIP != "" {
		node.ExitIP = result.ExitIP
	}
	switch {
	case result.OK:
		node.Failures = 0
		node.Recoveries++
		if node.Status != "cooldown" || node.Recoveries >= proxyPoolRecoveryChecks {
			node.Status = "healthy"
		}
	case result.Category == "upstream_error":
		node.Failures, node.Recoveries = 0, 0
	default:
		node.Recoveries = 0
		node.Failures++
		if node.Failures >= proxyPoolFailureThreshold {
			node.Status = "cooldown"
			if s.Enabled() {
				s.migrate(ctx, id, result.Category)
			}
		}
	}
	interval := float64(s.config.ProxyPool.Normalized().CheckIntervalSeconds)
	if node.Status == "cooldown" {
		interval = proxyPoolCooldownSeconds
	} else if node.Failures > 0 {
		interval = proxyPoolRetrySeconds
	}
	node.NextCheckAt = now + interval
	delete(s.suspects, id)
	return s.repo.SaveProxyNode(ctx, *node)
}

// Public 返回管理页数据：节点地址去掉凭据，附带绑定账号数和在途数。
func (s *ProxyPoolService) Public(ctx context.Context) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(ctx); err != nil {
		return nil, err
	}
	settings := s.config.ProxyPool.Normalized()
	counts := map[string]int{}
	for _, binding := range s.bindings {
		counts[binding.NodeID]++
	}
	items := make([]map[string]any, 0, len(s.nodes))
	for _, node := range s.nodes {
		inflight := 0
		for _, leases := range s.leases {
			for _, id := range leases {
				if id == node.ID {
					inflight++
				}
			}
		}
		data, _ := json.Marshal(node)
		item := map[string]any{}
		json.Unmarshal(data, &item)
		item["address"], item["has_credentials"], item["bound_accounts"], item["inflight"] = maskedProxyURL(node.URL), strings.Contains(node.URL, "@"), counts[node.ID], inflight
		items = append(items, item)
	}
	events := append([]proxyPoolEvent{}, s.events...)
	return map[string]any{"enabled": settings.Enabled, "check_interval_seconds": settings.CheckIntervalSeconds, "failure_threshold": proxyPoolFailureThreshold, "cooldown_seconds": proxyPoolCooldownSeconds, "events": events, "items": items}, nil
}

// AssignAll 开启后为没有专属代理的账号建立绑定，方便列表直接显示分配结果。
func (s *ProxyPoolService) AssignAll(ctx context.Context, accounts []repository.Account) {
	for _, account := range accounts {
		s.Route(ctx, account)
	}
}

func (s *ProxyPoolService) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run 每 5 秒（或被唤醒时）检测到期的启用节点。
func (s *ProxyPoolService) Run(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if s.Enabled() {
			s.mu.Lock()
			due := []string{}
			if s.load(ctx) == nil {
				now := float64(s.now().Unix())
				for _, node := range s.nodes {
					if node.Enabled && node.NextCheckAt <= now {
						due = append(due, node.ID)
					}
				}
			}
			s.mu.Unlock()
			for _, id := range due {
				if ctx.Err() != nil {
					return
				}
				if err := s.Check(ctx, id); err != nil {
					log.Printf("proxy pool check failed: %v", err)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.wake:
		}
	}
}

func maskedProxyURL(value string) string {
	parsed, err := url.Parse(value)
	if err != nil {
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host
}

// ProbeProxy 是默认检测：出口 IP 查询失败不判定代理坏了；403/429 标记目标访问受阻。
func (s *ProxyService) ProbeProxy(ctx context.Context, proxyURL string) (result ProbeResult) {
	started := time.Now()
	result = ProbeResult{Category: "network_error"}
	defer func() { result.LatencyMS = time.Since(started).Milliseconds() }()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	lookup, err := s.TLSClient(proxyURL, false, 10)
	if err != nil {
		return result
	}
	client, err := s.TLSClient(proxyURL, false, 15)
	if err != nil {
		return result
	}
	if request, err := fhttp.NewRequestWithContext(ctx, fhttp.MethodGet, "https://api.ipify.org?format=json", nil); err == nil {
		if response, err := lookup.Do(request); err == nil {
			var payload struct {
				IP string `json:"ip"`
			}
			if response.StatusCode == 200 && json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&payload) == nil && net.ParseIP(payload.IP) != nil {
				result.ExitIP = net.ParseIP(payload.IP).String()
			}
			response.Body.Close()
		}
	}
	request, err := fhttp.NewRequestWithContext(ctx, fhttp.MethodGet, "https://chatgpt.com/api/auth/csrf", nil)
	if err != nil {
		return result
	}
	response, err := client.Do(request)
	if err != nil {
		return result
	}
	defer response.Body.Close()
	result.HTTPStatus = response.StatusCode
	var payload map[string]any
	switch {
	case response.StatusCode == 200 && json.NewDecoder(io.LimitReader(response.Body, 65536)).Decode(&payload) == nil && payload["csrfToken"] != nil && payload["csrfToken"] != "":
		result.OK, result.Category = true, "ok"
	case response.StatusCode == 403 || response.StatusCode == 429:
		result.Category = "target_blocked"
	case response.StatusCode >= 500:
		result.Category = "upstream_error"
	default:
		result.Category = "unexpected_response"
	}
	return result
}

// sortedEmails 是辅助：稳定输出便于测试。
func sortedEmails(values map[string]bool) []string {
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}
