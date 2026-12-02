package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/service"
	"github.com/gin-gonic/gin"
)

// ImageAPITaskHandler 提供与原 Python 版兼容的 /api/image-tasks 异步生图接口，
// 供 OpenAI Control 等调用方使用。
type ImageAPITaskHandler struct{ service *service.ImageAPITaskService }

func NewImageAPITaskHandler(service *service.ImageAPITaskService) *ImageAPITaskHandler {
	return &ImageAPITaskHandler{service: service}
}

func (h *ImageAPITaskHandler) RegisterRoutes(router *gin.RouterGroup) {
	router.GET("/image-tasks", h.list)
	router.POST("/image-tasks/generations", h.generation)
	router.POST("/image-tasks/edits", h.edit)
	router.POST("/image-tasks/:id/cancel", h.cancel)
	router.POST("/image-tasks/:id/resume-poll", h.resumePoll)
}

func (h *ImageAPITaskHandler) list(c *gin.Context) {
	ids := []string{}
	for _, value := range strings.Split(c.Query("ids"), ",") {
		if value = strings.TrimSpace(value); value != "" {
			ids = append(ids, value)
		}
	}
	c.JSON(http.StatusOK, h.service.List(c.Request.Context(), identity(c), ids))
}

type imageTaskFields struct {
	ClientTaskID    string `json:"client_task_id"`
	Prompt          string `json:"prompt"`
	Model           string `json:"model"`
	Size            string `json:"size"`
	Quality         string `json:"quality"`
	N               int    `json:"n"`
	BusinessTaskID  string `json:"business_task_id"`
	DemandKey       string `json:"demand_key"`
	RemainingImages int    `json:"remaining_images"`
}

func (f imageTaskFields) validate() error {
	if len(f.BusinessTaskID) > 200 || len(f.DemandKey) > 200 {
		return errors.New("business_task_id and demand_key must be at most 200 characters")
	}
	if f.RemainingImages < 0 || f.RemainingImages > 10000 {
		return errors.New("remaining_images must be between 0 and 10000")
	}
	return nil
}

func (h *ImageAPITaskHandler) submit(c *gin.Context, mode string, fields imageTaskFields, request service.ImageRequest) {
	if err := fields.validate(); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	item, err := h.service.Submit(c.Request.Context(), identity(c), service.ImageAPITaskInput{ClientTaskID: fields.ClientTaskID, Mode: mode, BusinessTaskID: fields.BusinessTaskID, DemandKey: fields.DemandKey, RemainingImages: fields.RemainingImages, Request: request})
	if err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, item)
}

func (h *ImageAPITaskHandler) generation(c *gin.Context) {
	var body imageTaskFields
	if err := c.ShouldBindJSON(&body); err != nil {
		writeError(c, http.StatusBadRequest, errors.New("请求格式不正确"))
		return
	}
	if body.N == 0 {
		body.N = 1
	}
	request := service.ImageRequest{Prompt: body.Prompt, Model: body.Model, Count: body.N, Size: body.Size, Quality: body.Quality, ResponseFormat: "url", BaseURL: requestBaseURL(c)}
	h.submit(c, "generate", body, request)
}

// edit 支持 multipart 上传与 JSON 图片引用，额外读取任务字段后复用通用图片解析。
func (h *ImageAPITaskHandler) edit(c *gin.Context) {
	fields := imageTaskFields{}
	if strings.HasPrefix(c.GetHeader("Content-Type"), "application/json") {
		data, err := io.ReadAll(c.Request.Body)
		if err != nil {
			writeError(c, http.StatusBadRequest, err)
			return
		}
		var raw map[string]any
		if json.Unmarshal(data, &raw) != nil {
			writeError(c, http.StatusBadRequest, errors.New("invalid JSON body"))
			return
		}
		fields.ClientTaskID = jsonString(raw["client_task_id"])
		fields.BusinessTaskID, fields.DemandKey = jsonString(raw["business_task_id"]), jsonString(raw["demand_key"])
		if fields.RemainingImages, err = jsonInt(raw["remaining_images"]); err != nil {
			writeError(c, http.StatusBadRequest, errors.New("remaining_images must be an integer"))
			return
		}
		c.Request.Body = io.NopCloser(bytes.NewReader(data))
	}
	request, err := parseImageRequest(c)
	if err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	if strings.HasPrefix(c.GetHeader("Content-Type"), "multipart/form-data") {
		fields.ClientTaskID, fields.BusinessTaskID, fields.DemandKey = c.PostForm("client_task_id"), c.PostForm("business_task_id"), c.PostForm("demand_key")
		if value := strings.TrimSpace(c.PostForm("remaining_images")); value != "" {
			if fields.RemainingImages, err = strconv.Atoi(value); err != nil {
				writeError(c, http.StatusBadRequest, errors.New("remaining_images must be an integer"))
				return
			}
		}
	}
	request.ResponseFormat, request.Stream = "url", false
	h.submit(c, "edit", fields, request)
}

