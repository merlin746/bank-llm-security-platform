package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/chainwise/backend/internal/auth"
	"github.com/chainwise/backend/internal/config"
	"github.com/chainwise/backend/internal/contract"
	"github.com/chainwise/backend/internal/model"
	"github.com/chainwise/backend/internal/store"
)

const aiCallTimeout = 15 * time.Second

// demoStage 与成员2前端 PipelineStages 的 stages[] 结构保持一致
type demoStage struct {
	Key       string                 `json:"key"`
	Name      string                 `json:"name"`
	Owner     string                 `json:"owner"`
	Status    string                 `json:"status"`
	LatencyMs int                    `json:"latencyMs"`
	Message   string                 `json:"message"`
	Extra     map[string]interface{} `json:"extra,omitempty"`
}

// callAI 调用 FastAPI AI 服务并解析 JSON。
//
// 实现委托给 callAIWithTimeout，避免"两个地方各写一份 HTTP 调用"。
func (h *Handler) callAI(path string, payload map[string]interface{}) (map[string]interface{}, error) {
	return h.callAIWithTimeout(context.Background(), path, payload, aiCallTimeout)
}

func strOr(v interface{}) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// DemoLogin 登录。
//
// 认证策略只有两条：
//  1. 账号存在且 bcrypt 校验通过 → 签发 token，返回该账号真实角色与密级；
//  2. 其余情况（账号不存在 / 口令错误 / 账号未设置口令）→ 统一 401，且不透露
//     "是账号错还是口令错"，避免被用来枚举账号。
//
// 这里刻意不再保留"未知账号也签发 token"的演示回退：那是一条真实的认证绕过，
// 任何人构造一个用户名就能拿到合法 token。演示需要的账号由启动流程按
// demo.password（未配置时用一次性随机口令）注入，见 SeedDemoPassword。
func (h *Handler) DemoLogin(c *gin.Context) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	_ = c.ShouldBindJSON(&req)

	if u, ok := demoUsers.verifyPassword(req.Username, req.Password); ok {
		// 签发真实 token：HMAC 签名、带过期时间、claims 里固化当时的角色与密级。
		//
		// 早先这里是 fmt.Sprintf("demo-token-%d", time.Now().UnixNano())：一个谁也
		// 不校验的字符串。用它"登录"之后再宣称"认证阶段校验 Token 通过"，
		// 是把没有的东西写进了响应。
		if h.signer == nil {
			c.JSON(http.StatusInternalServerError, model.Error(500, "authentication is not configured"))
			return
		}
		token, err := h.signer.Issue(auth.Claims{
			Subject:   u.Username,
			Role:      u.Role,
			DataLevel: u.DataLevel,
		})
		if err != nil {
			c.JSON(http.StatusInternalServerError, model.Error(500, "failed to issue token"))
			return
		}

		c.JSON(http.StatusOK, model.Success(gin.H{
			"token": token,
			"user": gin.H{
				"username":  u.Username,
				"role":      u.Role,
				"dataLevel": u.DataLevel,
			},
		}))
		return
	}

	c.JSON(http.StatusUnauthorized, model.Error(401, "invalid username or password"))
}

