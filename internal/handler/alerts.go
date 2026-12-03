package handler

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/service"
	"github.com/gin-gonic/gin"
)

// AlertHandler 管理飞书告警与邮箱额度（仅管理员）。地址与密钥只回传“是否已设置”。
type AlertHandler struct {
	config *config.Config
	mail   *service.MailQuotaService
	alerts *service.AlertService
}

func NewAlertHandler(cfg *config.Config, mail *service.MailQuotaService, alerts *service.AlertService) *AlertHandler {
	return &AlertHandler{config: cfg, mail: mail, alerts: alerts}
}

func (h *AlertHandler) RegisterRoutes(router *gin.RouterGroup) {
	router.GET("/mail-quota", h.mailQuota)
	router.GET("/alerts", h.settings)
	router.POST("/alerts/settings", h.save)
	router.POST("/alerts/test", h.test)
}

func (h *AlertHandler) mailQuota(c *gin.Context) {
	refresh, _ := strconv.ParseBool(c.Query("refresh"))
	c.JSON(http.StatusOK, h.mail.Get(c.Request.Context(), refresh))
}

func (h *AlertHandler) settings(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"settings": h.config.Alerts(), "mail_quota": h.mail.Get(c.Request.Context(), false)})
}

func (h *AlertHandler) save(c *gin.Context) {
	var body config.AlertChanges
	if err := c.ShouldBindJSON(&body); err != nil {
		writeError(c, http.StatusBadRequest, errors.New("设置内容格式不正确"))
		return
	}
	if _, err := h.config.UpdateAlerts(body); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"settings": h.config.Alerts(), "mail_quota": h.mail.Get(c.Request.Context(), true)})
}

func (h *AlertHandler) test(c *gin.Context) {
	if err := h.alerts.Test(c.Request.Context()); err != nil {
		writeError(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
