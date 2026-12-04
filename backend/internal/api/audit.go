package api

import (
	"errors"
	"log"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/chainwise/backend/internal/contract"
	"github.com/chainwise/backend/internal/model"
	"github.com/chainwise/backend/internal/store"
)

// normalizePagination 归一化分页参数。
//
// 必须做这层防护：limit 来自查询串，若为 0 则 offset/limit 会触发除零 panic，
// 直接打挂请求（原实现在此处有该隐患）。
func normalizePagination(offset, limit int) (int, int) {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	return offset, limit
}

// GetAnomalyStats 获取异常统计信息（对账拓扑图数据源）
func (h *Handler) GetAnomalyStats(c *gin.Context) {
	stats, err := h.reconClient.GetAnomalyStats()
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.Error(500, "failed to get anomaly stats: "+err.Error()))
		return
	}
	c.JSON(http.StatusOK, model.Success(stats))
}

// GetRequestList 分页查询请求列表（审计溯源列表）。
//
// 数据来源优先级：链下审计库（真实调用记录） → 合约客户端（当前为桩数据）。
// 支持 username / verdict / scene 三个过滤条件，均由数据库索引支撑。
func (h *Handler) GetRequestList(c *gin.Context) {
	offset, _ := strconv.Atoi(c.DefaultQuery("offset", "0"))
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "20"))
	offset, limit = normalizePagination(offset, limit)

	if h.db != nil {
		filter := store.AuditFilter{
			Username: c.Query("username"),
			Verdict:  c.Query("verdict"),
			Scene:    c.Query("scene"),
		}

		items, total, err := h.db.ListAuditLogs(filter, offset, limit)
		if err != nil {
			log.Printf("[WARN] list audit logs failed: %v", err)
			c.JSON(http.StatusInternalServerError, model.Error(500, "failed to query audit logs"))
			return
		}

		c.JSON(http.StatusOK, model.Success(model.PageResponse{
			Items: items,
			Total: total,
			Page:  offset/limit + 1,
			Size:  limit,
		}))
		return
	}

	// 降级：数据库不可用时回退到合约客户端
	ids, total, err := h.reconClient.GetRequestIDs(offset, limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.Error(500, "failed to get request list"))
		return
	}

	items := make([]*model.ReconciliationResult, 0, len(ids))
	for _, id := range ids {
		result, err := h.reconClient.GetReconciliationResult(id)
		if err != nil {
			continue
		}
		items = append(items, result)
	}

	c.JSON(http.StatusOK, model.Success(model.PageResponse{
		Items: items,
		Total: total,
		Page:  offset/limit + 1,
		Size:  limit,
	}))
}

// GetRequestDetail 获取单个请求的详情（溯源拓扑图数据源）。
//
// 数据库里有审计记录时返回 { audit, reconciliation }；否则回退到仅返回
// reconciliation，保持既有契约不破坏。
func (h *Handler) GetRequestDetail(c *gin.Context) {
	requestID := c.Param("requestId")

	if h.db != nil {
		entry, err := h.db.GetAuditLog(requestID)
		if err != nil {
			log.Printf("[WARN] get audit log failed: request_id=%s err=%v", requestID, err)
		}
		if entry != nil {
			payload := gin.H{"audit": entry}
			if h.reconClient != nil {
				if result, rerr := h.reconClient.GetReconciliationResult(requestID); rerr == nil {
					payload["reconciliation"] = result
				}
			}
			c.JSON(http.StatusOK, model.Success(payload))
			return
		}
	}

	if h.reconClient == nil {
		c.JSON(http.StatusNotFound, model.Error(404, "request not found"))
		return
	}

	result, err := h.reconClient.GetReconciliationResult(requestID)
	if err != nil {
		c.JSON(http.StatusNotFound, model.Error(404, "request not found"))
		return
	}

	c.JSON(http.StatusOK, model.Success(gin.H{
		"reconciliation": result,
	}))
}

// GetRecentAnomalies 获取近期异常列表（告警日志）
func (h *Handler) GetRecentAnomalies(c *gin.Context) {
	count, _ := strconv.Atoi(c.DefaultQuery("count", "20"))

	// 优先从 Redis 缓存获取
	if h.cacheClient != nil {
		cached, err := h.cacheClient.GetRecentAnomalies(c.Request.Context(), count)
		if err == nil && len(cached) > 0 {
			c.JSON(http.StatusOK, model.Success(cached))
			return
		}
	}

	// 缓存未命中则从链上查询
	ids, nodeTypes, err := h.reconClient.GetRecentAnomalies(count)
	if err != nil {
		c.JSON(http.StatusInternalServerError, model.Error(500, "failed to get anomalies"))
		return
	}

	type AnomalyItem struct {
		RequestID string `json:"request_id"`
		NodeType  string `json:"node_type"`
	}

	items := make([]AnomalyItem, 0, len(ids))
	for i := range ids {
		nodeName := "UNKNOWN"
		if i < len(nodeTypes) {
			nodeName = nodeTypes[i].String()
		}
		items = append(items, AnomalyItem{
			RequestID: ids[i],
			NodeType:  nodeName,
		})
	}

	c.JSON(http.StatusOK, model.Success(items))
}