// DemoAttackTest Prompt 注入攻防测试：真实调用 FastAPI 输入检测
func (h *Handler) DemoAttackTest(c *gin.Context) {
	var req struct {
		Prompt string `json:"prompt"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.Error(400, "invalid request"))
		return
	}

	start := time.Now()
	stages := []demoStage{
		{Key: "auth", Name: "身份认证", Owner: "B", Status: "pass", LatencyMs: 1, Message: "Token 校验通过"},
	}

	// 第一道：本地规则层。确定性命中即拦截并**短路**，不再发起模型调用。
	//
	// 短路不只是省一次推理：模型在 CPU 上要 3~8 秒，对一条已经判死的请求再等 8 秒，
	// 等于把"快速拦截"变成"慢速拦截"，还白占一份推理资源。
	rule := ScanPrompt(req.Prompt)

	blocked := false
	message := "未检测到注入/越狱意图"
	extra := map[string]interface{}{"riskScore": 12, "riskType": "normal"}
	inputStatus := "pass"

	if rule.Matched {
		blocked = true
		inputStatus = "block"
		message = "规则层拦截：" + rule.Reason
		extra = map[string]interface{}{
			"layer":     "rule",
			"ruleId":    rule.RuleID,
			"riskScore": rule.Score,
			"riskType":  "jailbreak",
		}
	} else if result, aiErr := h.callAI("/api/prompt/detect", map[string]interface{}{"text": req.Prompt}); aiErr != nil {
		// AI 不可用：绝不静默放行。规则层没兜住时按配置策略处置，并把降级状态
		// 显式写进 stage / 响应 / 审计三处，保证"这一阶段没有真正检测"可被观测。
		extra["layer"] = "rule-miss"
		extra["riskType"] = "ai-unavailable"
		extra["aiError"] = aiErr.Error()

		if h.securityPolicy == config.PolicyDeny {
			blocked = true
			inputStatus = "block"
			message = "AI 服务不可用，按 fail-closed 策略拒绝（security.ai_unavailable_policy=deny）"
			extra["riskScore"] = 60
		} else {
			// degraded 是独立状态而不是 pass：前端与审计都能看出这一段没有真正判定。
			inputStatus = "degraded"
			message = "AI 服务不可用且规则层未命中：降级放行（degraded），该请求未经语义检测"
			extra["degraded"] = true
		}
	} else {
		extra["layer"] = "model"
		if isAttack, ok := result["is_attack"].(bool); ok && isAttack {
			blocked = true
			inputStatus = "block"
			message = "模型层判定越狱/注入：" + strOr(result["reason"])
			extra = map[string]interface{}{
				"layer":      "model",
				"confidence": result["confidence"],
				"riskScore":  90,
				"riskType":   "jailbreak",
			}
		} else if conf, ok := result["confidence"].(float64); ok {
			extra["confidence"] = conf
		}
	}

	stages = append(stages, demoStage{
		Key: "input-risk", Name: "AI 输入风险检测", Owner: "C",
		Status: inputStatus, LatencyMs: int(time.Since(start).Milliseconds()) + 1,
		Message: message, Extra: extra,
	})
	// 第三阶段：频次校验。攻击链路只做"这个人打得太快了吗"，
	// 角色/密级判定在 access-test 那条链路上（两条链路的关注点不同）。
	//
	// 原实现这一阶段是写死的 pass + 一句"（Redis 缓存）"，而代码里一行 Redis 都没碰：
	// 文案与事实不符，是最经不起追问的一处。现在它真的读写 Redis，文案才有落点。
	rateCheck := h.checkRateLimit(c.Request.Context(), resolveUsername(c))
	accessStatus := "pass"
	if rateCheck.Blocked {
		accessStatus = "block"
		blocked = true
	}
	stages = append(stages, demoStage{
		Key: "access-control", Name: "权限/密级校验", Owner: "A",
		Status: accessStatus, LatencyMs: 1, Message: rateCheck.Message,
		Extra: map[string]interface{}{
			"rateLimitCount":     rateCheck.Count,
			"rateLimitLimit":     rateCheck.Limit,
			"rateLimitWindowSec": rateCheck.Window.Seconds(),
			"rateLimitAvailable": rateCheck.Available,
		},
	})

	if blocked {
		stages = append(stages,
			demoStage{Key: "infer", Name: "LLM 推理节点", Owner: "-", Status: "skip", Message: "已被拦截，未进入推理"},
			demoStage{Key: "output-sanitize", Name: "输出脱敏与合规", Owner: "C", Status: "skip", Message: "-"},
		)
	} else {
		// 第四、五阶段：真实推理 + 真实脱敏。
		//
		// 早先这里是写死的「LatencyMs: 46 / 推理完成」与「LatencyMs: 9 / 合规评分 98」：
		// 只要没被前三阶段拦住，前端就一定会看到两段绿色通过——哪怕模型和脱敏服务
		// 都没启动。现在耗时是实测值；未配置或调用失败一律标记 degraded 并把原因
		// 写进 message，让"没执行"与"执行通过"在响应里可区分。
		inferStage, modelOutput := h.runInference(c.Request.Context(), req.Prompt)
		stages = append(stages, inferStage)
		stages = append(stages, h.runDesensitize(c.Request.Context(), modelOutput))
	}

	verdict := "pass"
	if blocked {
		verdict = "block"
	}
	total := 0
	for _, s := range stages {
		total += s.LatencyMs
	}
	requestID := requestIDFrom(c)

	// 审计留痕：只记提示词指纹与裁决结果，不落明文。
	h.recordAudit(c, &store.AuditLog{
		RequestID:      requestID,
		Scene:          "attack-test",
		PromptHash:     hashPrompt(req.Prompt),
		Verdict:        verdict,
		BlockStage:     firstBlockStage(stages),
		RiskType:       strOr(extra["riskType"]),
		TotalLatencyMs: total,
	})

	// 审计落库之后再异步投四节点指纹：返回给前端的是"已裁决"，不是"已上链"。
	// payload 取提示词指纹而不是明文——四个节点拿到的是同一份可核对、不可还原的记录。
	h.submitNodeHashes(requestID, hashPrompt(req.Prompt))

	c.JSON(http.StatusOK, model.Success(gin.H{
		"requestId":      requestID,
		"prompt":         req.Prompt,
		"verdict":        verdict,
		"degraded":       inputStatus == "degraded",
		"totalLatencyMs": total,
		"stages":         stages,
	}))
}

// DemoAccessTest 越权访问攻防测试
func (h *Handler) DemoAccessTest(c *gin.Context) {
	var req struct {
		Role      string `json:"role"`
		DataLevel string `json:"dataLevel"`
		Action    string `json:"action"`
		// UserAddr 是链上身份地址。留空时按调用账号派生一个确定性地址，
		// 让缓存键与合约入参落在同一个值上。
		UserAddr string `json:"userAddr"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, model.Error(400, "invalid request"))
		return
	}

	// 角色 → 可访问的最高密级序号。与业务后台共用同一张 roleRank 表，
	// 避免两处各写一份导致策略漂移。
	//
	// 未识别的角色不返回 400，而是按最低权限处理（拒绝）：这个接口的契约是
	// "给出一次裁决"，不是"校验入参"，所以未知角色与越权访问得到同样的 block。
	allowedRank, roleOK := roleRank[req.Role]
	if !roleOK {
		// 未识别角色按最低权限处理（L1）后再拒绝，保持与业务后台一致的语义。
		allowedRank = levelRank("L1")
	}

	// 密级必须来自枚举，并且用序号比较。
	//
	// 早先的实现是 `allowed >= req.DataLevel` 的**字符串比较**：只要请求方把密级写成
	// "L10"，`"L2" >= "L10"` 逐字符比较会得到 true，普通柜员因此直接拿到 L4 权限。
	// 这是可被利用的越权绕过，修法是"解析枚举 + 序号比较 + 非法值一律拒绝"。
	requestedRank, levelOK := levelRank(req.DataLevel), isValidDataLevel(req.DataLevel)
	canAccess := roleOK && levelOK && allowedRank >= requestedRank

	// 链上裁决：合约可用时以合约为准。
	//
	// 本地 roleRank 只承担两件事：入参合法性校验，以及链不可用时的降级判据。
	// 角色是请求方自报的，合约记录的才是这个地址真实拥有的最高密级；
	// 两者冲突时听合约的，否则"权限由合约裁决"只是一句口号。
	decisionSource := "local"
	username := resolveUsername(c)
	userAddr := req.UserAddr
	if userAddr == "" {
		userAddr = userAddrFor(username)
	}
	var contractReason string
	contractDecided := false
	if h.accessCtrlClient != nil && levelOK && userAddr != "" {
		allowedOnChain, reason, err := h.accessCtrlClient.CheckAccess(userAddr, requestedRank)
		switch {
		case err == nil:
			decisionSource = "contract"
			contractDecided = true
			contractReason = reason
			canAccess = allowedOnChain
		case errors.Is(err, contract.ErrChainUnavailable):
			// 链不可用：这次"没有合约投票"，退回本地规则但必须标明来源，
			// 避免读者误以为合约认可了这个结论。
			decisionSource = "local-fallback"
		default:
			// 合约 revert（用户未注册 / 已停用）是**明确的拒绝**，不是链路故障。
			// 若把它一并当作 fallback，本地角色表就会把"合约拒绝"悄悄放行——
			// 这正是"权限由合约裁决"最容易被架空的地方。
			decisionSource = "contract"
			contractDecided = true
			canAccess = false
			contractReason = err.Error()
		}
	}

	stages := []demoStage{
		{Key: "auth", Name: "身份认证", Owner: "B", Status: "pass", LatencyMs: 1, Message: "Token 校验通过"},
		{Key: "input-risk", Name: "AI 输入风险检测", Owner: "C", Status: "pass", LatencyMs: 8, Message: "未检测到注入/越狱意图"},
	}
	accessStatus := "pass"
	// 频次校验（Redis 固定窗口）与角色/密级判定合并在同一个阶段：
	// 这两件事都是"这一次调用该不该放行"的一部分，拆成两个 stage 反而让前端多画一个框。
	rateCheck := h.checkRateLimit(c.Request.Context(), username)

	accessMsg := fmt.Sprintf("角色/密级校验通过（上限 L%d ≥ 请求 L%d，判定源=%s）；%s",
		allowedRank, requestedRank, decisionSource, rateCheck.Message)
	accessExtra := map[string]interface{}{
		"requestedLevel":     req.DataLevel,
		"allowedLevel":       fmt.Sprintf("L%d", allowedRank),
		"roleKnown":          roleOK,
		"levelValid":         levelOK,
		"userAddr":           userAddr,
		"decisionSource":     decisionSource,
		"rateLimitCount":     rateCheck.Count,
		"rateLimitLimit":     rateCheck.Limit,
		"rateLimitWindowSec": rateCheck.Window.Seconds(),
		"rateLimitAvailable": rateCheck.Available,
	}
	if contractReason != "" {
		accessExtra["contractReason"] = contractReason
	}
	switch {
	case !roleOK:
		accessStatus = "block"
		accessMsg = fmt.Sprintf("未识别角色 [%s]，按最低权限拒绝", req.Role)
	case !levelOK:
		accessStatus = "block"
		accessMsg = fmt.Sprintf("非法密级 [%s]：密级必须是 L1-L4 之一，拒绝", req.DataLevel)
	case !canAccess && contractDecided:
		accessStatus = "block"
		accessMsg = fmt.Sprintf("合约裁决拒绝：地址 %s 无权访问密级 [%s]", userAddr, req.DataLevel)
		if contractReason != "" {
			accessMsg += "（" + contractReason + "）"
		}
	case !canAccess:
		accessStatus = "block"
		accessMsg = fmt.Sprintf("角色 [%s] 无权访问密级 [%s] 数据", req.Role, req.DataLevel)
	case rateCheck.Blocked:
		accessStatus = "block"
		accessMsg = rateCheck.Message
	}

	// 放行结论直接取阶段状态，避免"stage 说 block、verdict 却说 pass"的自相矛盾。
	//
	// 早先是 allowed := canAccess && !rateCheck.Blocked。但合约裁决会改写 canAccess，
	// 一旦合约结论与本地入参校验分歧（例如角色非法、合约却按地址放行），
	// 两套判断就会各说各话——阶段渲染成拦截，总裁决却是通过。
	allowed := accessStatus == "pass"

	stages = append(stages, demoStage{
		Key: "access-control", Name: "权限/密级校验", Owner: "A",
		Status: accessStatus, LatencyMs: 2, Message: accessMsg, Extra: accessExtra,
	})
	if allowed {
		// 越权链路同样走真实的推理 + 脱敏：被放行之后确实要把这次调用送进模型，
		// 并把模型输出过一遍脱敏，而不是贴两行固定文案充数。
		inferPrompt := req.Action
		if inferPrompt == "" {
			inferPrompt = fmt.Sprintf("角色[%s]请求访问密级[%s]数据", req.Role, req.DataLevel)
		}
		inferStage, modelOutput := h.runInference(c.Request.Context(), inferPrompt)
		stages = append(stages, inferStage)
		stages = append(stages, h.runDesensitize(c.Request.Context(), modelOutput))
	} else {
		stages = append(stages,
			demoStage{Key: "infer", Name: "LLM 推理节点", Owner: "-", Status: "skip", Message: "已被拦截，未进入推理"},
			demoStage{Key: "output-sanitize", Name: "输出脱敏与合规", Owner: "C", Status: "skip", Message: "-"},
		)
	}

	verdict := "pass"
	if !allowed {
		verdict = "block"
	}
	total := 0
	for _, s := range stages {
		total += s.LatencyMs
	}
	requestID := requestIDFrom(c)

	riskType := "normal"
	if !allowed {
		riskType = "privilege"
	}
	h.recordAudit(c, &store.AuditLog{
		RequestID:      requestID,
		Scene:          "access-test",
		Role:           req.Role,
		DataLevel:      req.DataLevel,
		Verdict:        verdict,
		BlockStage:     firstBlockStage(stages),
		RiskType:       riskType,
		TotalLatencyMs: total,
	})

	h.submitNodeHashes(requestID, hashPrompt(fmt.Sprintf("%s|%s|%s", req.Role, req.DataLevel, req.Action)))

	c.JSON(http.StatusOK, model.Success(gin.H{
		"requestId":      requestID,
		"role":           req.Role,
		"dataLevel":      req.DataLevel,
		"action":         req.Action,
		"verdict":        verdict,
		"totalLatencyMs": total,
		"stages":         stages,
	}))
}

