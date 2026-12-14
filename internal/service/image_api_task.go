package service

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
)

const (
	taskQueued  = "queued"
	taskRunning = "running"
	taskSuccess = "success"
	taskError   = "error"
)

// ErrTaskNotFound 表示调用方没有这个任务。
var ErrTaskNotFound = errors.New("task not found")

// ImageAPITaskInput 是一次异步生图任务的输入。
type ImageAPITaskInput struct {
	ClientTaskID    string
	Mode            string // generate / edit
	BusinessTaskID  string
	DemandKey       string
	RemainingImages int
	Request         ImageRequest
}

type storedImage struct {
	Data string `json:"data"`
	Name string `json:"name"`
	MIME string `json:"mime"`
}

type storedTaskInput struct {
	Prompt  string        `json:"prompt"`
	Model   string        `json:"model"`
	N       int           `json:"n"`
	Size    string        `json:"size"`
	Quality string        `json:"quality"`
	BaseURL string        `json:"base_url"`
	Images  []storedImage `json:"images"`
	Masks   []storedImage `json:"mask"`
}

type completedImages struct {
	at    time.Time
	count int
}

// ImageAPITaskService 实现与原 Python 版兼容的 /api/image-tasks：调用方用稳定的
// client_task_id 提交 1–4 张图片，任务先排队，按账号容量和生成并发调度；缺号时
// 进入 waiting_account 并唤醒补号；输入持久保存，重启后恢复尚未开始的任务，已开始的
// 任务标记 execution_interrupted 而不盲目重复生成。
type ImageAPITaskService struct {
	repo      *repository.Repository
	ai        *AIService
	accounts  *AccountService
	logs      *LogService
	config    *config.Config
	inputDir  string
	mu        sync.Mutex
	tasks     map[string]map[string]any
	active    map[string]bool
	completed []completedImages
	wake      chan struct{}
	supply    *AccountSupplyService
	now       func() time.Time
	// images 默认是 ai.Images，测试里替换为假上游
	images func(context.Context, ImageRequest, *CallLog) ([]ImageResult, error)
}

func NewImageAPITaskService(repo *repository.Repository, ai *AIService, accounts *AccountService, logs *LogService, cfg *config.Config) *ImageAPITaskService {
	return &ImageAPITaskService{repo: repo, ai: ai, accounts: accounts, logs: logs, config: cfg, inputDir: filepath.Join("data", "image_task_inputs"), tasks: map[string]map[string]any{}, active: map[string]bool{}, wake: make(chan struct{}, 1), now: time.Now, images: ai.Images}
}

// SetSupply 接入补号服务：任务排队或结束时唤醒它重新计算缺口。
func (s *ImageAPITaskService) SetSupply(supply *AccountSupplyService) { s.supply = supply }

func taskOwner(identity Identity) string {
	if identity.ID == "" {
		return "anonymous"
	}
	return identity.ID
}

func taskKey(owner string, taskID string) string { return owner + ":" + taskID }

func recordString(record map[string]any, key string) string {
	value, _ := record[key].(string)
	return value
}

func recordFloat(record map[string]any, key string) float64 {
	switch value := record[key].(type) {
	case float64:
		return value
	case int:
		return float64(value)
	case int64:
		return float64(value)
	}
	return 0
}

func recordInt(record map[string]any, key string, fallback int) int {
	if _, ok := record[key]; !ok {
		return fallback
	}
	return int(recordFloat(record, key))
}

func (s *ImageAPITaskService) stamp() string { return s.now().UTC().Format(time.RFC3339Nano) }

