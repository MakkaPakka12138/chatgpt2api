package handler

import (
	"net/http"

	"github.com/basketikun/chatgpt2api/internal/service"
	"github.com/gin-gonic/gin"
)

type ProxyPoolHandler struct {
	pool     *service.ProxyPoolService
	accounts *service.AccountService
	status   *service.PoolStatusService
	proxy    *service.ProxyService
	supply   *service.AccountSupplyService
}

func NewProxyPoolHandler(pool *service.ProxyPoolService, accounts *service.AccountService, status *service.PoolStatusService, proxy *service.ProxyService) *ProxyPoolHandler {
	return &ProxyPoolHandler{pool: pool, accounts: accounts, status: status, proxy: proxy}
}

func (h *ProxyPoolHandler) RegisterRoutes(router *gin.RouterGroup) {
	router.GET("/proxy-pool", h.view)
	router.POST("/proxy-pool/settings", h.settings)
	router.POST("/proxy-pool/nodes", h.saveNode)
	router.PUT("/proxy-pool/nodes/:id", h.saveNode)
	router.DELETE("/proxy-pool/nodes/:id", h.deleteNode)
	router.POST("/proxy-pool/nodes/:id/check", h.checkNode)
	router.GET("/pool/status", h.poolStatus)
	router.GET("/proxy/runtime", h.runtime)
}

// view 开启代理池时为现有账号建立分配，关闭时不分配。
func (h *ProxyPoolHandler) view(c *gin.Context) {
	if h.pool.Enabled() {
		if items, _, _, err := h.accounts.List(c.Request.Context(), 1, 1000000, "", "", ""); err == nil {
			h.pool.AssignAll(c.Request.Context(), items)
		}
	}
	result, err := h.pool.Public(c.Request.Context())
	writeResult(c, result, err)
}

func (h *ProxyPoolHandler) settings(c *gin.Context) {
	var body struct {
		Enabled              bool `json:"enabled"`
		CheckIntervalSeconds int  `json:"check_interval_seconds"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	if body.CheckIntervalSeconds == 0 {
		body.CheckIntervalSeconds = 300
	}
	if err := h.pool.Configure(body.Enabled, body.CheckIntervalSeconds); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	h.view(c)
}

func (h *ProxyPoolHandler) saveNode(c *gin.Context) {
	var body service.ProxyNodeInput
	if err := c.ShouldBindJSON(&body); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	if _, err := h.pool.SaveNode(c.Request.Context(), c.Param("id"), body); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	h.view(c)
}

func (h *ProxyPoolHandler) deleteNode(c *gin.Context) {
	if err := h.pool.DeleteNode(c.Request.Context(), c.Param("id")); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	h.view(c)
}

func (h *ProxyPoolHandler) checkNode(c *gin.Context) {
	if err := h.pool.Check(c.Request.Context(), c.Param("id")); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	h.view(c)
}

// poolStatus 只读缓存的号池汇总，不访问上游；附带账号储备补号状态。
func (h *ProxyPoolHandler) poolStatus(c *gin.Context) {
	result, err := h.status.Get(c.Request.Context())
	if err == nil && h.supply != nil {
		result["registration_supply"] = h.supply.Status(c.Request.Context())
	}
	writeResult(c, result, err)
}

// SetSupply 让号池状态接口附带补号状态。
func (h *ProxyPoolHandler) SetSupply(supply *service.AccountSupplyService) *ProxyPoolHandler {
	h.supply = supply
	return h
}

func (h *ProxyPoolHandler) runtime(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": h.proxy.Status()})
}