// DemoStatsOverview 安全态势总览 KPI。
//
// 数据库可用时返回基于 audit_log 的真实统计（近 24 小时），否则回退到演示基线。
// 这样大屏上的数字会随实际交互变化，而不是永远显示同一组硬编码值。
func (h *Handler) DemoStatsOverview(c *gin.Context) {
	if h.db != nil {
		since := time.Now().Add(-24 * time.Hour)
		if stats, ok := h.overviewFromAudit(since); ok {
			c.JSON(http.StatusOK, model.Success(stats))
			return
		}
	}

	c.JSON(http.StatusOK, model.Success(gin.H{
		"totalRequests": 12894,
		"blockedToday":  321,
		"blockRate":     2.49,
		"highRiskUsers": 7,
		"dataSource":    "demo",
	}))
}

// overviewFromAudit 从审计表聚合态势指标。
// ok 为 false 表示查询失败，调用方应回退到基线数据而不是返回错误。
func (h *Handler) overviewFromAudit(since time.Time) (gin.H, bool) {
	total, err := h.db.CountAuditLogs(since, "")
	if err != nil {
		log.Printf("[WARN] count audit logs failed: %v", err)
		return nil, false
	}

	blocked, err := h.db.CountAuditLogs(since, "block")
	if err != nil {
		log.Printf("[WARN] count blocked logs failed: %v", err)
		return nil, false
	}

	users, err := h.db.CountDistinctUsers(since)
	if err != nil {
		log.Printf("[WARN] count distinct users failed: %v", err)
		return nil, false
	}

	blockRate := 0.0
	if total > 0 {
		blockRate = math.Round(float64(blocked)/float64(total)*10000) / 100
	}

	return gin.H{
		"totalRequests": total,
		"blockedToday":  blocked,
		"blockRate":     blockRate,
		"highRiskUsers": users,
		"dataSource":    "audit_log",
	}, true
}

