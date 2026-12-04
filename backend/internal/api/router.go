package api

import (
	"github.com/gin-gonic/gin"

	"github.com/chainwise/backend/internal/cache"
	"github.com/chainwise/backend/internal/config"
	"github.com/chainwise/backend/internal/contract"
	"github.com/chainwise/backend/internal/mq"
	"github.com/chainwise/backend/internal/store"
)

type Handler struct {
	cacheClient      *cache.Cache
	accessCtrlClient *contract.AccessControlClient
	complianceClient *contract.CompliancePolicyClient
	reconClient      *contract.NodeReconciliationClient
	mqClient         *mq.MQClient
	// db 是链下审计数据库；为 nil 表示数据库不可用，相关接口回退到桩数据。
	db        *store.Store
	aiBaseURL string
	// securityPolicy 是 AI 语义检测不可用时的处置策略（见 config.SecurityConfig）。
	securityPolicy string
}

func NewHandler(
	cacheClient *cache.Cache,
	accessCtrlClient *contract.AccessControlClient,
	complianceClient *contract.CompliancePolicyClient,
	reconClient *contract.NodeReconciliationClient,
	mqClient *mq.MQClient,
	db *store.Store,
	aiBaseURL string,
) *Handler {
	return &Handler{
		cacheClient:      cacheClient,
		accessCtrlClient: accessCtrlClient,
		complianceClient: complianceClient,
		reconClient:      reconClient,
		mqClient:         mqClient,
		db:               db,
		aiBaseURL:        aiBaseURL,
		securityPolicy:   config.PolicyDegrade,
	}
}

// WithSecurityPolicy 覆盖 AI 不可用时的处置策略，返回自身以便链式调用。
//
// 默认 PolicyDegrade：可用性优先，但降级必须显式可见（阶段状态 + 审计字段）。
// 高风险部署可配成 PolicyDeny 切换为 fail-closed——选择权留给部署方，
// 而不是把这个安全语义硬编码进代码。
func (h *Handler) WithSecurityPolicy(policy string) *Handler {
	switch policy {
	case config.PolicyDeny, config.PolicyDegrade:
		h.securityPolicy = policy
	}
	return h
}

func (h *Handler) RegisterRoutes(r *gin.Engine) {
	api := r.Group("/api/v1")
	{
		// 健康检查
		api.GET("/health", h.Health)

		// 审计溯源
		audit := api.Group("/audit")
		{
			audit.GET("/stats", h.GetAnomalyStats)
			audit.GET("/requests", h.GetRequestList)
			audit.GET("/requests/:requestId", h.GetRequestDetail)
			audit.GET("/anomalies", h.GetRecentAnomalies)
		}

		// 权限管理
		perm := api.Group("/permission")
		{
			perm.GET("/users/:address", h.GetUserPermission)
			perm.POST("/check-access", h.CheckAccess)
		}

		// 策略管理
		policy := api.Group("/policy")
		{
			policy.GET("/active", h.GetActivePolicy)
			policy.GET("/rules", h.GetActiveRules)
		}

		// AI 服务代理（转发 FastAPI 微服务）
		ai := api.Group("/ai")
		{
			ai.POST("/prompt/detect", h.AIDetectPrompt)
			ai.POST("/output/desensitize", h.AIDesensitize)
			ai.POST("/risk/score", h.AIRiskScore)
		}
	}

	// 成员2前端联调路由（vite proxy 传入 /api/... 前缀）
	bridge := r.Group("/api")
	{
		bridge.POST("/auth/login", h.DemoLogin)
		bridge.POST("/gateway/attack-test", h.DemoAttackTest)
		bridge.POST("/gateway/access-test", h.DemoAccessTest)
		bridge.GET("/stats/overview", h.DemoStatsOverview)
		bridge.GET("/stats/trend", h.DemoStatsTrend)
		bridge.GET("/stats/risk-distribution", h.DemoStatsRiskDistribution)
		bridge.GET("/stats/high-risk-users", h.DemoStatsHighRiskUsers)
		bridge.GET("/audit/topology", h.DemoAuditTopology)
		bridge.GET("/audit/alerts", h.DemoAuditAlerts)

		// 业务后台 CRUD：用户 / 角色 / 数据分级（契约见 frontend/src/api/admin.js）
		bridge.GET("/users", h.DemoListUsers)
		bridge.POST("/users", h.DemoCreateUser)
		bridge.GET("/users/:id", h.DemoGetUser)
		bridge.PUT("/users/:id", h.DemoUpdateUser)
		bridge.DELETE("/users/:id", h.DemoDeleteUser)
		bridge.GET("/roles", h.DemoListRoles)
		bridge.GET("/data-levels", h.DemoListDataLevels)
	}
}