// respondChainUnavailable 把「链不可用」统一映射为 503。
//
// 这类失败既不是「查无此人」(404) 也不是「参数错」(400)，而是依赖不可用。
// 状态码必须诚实：否则前端会把「链挂了」显示成「用户不存在」，
// 运维也会照着错误的方向去查数据。
func respondChainUnavailable(c *gin.Context, err error) bool {
	if err == nil || !errors.Is(err, contract.ErrChainUnavailable) {
		return false
	}
	// ErrChainUnavailable 的文案本身已经是 "chain unavailable"，包装只补上下文，
	// 这里不再重复前缀，避免出现 "chain unavailable: chain unavailable: ..."。
	c.JSON(http.StatusServiceUnavailable, model.Error(503, err.Error()))
	return true
}

// GetUserPermission 查询用户权限
func (h *Handler) GetUserPermission(c *gin.Context) {
	address := c.Param("address")

	// 优先查缓存
	if h.cacheClient != nil {
		var cached model.UserPermission
		if err := h.cacheClient.GetUserPermission(c.Request.Context(), address, &cached); err == nil {
			c.JSON(http.StatusOK, model.Success(cached))
			return
		}
	}

	perm, err := h.accessCtrlClient.GetUserInfo(address)
	if err != nil {
		if respondChainUnavailable(c, err) {
			return
		}
		c.JSON(http.StatusNotFound, model.Error(404, "user not found"))
		return
	}

	// 回填缓存（cache-aside 的写回一步）。没有这一步，下一次请求还是要打链上，
	// "缓存"就只剩下一次性的读，命中率永远是 0。
	if h.cacheClient != nil {
		if cerr := h.cacheClient.SetUserPermission(c.Request.Context(), address, perm); cerr != nil {
			log.Printf("[WARN] cache user permission failed: address=%s err=%v", address, cerr)
		}
	}

	c.JSON(http.StatusOK, model.Success(perm))
}

// CheckAccess 校验访问权限
func (h *Handler) CheckAccess(c *gin.Context) {
	var req struct {
		UserAddr  string `json:"user_addr" binding:"required"`
		DataLevel int    `json:"data_level" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.Error(400, "invalid request"))
		return
	}

	allowed, reason, err := h.accessCtrlClient.CheckAccess(req.UserAddr, req.DataLevel)
	if err != nil {
		if respondChainUnavailable(c, err) {
			return
		}
		c.JSON(http.StatusInternalServerError, model.Error(500, "check access failed"))
		return
	}

	c.JSON(http.StatusOK, model.Success(gin.H{
		"allowed": allowed,
		"reason":  reason,
	}))
}

// cachedPolicy 对应 PreloadPolicies 写入缓存的结构（version + rules）。
//
// 读写两侧必须是同一个形状，否则 Unmarshal 出来的 version 是零值——
// "缓存里明明有数据、读出来却是空对象"是这类缓存最难查的错。
type cachedPolicy struct {
	Version *model.PolicyVersionInfo `json:"version"`
	Rules   []string                 `json:"rules"`
}

// GetActivePolicy 获取当前生效策略。
//
// 读路径是 cache-aside：先读缓存，未命中再回源（合约），回源后写回缓存。
// 配合 main.go 里的定时刷新，才构成"启动预加载 + TTL 刷新 + 未命中回源"的完整三段。
func (h *Handler) GetActivePolicy(c *gin.Context) {
	ctx := c.Request.Context()

	if h.cacheClient != nil {
		var cached cachedPolicy
		if err := h.cacheClient.GetActivePolicy(ctx, &cached); err == nil && cached.Version != nil {
			c.JSON(http.StatusOK, model.Success(cached.Version))
			return
		}
	}

	version, err := h.complianceClient.GetActiveVersion()
	if err != nil {
		if respondChainUnavailable(c, err) {
			return
		}
		c.JSON(http.StatusInternalServerError, model.Error(500, "failed to get active policy"))
		return
	}

	if h.cacheClient != nil {
		rules, rerr := h.complianceClient.GetActiveRuleIDs()
		if rerr != nil {
			log.Printf("[WARN] load active rules failed while backfilling cache: %v", rerr)
		} else if serr := h.cacheClient.SetActivePolicy(ctx, cachedPolicy{Version: version, Rules: rules}); serr != nil {
			log.Printf("[WARN] cache active policy failed: %v", serr)
		}
	}

	c.JSON(http.StatusOK, model.Success(version))
}

// GetActiveRules 获取当前生效规则列表
func (h *Handler) GetActiveRules(c *gin.Context) {
	rules, err := h.complianceClient.GetActiveRuleIDs()
	if err != nil {
		if respondChainUnavailable(c, err) {
			return
		}
		c.JSON(http.StatusInternalServerError, model.Error(500, "failed to get active rules"))
		return
	}
	c.JSON(http.StatusOK, model.Success(rules))
}
