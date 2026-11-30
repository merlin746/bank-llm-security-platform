package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"time"

	"github.com/gin-gonic/gin"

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

// resolveUsername 解析调用者身份，用于审计留痕。
//
// 当前认证是演示实现（登录只签发不透明 token），因此优先取 X-Username 头。
// 接入 JWT 或链上签名后，这里应改为从 token 的 subject / 恢复出的地址读取——
// 那正是本函数被抽出来的原因：替换点只有这一处。
func resolveUsername(c *gin.Context) string {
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
