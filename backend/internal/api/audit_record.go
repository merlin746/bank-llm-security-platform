package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/chainwise/backend/internal/middleware"
	"github.com/chainwise/backend/internal/store"
)

// newRequestID 生成一次调用的请求标识。
//
// 必须用随机值，不能用"时间戳取模"：原实现是 UnixNano()%100000，取值空间只有
// 10 万个，高并发下两条请求会撞到同一个 ID。而审计表的 request_id 是唯一索引
// （配合 ON CONFLICT DO NOTHING 做幂等），撞号就意味着后一条审计记录被静默丢弃。
// 用 8 字节随机数把碰撞概率降到可忽略的量级。
func newRequestID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand 失败在实践中不可恢复；退化为时间戳保证请求仍可继续，
		// 但把前缀标出来便于在日志里识别。
		return fmt.Sprintf("req-fallback-%d", time.Now().UnixNano())
	}
	return "req-" + hex.EncodeToString(b)
}

// requestIDFrom 取本次请求的标识。
//
// 优先复用 RequestID 中间件写入的 X-Request-ID：审计表与访问日志用的是同一个值，
// 事后才能"拿一个 ID 把网关日志、审计行、MQ 消息、链上交易串起来"。
// 原实现在这里另起一个 newRequestID()，于是两套 ID 各说各话，grep 日志永远对不上审计行。
//
// 只有在中间件缺失（例如直接调用 handler 的单元测试）时才回退到本地生成。
func requestIDFrom(c *gin.Context) string {
	if rid := middleware.RequestIDFromGin(c); rid != "" {
		return rid
	}
	return newRequestID()
}

// resolveUsername 解析调用者身份，用于审计留痕。
//
// 身份只有一个可信来源：认证中间件从签名 token 里解出的 sub。
// 请求头 X-Username 是可被任意伪造的，只在"没有挂认证中间件"的单元测试回退路径上
// 使用；受保护路由已由中间件保证 token 有效，线上请求走不到这条回退。
func resolveUsername(c *gin.Context) string {
	if claims, ok := middleware.IdentityFromGin(c); ok && claims.Subject != "" {
		return claims.Subject
	}
	if name := c.GetHeader("X-Username"); name != "" {
		return name
	}
	return "anonymous"
}

// hashPrompt 计算提示词指纹。
//
// 审计只留指纹、不留明文：既能事后比对"是否同一条输入"，又不会把客户的
// 敏感话术落到数据库里——这是最小化留存原则的落地。
func hashPrompt(prompt string) string {
	sum := sha256.Sum256([]byte(prompt))
	return "0x" + hex.EncodeToString(sum[:])
}

// firstBlockStage 返回第一个被拦截的阶段 key，未拦截时返回空串。
func firstBlockStage(stages []demoStage) string {
	for _, s := range stages {
		if s.Status == "block" {
			return s.Key
		}
	}
	return ""
}

// recordAudit 把一次调用写入链下审计库。
//
// 设计取舍：这里用同步写入（SQLite 单条 INSERT 在亚毫秒级），换取实现简单与
// 落库确定性。如果审计量级上升到影响主链路 P99，正确的演进方向是把审计条目
// 投递到 MQ 异步落库，而不是开 goroutine——后者在突发流量下会无限堆积。
//
// 审计写入失败绝不改变业务响应：审计是"旁路"，不能因为它挂了就拒绝正常请求，
// 但必须留 WARN 日志，让故障显式可见。
func (h *Handler) recordAudit(c *gin.Context, entry *store.AuditLog) {
	if h.db == nil || entry == nil {
		return
	}

	if entry.Username == "" {
		entry.Username = resolveUsername(c)
	}
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = time.Now()
	}

	if err := h.db.CreateAuditLog(entry); err != nil {
		log.Printf("[WARN] write audit log failed: request_id=%s err=%v", entry.RequestID, err)
	}
}