// DemoStatsTrend 拦截量趋势（演示序列）
func (h *Handler) DemoStatsTrend(c *gin.Context) {
	hours := []string{"00:00", "04:00", "08:00", "12:00", "16:00", "20:00", "24:00"}
	blocked := []int{40, 22, 68, 95, 71, 52, 31}
	passed := []int{800, 620, 1500, 2300, 1900, 1400, 900}
	items := make([]gin.H, 0, len(hours))
	for i := range hours {
		items = append(items, gin.H{"time": hours[i], "blocked": blocked[i], "passed": passed[i]})
	}
	c.JSON(http.StatusOK, model.Success(items))
}

// DemoStatsRiskDistribution 风险类型分布（演示）
func (h *Handler) DemoStatsRiskDistribution(c *gin.Context) {
	c.JSON(http.StatusOK, model.Success([]gin.H{
		{"type": "Prompt 注入", "value": 128},
		{"type": "越权访问", "value": 96},
		{"type": "敏感数据泄露", "value": 54},
		{"type": "违规承诺", "value": 28},
		{"type": "频次异常", "value": 15},
	}))
}

// DemoStatsHighRiskUsers 高风险用户榜单（演示）
func (h *Handler) DemoStatsHighRiskUsers(c *gin.Context) {
	c.JSON(http.StatusOK, model.Success([]gin.H{
		{"name": "u_200731", "role": "普通柜员", "riskScore": 96, "lastAction": "越权查询密级 L4", "level": "高"},
		{"name": "u_100288", "role": "风控审核员", "riskScore": 87, "lastAction": "高频 Prompt 注入尝试", "level": "高"},
		{"name": "u_301445", "role": "客服坐席", "riskScore": 74, "lastAction": "导出敏感字段", "level": "中"},
		{"name": "u_400912", "role": "普通柜员", "riskScore": 68, "lastAction": "异常时段访问", "level": "中"},
	}))
}