// Load 读取持久任务并恢复未完成的任务。
func (s *ImageAPITaskService) Load(ctx context.Context) error {
	items, err := s.repo.ImageAPITasks(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range items {
		record := item.Record
		if record == nil {
			continue
		}
		s.tasks[item.Key] = record
		status := recordString(record, "status")
		if status != taskQueued && status != taskRunning {
			continue
		}
		if _, err := os.Stat(s.inputPath(item.Key)); status == taskQueued && err == nil {
			record["phase"] = "queued_generation"
		} else {
			maps.Copy(record, map[string]any{"status": taskError, "phase": "error", "forecast_images": 0, "error_code": "execution_interrupted", "error": "服务已重启，已开始的生图任务状态不确定，未自动重复生成"})
		}
		record["updated_at"] = s.stamp()
		s.saveLocked(ctx, item.Key)
	}
	s.cleanupLocked(ctx)
	return nil
}

func (s *ImageAPITaskService) saveLocked(ctx context.Context, key string) {
	record := s.tasks[key]
	if record == nil {
		return
	}
	snapshot := maps.Clone(record)
	if err := s.repo.SaveImageAPITask(context.WithoutCancel(ctx), repository.ImageAPITask{Key: key, OwnerID: recordString(snapshot, "owner_id"), Status: recordString(snapshot, "status"), UpdatedAt: recordString(snapshot, "updated_at"), Record: snapshot}); err != nil {
		log.Printf(`{"event":"image_api_task_save_failed","error":%q}`, err.Error())
	}
}

func (s *ImageAPITaskService) updateLocked(key string, values map[string]any) {
	record := s.tasks[key]
	if record == nil {
		return
	}
	maps.Copy(record, values)
	record["updated_at"] = s.stamp()
	record["updated_ts"] = float64(s.now().UnixNano()) / 1e9
	s.saveLocked(context.Background(), key)
}

func (s *ImageAPITaskService) update(key string, values map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updateLocked(key, values)
}

// cleanupLocked 删除超过图片保留天数的已结束任务。
func (s *ImageAPITaskService) cleanupLocked(ctx context.Context) {
	days := max(1, s.config.Image.RetentionDays)
	cutoff := s.now().Add(-time.Duration(days) * 24 * time.Hour)
	removed := []string{}
	for key, record := range s.tasks {
		status := recordString(record, "status")
		updated, ok := parseServerTime(recordString(record, "updated_at"))
		if (status == taskSuccess || status == taskError) && (!ok || updated.Before(cutoff)) {
			delete(s.tasks, key)
			os.Remove(s.inputPath(key))
			removed = append(removed, key)
		}
	}
	s.repo.DeleteImageAPITasks(context.WithoutCancel(ctx), removed)
}

func (s *ImageAPITaskService) inputPath(key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(s.inputDir, hex.EncodeToString(sum[:])+".json")
}

func encodeStoredImages(data [][]byte, names []string, mimes []string) []storedImage {
	result := make([]storedImage, 0, len(data))
	for index, item := range data {
		result = append(result, storedImage{Data: base64.StdEncoding.EncodeToString(item), Name: imageValue(names, index, "image.png"), MIME: imageValue(mimes, index, "image/png")})
	}
	return result
}

func decodeStoredImages(items []storedImage) ([][]byte, []string, []string, error) {
	data, names, mimes := [][]byte{}, []string{}, []string{}
	for _, item := range items {
		decoded, err := base64.StdEncoding.DecodeString(item.Data)
		if err != nil {
			return nil, nil, nil, err
		}
		data, names, mimes = append(data, decoded), append(names, item.Name), append(mimes, item.MIME)
	}
	return data, names, mimes, nil
}

// PublicTask 返回调用方看到的任务字段。
func PublicTask(record map[string]any, now time.Time) map[string]any {
	item := map[string]any{}
	for _, key := range []string{"id", "status", "mode", "model", "size", "quality", "created_at", "updated_at"} {
		item[key] = record[key]
	}
	item["n"] = recordInt(record, "n", 1)
	item["phase"] = record["phase"]
	if recordString(record, "phase") == "" {
		item["phase"] = record["status"]
	}
	item["business_task_id"] = recordString(record, "business_task_id")
	for _, key := range []string{"conversation_id", "data", "usage", "error", "error_code", "progress", "duration_ms", "partial"} {
		if value, ok := record[key]; ok && value != nil && value != "" {
			item[key] = value
		}
	}
	status := recordString(record, "status")
	base := 0.0
	if status == taskRunning {
		base = recordFloat(record, "started_ts")
	} else if status == taskQueued {
		base = recordFloat(record, "created_ts")
	}
	if base > 0 {
		item["elapsed_secs"] = float64(int((float64(now.UnixNano())/1e9-base)*10)) / 10
	}
	return item
}

// Submit 幂等提交：相同 client_task_id 返回已有任务，输入不同则拒绝。
func (s *ImageAPITaskService) Submit(ctx context.Context, identity Identity, input ImageAPITaskInput) (map[string]any, error) {
	taskID := strings.TrimSpace(input.ClientTaskID)
	if taskID == "" {
		return nil, errors.New("client_task_id is required")
	}
	if len(taskID) > 200 {
		return nil, errors.New("client_task_id is too long")
	}
	request := input.Request
	if request.Count == 0 {
		request.Count = 1
	}
	if request.Count < 1 || request.Count > 4 {
		return nil, errors.New("n must be between 1 and 4")
	}
	if strings.TrimSpace(request.Prompt) == "" {
		return nil, errors.New("prompt is required")
	}
	if request.Model == "" {
		request.Model = "gpt-image-2"
	}
	if request.Quality == "" {
		request.Quality = "auto"
	}
	mode := "generate"
	if input.Mode == "edit" {
		mode = "edit"
	}
	stored := storedTaskInput{Prompt: request.Prompt, Model: request.Model, N: request.Count, Size: request.Size, Quality: request.Quality, BaseURL: request.BaseURL, Images: encodeStoredImages(request.Images, request.ImageNames, request.ImageMIMEs), Masks: encodeStoredImages(request.Masks, request.MaskNames, request.MaskMIMEs)}
	fingerprintData, _ := json.Marshal(map[string]any{"mode": mode, "prompt": stored.Prompt, "model": stored.Model, "n": stored.N, "size": stored.Size, "quality": stored.Quality, "images": stored.Images, "mask": stored.Masks, "business_task_id": input.BusinessTaskID, "demand_key": input.DemandKey})
	sum := sha256.Sum256(fingerprintData)
	fingerprint := hex.EncodeToString(sum[:])
	owner := taskOwner(identity)
	key := taskKey(owner, taskID)
	s.mu.Lock()
	if record, ok := s.tasks[key]; ok {
		defer s.mu.Unlock()
		if existing := recordString(record, "fingerprint"); existing != "" && existing != fingerprint {
			return nil, errors.New("client_task_id already exists with different input")
		}
		return PublicTask(record, s.now()), nil
	}
	if err := os.MkdirAll(s.inputDir, 0700); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	data, _ := json.Marshal(stored)
	temporary := s.inputPath(key) + ".tmp"
	if err := os.WriteFile(temporary, data, 0600); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if err := os.Rename(temporary, s.inputPath(key)); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	digests := []string{}
	for _, image := range request.Images {
		digests = append(digests, ReferenceDigest(image))
	}
	demandKey := strings.TrimSpace(input.DemandKey)
	if demandKey == "" {
		demandKey = taskID
	}
	now := s.now()
	nowTS := float64(now.UnixNano()) / 1e9
	record := map[string]any{
		"id": taskID, "owner_id": owner, "status": taskQueued, "phase": "queued_generation", "n": request.Count,
		"business_task_id": strings.TrimSpace(input.BusinessTaskID), "demand_key": demandKey,
		"forecast_images": max(0, min(10000, input.RemainingImages)-request.Count), "forecast_until": nowTS + 300,
		"fingerprint": fingerprint, "identity": map[string]any{"id": identity.ID, "name": identity.Name, "role": identity.Role, "plans": identity.Plans, "routes": identity.Routes},
		"reference_digests": digests, "mode": mode, "model": request.Model, "size": request.Size, "quality": request.Quality,
		"created_at": s.stamp(), "updated_at": s.stamp(), "created_ts": nowTS,
	}
	s.tasks[key] = record
	s.saveLocked(ctx, key)
	public := PublicTask(record, now)
	s.mu.Unlock()
	s.signal()
	s.supply.Wake()
	return public, nil
}

// List 按 ids 返回调用方自己的任务；不带 ids 时返回该调用方全部任务。
func (s *ImageAPITaskService) List(ctx context.Context, identity Identity, ids []string) map[string]any {
	owner := taskOwner(identity)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupLocked(ctx)
	items, missing := []map[string]any{}, []string{}
	now := s.now()
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if record, ok := s.tasks[taskKey(owner, id)]; ok {
			items = append(items, PublicTask(record, now))
		} else {
			missing = append(missing, id)
		}
	}
	if len(ids) == 0 {
		for _, record := range s.tasks {
			if recordString(record, "owner_id") == owner {
				items = append(items, PublicTask(record, now))
			}
		}
		sort.Slice(items, func(i, j int) bool { return items[i]["updated_at"].(string) > items[j]["updated_at"].(string) })
	}
	return map[string]any{"items": items, "missing_ids": missing}
}

