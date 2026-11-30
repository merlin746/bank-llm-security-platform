// Package middleware 提供跨请求的横切能力：请求标识、访问日志。
//
// 与业务无关的能力都放这里，handler 只关心业务；这也是 Go Web 服务里
// 中间件的标准分层位置。
package middleware

import (
	"context"
	"crypto/rand"
	"encoding/hex"

	"github.com/gin-gonic/gin"
)

const (
	// HeaderRequestID 是对外暴露的请求标识头，客户端可透传，也可由服务端生成。
	HeaderRequestID = "X-Request-ID"

	// ctxKeyRequestID 是 gin.Context 里的键名。
	ctxKeyRequestID = "request_id"
)

// requestIDContextKey 是标准 context 的键类型。
//
// 用自定义类型而不是字符串，避免与其它包的 context key 冲突——
// 这是 Go context 使用的基本纪律。
type requestIDContextKey struct{}

// RequestID 为每个请求准备一个请求标识：
//
//   - 客户端带了 X-Request-ID 就沿用（便于跨服务串联），否则生成一个；
//   - 同时写入 gin.Context、request.Context() 与响应头。
//
// 写入 request.Context() 的意义在于：下游函数（数据库、HTTP 调用）只拿到
// 标准 context.Context，也能取到请求标识并写进日志。
func RequestID() gin.HandlerFunc {
	return func(c *gin.Context) {
		rid := c.GetHeader(HeaderRequestID)
		if rid == "" {
			rid = newRequestID()
		}

		c.Set(ctxKeyRequestID, rid)
		c.Request = c.Request.WithContext(
			context.WithValue(c.Request.Context(), requestIDContextKey{}, rid),
		)
		c.Header(HeaderRequestID, rid)

		c.Next()
	}
}

// RequestIDFromGin 从 gin 上下文取请求标识。
func RequestIDFromGin(c *gin.Context) string {
	if v, ok := c.Get(ctxKeyRequestID); ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// RequestIDFromContext 从标准 context 取请求标识。
func RequestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(requestIDContextKey{}).(string); ok {
		return v
	}
	return ""
}

// newRequestID 生成 16 位十六进制的随机标识。
//
// 用 crypto/rand 而不是时间戳：时间戳在同一纳秒内可能重复，
// 且会泄露服务端时钟。随机标识才不会在高并发下撞号。
func newRequestID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand 失败在实践中不可恢复；退化为固定值比 panic 更安全，
		// 且日志里能通过该值识别出异常。
		return "reqid-unavailable"
	}
	return hex.EncodeToString(b)
}
