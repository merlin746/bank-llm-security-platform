package api

import (
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/chainwise/backend/internal/auth"
	"github.com/chainwise/backend/internal/cache"
	"github.com/chainwise/backend/internal/config"
	"github.com/chainwise/backend/internal/contract"
	"github.com/chainwise/backend/internal/middleware"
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
	// llmBaseURL / llmModel 是受管控的推理后端（OpenAI 兼容协议）。
	// llmBaseURL 为空表示未配置：管道推理阶段会显式标记 degraded，而不是假装成功。
	llmBaseURL string
	llmModel   string
	// securityPolicy 是 AI 语义检测不可用时的处置策略（见 config.SecurityConfig）。
	securityPolicy string
	// signer 是 token 签发/校验器。为 nil 时受保护路由一律 fail-closed（500），
	// 而不是放行——"认证没配好"不能变成"谁都能进"。
	signer *auth.Signer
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

// WithLLM 配置受管控的推理后端，返回自身以便链式调用。
//
// 不配置（空串）是合法状态：管道会照常编排到推理阶段，但会把它标成 degraded
// 并说明未执行。这样"演示环境没有模型"与"生产环境模型挂了"在响应里都能看见。
func (h *Handler) WithLLM(baseURL, model string) *Handler {
	h.llmBaseURL = strings.TrimSpace(baseURL)
	h.llmModel = strings.TrimSpace(model)
	return h
}

// WithAuth 注入 token 签名器，返回自身以便链式调用。
//
// 不注入时受保护路由返回 500（fail-closed）：认证未配置属于部署错误，
// 让它显式失败，好过静默退化成"无认证"。
func (h *Handler) WithAuth(signer *auth.Signer) *Handler {
	h.signer = signer
	return h
}

func (h *Handler) RegisterRoutes(r *gin.Engine) {
	// 公开路由：健康检查与登录。这两个接口挂了或者要 token，服务就没法引导了。
	r.GET("/api/v1/health", h.Health)
	r.POST("/api/auth/login", h.DemoLogin)

	protected := middleware.AuthRequired(h.signer)

	api := r.Group("/api/v1", protected)
	{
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
			// 写路径：真正发 registerUser 交易上链，仅管理员可用。
			perm.POST("/users", h.RegisterPermissionUser)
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
	bridge := r.Group("/api", protected)
	{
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