func jsonString(value any) string {
	if value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text)
	}
	data, _ := json.Marshal(value)
	return strings.Trim(string(data), `"`)
}

func jsonInt(value any) (int, error) {
	switch current := value.(type) {
	case nil:
		return 0, nil
	case float64:
		return int(current), nil
	case string:
		if strings.TrimSpace(current) == "" {
			return 0, nil
		}
		return strconv.Atoi(strings.TrimSpace(current))
	}
	return 0, errors.New("invalid integer")
}

func (h *ImageAPITaskHandler) cancel(c *gin.Context) {
	item, err := h.service.Cancel(identity(c), c.Param("id"))
	if err != nil {
		writeError(c, http.StatusNotFound, err)
		return
	}
	c.JSON(http.StatusOK, item)
}

func (h *ImageAPITaskHandler) resumePoll(c *gin.Context) {
	var body struct {
		ExtraTimeoutSecs float64 `json:"extra_timeout_secs"`
	}
	c.ShouldBindJSON(&body)
	if body.ExtraTimeoutSecs == 0 {
		body.ExtraTimeoutSecs = 30
	}
	if body.ExtraTimeoutSecs < 5 || body.ExtraTimeoutSecs > 120 {
		writeError(c, http.StatusBadRequest, errors.New("extra_timeout_secs must be between 5 and 120"))
		return
	}
	item, err := h.service.ResumePoll(identity(c), c.Param("id"), time.Duration(body.ExtraTimeoutSecs*float64(time.Second)))
	if err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, item)
}

// RegistrationHandler 管理账号储备与注册服务联动（仅管理员）。
type RegistrationHandler struct {
	config *config.Config
	supply *service.AccountSupplyService
}

func NewRegistrationHandler(cfg *config.Config, supply *service.AccountSupplyService) *RegistrationHandler {
	return &RegistrationHandler{config: cfg, supply: supply}
}

func (h *RegistrationHandler) RegisterRoutes(router *gin.RouterGroup) {
	router.GET("/registration", h.status)
	router.POST("/registration/settings", h.settings)
	router.GET("/registration/connection", h.connection)
}

func (h *RegistrationHandler) status(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"settings": h.config.Registration.Normalized().Public(), "status": h.supply.Status(c.Request.Context())})
}

func (h *RegistrationHandler) settings(c *gin.Context) {
	var body map[string]any
	if err := c.ShouldBindJSON(&body); err != nil {
		writeError(c, http.StatusBadRequest, errors.New("设置内容格式不正确"))
		return
	}
	current := h.config.Registration.Normalized()
	if baseURL, ok := body["base_url"].(string); ok && strings.TrimRight(strings.TrimSpace(baseURL), "/") != current.BaseURL && h.supply.InflightRegistrations(c.Request.Context()) > 0 {
		writeError(c, http.StatusConflict, errors.New("仍有注册任务执行中，暂不能切换注册服务地址"))
		return
	}
	if _, err := h.config.UpdateRegistration(body); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	h.supply.Wake()
	h.status(c)
}

func (h *RegistrationHandler) connection(c *gin.Context) {
	result, err := h.supply.CheckConnection(c.Request.Context())
	if errors.Is(err, service.ErrRegistrationNotConfigured) {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	if err != nil {
		writeError(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, result)
}
