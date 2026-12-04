package middleware

import (
	"context"
	"log"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/chainwise/backend/internal/auth"
)

// HeaderAuthorization 是标准的认证请求头，取值形如 "Bearer <token>"。
const HeaderAuthorization = "Authorization"

const (
	// bearerScheme 是 RFC 6750 定义的认证方案名；比较时忽略大小写。
	bearerScheme = "Bearer"

	// ctxKeyIdentity 是写入 gin.Context 的键。
	//
	// gin.Context.Set 只接受 string 键，无法直接使用自定义类型，因此这里用
	// 未导出的具名类型 identityGinKey 做一次强类型包装：常量本身仍然私有，
	// 取值时统一走 IdentityFromGin，避免不同中间件用字符串键互相覆盖。
	ctxKeyIdentity identityGinKey = "auth.identity"
)

// identityGinKey 是 gin.Context 键的私有类型。
type identityGinKey string

// identityContextKey 是标准 context 的键类型。
//
// 用未导出的空结构体而不是字符串：外部包无法构造该类型的值，
// 因此不会与其它包的 context value 冲突，这是 Go context 的通行做法。
type identityContextKey struct{}

// AuthRequired 返回校验 Bearer token 的中间件。
//
// 行为约定：
//   - 成功：把 auth.Claims 同时写入 gin.Context 与 c.Request.Context()，然后 c.Next()；
//     业务 handler 用 IdentityFromGin / IdentityFromContext 取身份，不再读 X-Username 之类
//     可被客户端伪造的头。
//   - 失败：401，统一文案 "unauthorized"，不区分"没带 token / 格式错 / 签名错 / 已过期"。
//     区分得越细，攻击者越容易据此判断自己离伪造成功还有多远；细节只写服务端日志。
//   - signer 为 nil：500 并拒绝请求（fail-closed）。认证没配置时放行等于没有认证；
//     这类部署错误必须在联调阶段就暴露出来，而不是静默变成"人人可访问"。
//
// Authorization 头的解析交给 bearerToken：方案名大小写不敏感，并容忍多余空白。
func AuthRequired(signer *auth.Signer) gin.HandlerFunc {
	return func(c *gin.Context) {
		if signer == nil {
			log.Printf("[AUTH] signer is not configured; refusing method=%s path=%s request_id=%s",
				c.Request.Method, c.Request.URL.Path, RequestIDFromGin(c))
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
				"code":    http.StatusInternalServerError,
				"message": "authentication is not configured",
			})
			return
		}

		token, ok := bearerToken(c.GetHeader(HeaderAuthorization))
		if !ok {
			log.Printf("[AUTH] rejected method=%s path=%s reason=missing_or_malformed_authorization request_id=%s",
				c.Request.Method, c.Request.URL.Path, RequestIDFromGin(c))
			abortUnauthorized(c)
			return
		}

		claims, err := signer.Verify(token)
		if err != nil {
			// 日志里保留具体原因（expired / invalid），响应体里绝不出现。
			// 注意：不要把 token 本身打进日志。
			log.Printf("[AUTH] rejected method=%s path=%s reason=%v request_id=%s",
				c.Request.Method, c.Request.URL.Path, err, RequestIDFromGin(c))
			abortUnauthorized(c)
			return
		}

		c.Set(string(ctxKeyIdentity), claims)
		c.Request = c.Request.WithContext(
			context.WithValue(c.Request.Context(), identityContextKey{}, claims),
		)

		c.Next()
	}
}

// abortUnauthorized 输出统一的 401 响应。
//
// 只保留 code 与 message 两个字段（与 api 包 model.Error 的 code/message 对齐）。
// 刻意不写 msg/data：认证失败没有业务数据可展示，字段越少，前后端契约越稳定。
func abortUnauthorized(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
		"code":    http.StatusUnauthorized,
		"message": "unauthorized",
	})
}

// bearerToken 从 Authorization 头解析出 token。
//
// 用 strings.Fields 而不是 strings.TrimPrefix：它会折叠任意数量的空格/Tab
// 并去掉首尾空白，因此 "bearer   <token>"、"  Bearer <token>  " 都能正确解析；
// 同时要求恰好两段，"Bearer <token> extra" 这类可疑输入直接拒绝。
func bearerToken(header string) (string, bool) {
	fields := strings.Fields(header)
	if len(fields) != 2 {
		return "", false
	}
	if !strings.EqualFold(fields[0], bearerScheme) {
		return "", false
	}
	return fields[1], true
}

// IdentityFromGin 从 gin 上下文取当前调用者身份。
//
// ok 为 false 表示请求没有经过 AuthRequired（或中间件未配置），
// handler 必须按未认证处理，不能把它当成匿名用户放行。
func IdentityFromGin(c *gin.Context) (auth.Claims, bool) {
	if c == nil {
		return auth.Claims{}, false
	}
	v, exists := c.Get(string(ctxKeyIdentity))
	if !exists {
		return auth.Claims{}, false
	}
	claims, ok := v.(auth.Claims)
	return claims, ok
}

// IdentityFromContext 从标准 context 取当前调用者身份。
//
// 供只拿到 context.Context 的下游函数使用（数据库、MQ、链上客户端等），
// 这样身份可以随请求一路传递，而不必层层透传 *gin.Context。
func IdentityFromContext(ctx context.Context) (auth.Claims, bool) {
	if ctx == nil {
		return auth.Claims{}, false
	}
	claims, ok := ctx.Value(identityContextKey{}).(auth.Claims)
	return claims, ok
}