// Cancel 取消任务：排队中立即结束；已开始的上游生成先完成，避免调用方切换渠道后重复生成。
// 上游已出的图片额度已经消耗，仍按成功返回；一张都没出才进入错误终态。
func (s *ImageAPITaskService) Cancel(identity Identity, taskID string) (map[string]any, error) {
	key := taskKey(taskOwner(identity), strings.TrimSpace(taskID))
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.tasks[key]
	if !ok {
		return nil, ErrTaskNotFound
	}
	status := recordString(record, "status")
	if status != taskSuccess && status != taskError {
		if s.active[key] {
			s.updateLocked(key, map[string]any{"cancel_requested": true, "phase": "cancelling", "forecast_images": 0})
		} else {
			s.updateLocked(key, map[string]any{"status": taskError, "phase": "error", "error": "任务已取消", "error_code": "cancelled", "forecast_images": 0})
		}
	}
	return PublicTask(record, s.now()), nil
}

// ResumePoll 对生图超时但已有会话号的任务继续等待 extra 秒。
func (s *ImageAPITaskService) ResumePoll(identity Identity, taskID string, extra time.Duration) (map[string]any, error) {
	key := taskKey(taskOwner(identity), strings.TrimSpace(taskID))
	s.mu.Lock()
	record, ok := s.tasks[key]
	if !ok {
		s.mu.Unlock()
		return nil, ErrTaskNotFound
	}
	switch {
	case recordString(record, "status") != taskError:
		s.mu.Unlock()
		return nil, errors.New("task is not in error state")
	case !strings.Contains(recordString(record, "error"), "超时"):
		s.mu.Unlock()
		return nil, errors.New("task error is not a timeout error")
	case recordString(record, "conversation_id") == "" || recordString(record, "account_email") == "":
		s.mu.Unlock()
		return nil, errors.New("task has no conversation_id")
	}
	s.updateLocked(key, map[string]any{"status": taskRunning, "phase": "generating", "error": "", "started_ts": float64(s.now().UnixNano()) / 1e9})
	public := PublicTask(record, s.now())
	email, conversationID := recordString(record, "account_email"), recordString(record, "conversation_id")
	s.mu.Unlock()
	go func() {
		started := time.Now()
		input, err := s.readInput(key)
		baseURL, prompt := "", ""
		if err == nil {
			baseURL, prompt = input.BaseURL, input.Prompt
		}
		result, err := s.ai.ResumeImage(context.Background(), email, conversationID, extra, baseURL, prompt)
		duration := time.Since(started).Milliseconds()
		if err != nil {
			s.update(key, map[string]any{"status": taskError, "phase": "error", "error": err.Error(), "data": []any{}, "duration_ms": duration})
			return
		}
		s.update(key, map[string]any{"status": taskSuccess, "phase": "success", "error": "", "error_code": "", "data": []map[string]any{{"url": result.URL, "revised_prompt": result.RevisedPrompt}}, "duration_ms": duration})
	}()
	return public, nil
}