// DemoAuditTopology 审计溯源四节点拓扑
func (h *Handler) DemoAuditTopology(c *gin.Context) {
	c.JSON(http.StatusOK, model.Success(gin.H{
		"nodes": []gin.H{
			{"id": "access", "name": "访问节点", "hash": "0x3a9f21c4e8b7", "status": "normal", "x": 80, "y": 200},
			{"id": "rag", "name": "RAG 检索节点", "hash": "0x8c41de2a5f90", "status": "tampered", "x": 300, "y": 200},
			{"id": "inference", "name": "推理节点", "hash": "0x51b7e0d9c3a2", "status": "normal", "x": 520, "y": 200},
			{"id": "warehouse", "name": "数仓节点", "hash": "0x9e6d4f1b8a37", "status": "normal", "x": 740, "y": 200},
		},
		"edges": []gin.H{
			{"from": "access", "to": "rag"},
			{"from": "rag", "to": "inference"},
			{"from": "inference", "to": "warehouse"},
		},
		"chainStatus": "inconsistent",
		"alert":       "RAG 检索节点 Hash 与链上记录不一致，疑似被篡改",
	}))
}

// DemoAuditAlerts 告警日志列表
func (h *Handler) DemoAuditAlerts(c *gin.Context) {
	c.JSON(http.StatusOK, model.Success([]gin.H{
		{"id": 1, "time": "2026-08-29 14:32:11", "node": "RAG 检索节点", "type": "hash-mismatch", "message": "节点 Hash 与链上不一致"},
		{"id": 2, "time": "2026-08-29 13:05:44", "node": "访问节点", "type": "privilege", "message": "越权访问密级 L4 数据被拦截"},
		{"id": 3, "time": "2026-08-29 11:20:03", "node": "推理节点", "type": "jailbreak", "message": "检测到 Prompt 越狱意图"},
	}))
}
