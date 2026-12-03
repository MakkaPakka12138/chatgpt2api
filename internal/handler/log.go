package handler

import (
	"errors"
	"github.com/basketikun/chatgpt2api/internal/repository"
	"github.com/basketikun/chatgpt2api/internal/service"
	"github.com/gin-gonic/gin"
	"net/http"
	"strings"
	"time"
)

type LogHandler struct{ service *service.LogService }

func NewLogHandler(service *service.LogService) *LogHandler { return &LogHandler{service: service} }
func (h *LogHandler) RegisterRoutes(router *gin.RouterGroup) {
	router.GET("/logs", h.list)
	router.GET("/logs/:id", h.get)
	router.POST("/logs/delete", h.deleteMany)
}
func (h *LogHandler) list(c *gin.Context) {
	page, size := intQuery(c.Query("page"), 1), intQuery(c.Query("page_size"), 20)
	page, size = max(page, 1), min(max(size, 1), 100)
	timeRange, err := service.ParseTimeRange(c.Query("start_at"), c.Query("end_before"))
	if err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	filter := repository.LogFilter{StartDate: c.Query("start_date"), EndDate: c.Query("end_date"), StartAt: timeRange.Start, EndBefore: timeRange.End,
		Status: strings.TrimSpace(c.Query("status")), Keyword: strings.TrimSpace(c.Query("keyword")), Model: strings.TrimSpace(c.Query("model")),
		KeyName: strings.TrimSpace(c.Query("key_name")), Account: strings.TrimSpace(c.Query("account"))}
	items, total, err := h.service.List(c.Request.Context(), filter, page, size)
	result := make([]LogResponse, 0, len(items))
	for _, item := range items {
		result = append(result, slimLogResponse(item))
	}
	writeResult(c, gin.H{"items": result, "total": total, "page": page, "page_size": size}, err)
}
func (h *LogHandler) deleteMany(c *gin.Context) {
	var body DeleteLogsRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	removed, err := h.service.Delete(c.Request.Context(), body.IDs)
	writeResult(c, gin.H{"removed": removed}, err)
}
func (h *LogHandler) get(c *gin.Context) {
	item, err := h.service.Get(c.Request.Context(), c.Param("id"))
	if errors.Is(err, repository.ErrNotFound) {
		writeError(c, http.StatusNotFound, errors.New("日志不存在"))
		return
	}
	if err != nil {
		writeResult(c, nil, err)
		return
	}
	c.JSON(http.StatusOK, toLogResponse(item))
}

// 列表只返回摘要：进度事件、连接记录等大字段在详情接口按需读取。
const (
	logListTextLimit    = 1000
	logListRequestLimit = 240
)

func slimLogResponse(item repository.Log) LogResponse {
	detail := make(map[string]any, len(item.Detail))
	for key, value := range item.Detail {
		switch key {
		case "events", "network_trace":
			continue
		case "request_text":
			value = truncateText(value, logListRequestLimit)
		default:
			value = truncateText(value, logListTextLimit)
		}
		detail[key] = value
	}
	if events, ok := item.Detail["events"].([]any); ok {
		detail["events_count"] = len(events)
	}
	response := toLogResponse(item)
	response.Detail, response.Slim = detail, true
	return response
}

func truncateText(value any, limit int) any {
	text, ok := value.(string)
	if !ok {
		return value
	}
	if runes := []rune(text); len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return text
}

func toLogResponse(item repository.Log) LogResponse {
	return LogResponse{ID: item.ID, Time: utcTime(item.Time), Summary: item.Summary, Detail: item.Detail}
}

// utcTime 以带 Z 的 UTC 时间输出，前端按浏览器时区显示。
type utcTime time.Time

func (t utcTime) MarshalJSON() ([]byte, error) {
	return []byte(`"` + time.Time(t).UTC().Format(time.RFC3339Nano) + `"`), nil
}

type LogResponse struct {
	ID      string         `json:"id"`
	Time    utcTime        `json:"time"`
	Summary string         `json:"summary"`
	Detail  map[string]any `json:"detail"`
	Slim    bool           `json:"slim,omitempty"`
}
type DeleteLogsRequest struct {
	IDs []string `json:"ids"`
}