func (s *ImageAPITaskService) readInput(key string) (storedTaskInput, error) {
	var input storedTaskInput
	data, err := os.ReadFile(s.inputPath(key))
	if err == nil {
		err = json.Unmarshal(data, &input)
	}
	return input, err
}

// DemandSnapshot 返回补号用的需求：未完成任务的图片数加 5 分钟内有效的后续预测，
// 近 5 分钟出图速率，以及一个正在排队任务的参考图摘要。
func (s *ImageAPITaskService) DemandSnapshot() Demand {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	nowTS := float64(now.UnixNano()) / 1e9
	latest := map[string]map[string]any{}
	groups := map[string]*DemandGroup{}
	pending := 0
	var references []string
	for _, record := range s.tasks {
		status := recordString(record, "status")
		demandKey := recordString(record, "owner_id") + ":" + recordString(record, "demand_key")
		if status == taskQueued || status == taskRunning {
			count := recordInt(record, "n", 1)
			pending += count
			group := groups[demandKey]
			if group == nil {
				group = &DemandGroup{}
				groups[demandKey] = group
			}
			group.Images += count
			if digests := recordDigestList(record); len(digests) > 0 {
				group.Digests = digests
				if references == nil {
					references = digests
				}
			}
		}
		if current, ok := latest[demandKey]; !ok || recordFloat(record, "created_ts") > recordFloat(current, "created_ts") {
			latest[demandKey] = record
		}
	}
	forecast := 0
	for demandKey, record := range latest {
		if recordFloat(record, "forecast_until") > nowTS {
			images := recordInt(record, "forecast_images", 0)
			forecast += images
			if images > 0 {
				group := groups[demandKey]
				if group == nil {
					group = &DemandGroup{Digests: recordDigestList(record)}
					groups[demandKey] = group
				}
				group.Images += images
			}
		}
	}
	demandGroups := make([]DemandGroup, 0, len(groups))
	for _, group := range groups {
		demandGroups = append(demandGroups, *group)
	}
	// 需求大的任务先分配现有账号，结果与 map 遍历顺序无关
	sort.Slice(demandGroups, func(i, j int) bool {
		if demandGroups[i].Images != demandGroups[j].Images {
			return demandGroups[i].Images > demandGroups[j].Images
		}
		return strings.Join(demandGroups[i].Digests, ",") < strings.Join(demandGroups[j].Digests, ",")
	})
	recent := s.completed[:0]
	total := 0
	for _, item := range s.completed {
		if now.Sub(item.at) < 5*time.Minute {
			recent = append(recent, item)
			total += item.count
		}
	}
	s.completed = recent
	return Demand{PendingImages: pending + forecast, ImageRate: float64(total) / 300, ReferenceDigests: references, Groups: demandGroups}
}

// recordDigestList 读取任务记录里的参考图摘要（内存中为 []string，重启恢复后为 []any）。
func recordDigestList(record map[string]any) []string {
	switch digests := record["reference_digests"].(type) {
	case []string:
		return digests
	case []any:
		result := make([]string, 0, len(digests))
		for _, digest := range digests {
			if text, ok := digest.(string); ok {
				result = append(result, text)
			}
		}
		return result
	}
	return nil
}

func (s *ImageAPITaskService) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func identityFromRecord(record map[string]any) Identity {
	identity := Identity{ID: recordString(record, "owner_id")}
	raw, _ := record["identity"].(map[string]any)
	if raw == nil {
		return identity
	}
	identity.ID, _ = raw["id"].(string)
	identity.Name, _ = raw["name"].(string)
	identity.Role, _ = raw["role"].(string)
	for _, key := range []string{"plans", "routes"} {
		values := []string{}
		switch list := raw[key].(type) {
		case []any:
			for _, value := range list {
				if text, ok := value.(string); ok {
					values = append(values, text)
				}
			}
		case []string:
			values = list
		}
		if key == "plans" {
			identity.Plans = values
		} else {
			identity.Routes = values
		}
	}
	return identity
}

func recordDigests(record map[string]any) []string {
	switch list := record["reference_digests"].(type) {
	case []string:
		return list
	case []any:
		result := []string{}
		for _, value := range list {
			if text, ok := value.(string); ok {
				result = append(result, text)
			}
		}
		return result
	}
	return nil
}

// Run 调度循环：每秒或被唤醒时检查排队任务。
func (s *ImageAPITaskService) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		s.dispatch(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.wake:
		}
	}
}

func (s *ImageAPITaskService) dispatch(ctx context.Context) {
	settings := s.config.Registration.Normalized()
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := []string{}
	for key, record := range s.tasks {
		if recordString(record, "status") == taskQueued && !s.active[key] {
			keys = append(keys, key)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		return recordFloat(s.tasks[keys[i]], "created_ts") < recordFloat(s.tasks[keys[j]], "created_ts")
	})
	nowTS := float64(s.now().UnixNano()) / 1e9
	for _, key := range keys {
		record := s.tasks[key]
		if nowTS-recordFloat(record, "created_ts") > float64(settings.AccountWaitSeconds) {
			s.updateLocked(key, map[string]any{"status": taskError, "phase": "error", "error_code": "capacity_unavailable", "forecast_images": 0, "error": "等待生图资源超时，请检查账号和注册服务"})
			continue
		}
		if len(s.active) >= settings.GenerationConcurrency {
			break
		}
		identity := identityFromRecord(record)
		count := recordInt(record, "n", 1)
		capacity, err := s.accounts.ImageCapacitySnapshot(ctx, identity.Routes, identity.Plans, recordDigests(record), 1, false)
		if err != nil {
			return
		}
		reserved := 0
		for activeKey := range s.active {
			reserved += recordInt(s.tasks[activeKey], "n", 1)
		}
		if capacity.RemainingTotal-reserved < count || capacity.FreeSlots <= 0 {
			// 只有图片补号（按需或巡查）能补生图额度；仅开对话补号时不等待
			if !(settings.DemandEnabled || settings.PatrolEnabled) && len(s.active) == 0 && capacity.RemainingTotal < count {
				s.updateLocked(key, map[string]any{"status": taskError, "phase": "error", "error_code": "capacity_unavailable", "forecast_images": 0, "error": "没有可用生图账号，自动补号未启用"})
			} else if recordString(record, "phase") != "waiting_account" {
				s.updateLocked(key, map[string]any{"phase": "waiting_account", "progress": "等待可用账号"})
			}
			continue
		}
		input, err := s.readInput(key)
		if err != nil {
			s.updateLocked(key, map[string]any{"status": taskError, "phase": "error", "error": "任务输入无法恢复", "error_code": "input_unavailable", "forecast_images": 0})
			continue
		}
		s.active[key] = true
		s.updateLocked(key, map[string]any{"status": taskRunning, "phase": "generating", "progress": "", "error": "", "started_ts": nowTS})
		go s.run(key, identity, recordString(record, "mode"), input)
	}
}

func (s *ImageAPITaskService) run(key string, identity Identity, mode string, input storedTaskInput) {
	started := time.Now()
	defer func() {
		s.mu.Lock()
		delete(s.active, key)
		s.mu.Unlock()
		s.signal()
		s.supply.Wake()
	}()
	request := ImageRequest{Prompt: input.Prompt, Model: input.Model, Count: max(1, input.N), Size: input.Size, Quality: input.Quality, ResponseFormat: "url", BaseURL: input.BaseURL, AllowPartial: true}
	// 调用方沿用原 Python 版的模型名（如 gpt-image-2），统一映射到本服务配置的生图模型
	if !s.ai.IsImageModel(request.Model) {
		request.Model = s.config.ImageModelName
	}
	var err error
	if request.Images, request.ImageNames, request.ImageMIMEs, err = decodeStoredImages(input.Images); err == nil {
		request.Masks, request.MaskNames, request.MaskMIMEs, err = decodeStoredImages(input.Masks)
	}
	if err != nil {
		s.update(key, map[string]any{"status": taskError, "phase": "error", "error": "任务输入无法恢复", "error_code": "input_unavailable", "forecast_images": 0})
		return
	}
	endpoint, summary := "/api/image-tasks/generations", "文生图任务"
	if mode == "edit" {
		endpoint, summary = "/api/image-tasks/edits", "图生图任务"
	}
	callLog := s.logs.NewCallLog(identity, endpoint, input.Model, summary, input.Prompt, started)
	results, err := s.images(context.Background(), request, callLog)
	duration := time.Since(started).Milliseconds()
	s.mu.Lock()
	defer s.mu.Unlock()
	cancelled, _ := s.tasks[key]["cancel_requested"].(bool)
	// 已生成的图片额度已经消耗：取消请求或其余张数失败都照常交付，避免调用方重复生成。
	if len(results) > 0 {
		s.completed = append(s.completed, completedImages{at: time.Now(), count: len(results)})
		data := make([]map[string]any, 0, len(results))
		for _, result := range results {
			data = append(data, map[string]any{"url": result.URL, "revised_prompt": result.RevisedPrompt})
		}
		values := map[string]any{"status": taskSuccess, "phase": "success", "data": data, "usage": ImageUsage(request, results), "error": "", "error_code": "", "duration_ms": duration}
		if err != nil {
			// 部分成功：返回已出的张数，error 记录其余张数的失败原因，调用方按 data 实际张数计数
			values["error"], values["partial"] = fmt.Sprintf("请求 %d 张，生成 %d 张：%s", request.Count, len(results), err.Error()), true
		}
		s.updateLocked(key, values)
		return
	}
	if err == nil {
		err = errors.New("上游没有返回图片")
	}
	values := map[string]any{"data": []any{}, "duration_ms": duration, "error_code": "upstream_error"}
	var imageErr *ImageError
	if errors.As(err, &imageErr) {
		values["error_code"] = imageErr.Code
		if imageErr.ConversationID != "" {
			values["conversation_id"] = imageErr.ConversationID
		}
		if imageErr.AccountEmail != "" {
			values["account_email"] = imageErr.AccountEmail
		}
	}
	// 缺号（或可用账号都被上游限流）且开启自动补号时回到队列等待新账号，而不是直接失败；
	// 等待总时长仍受 account_wait_seconds 约束。
	code, _ := values["error_code"].(string)
	if supply := s.config.Registration.Normalized(); imageTaskWaitsForAccount(code) && (supply.DemandEnabled || supply.PatrolEnabled) && !cancelled {
		maps.Copy(values, map[string]any{"status": taskQueued, "phase": "waiting_account", "error": ""})
	} else {
		maps.Copy(values, map[string]any{"status": taskError, "phase": "error", "error": err.Error(), "forecast_images": 0})
	}
	s.updateLocked(key, values)
}
