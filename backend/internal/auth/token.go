// Package auth 提供 HMAC-SHA256 签名令牌的签发与校验。
//
// 为什么不用 JWT 库：本项目处于离线环境，不能新增 go module 依赖；
// 标准库已经足够实现一个"签名 + 过期"的令牌，实现只有一百多行，
// 比引入一个需要持续跟安全公告的第三方 JWT 依赖更可控。
//
// 令牌结构（两段，点号分隔，URL-safe base64 且不带 padding）：
//
//	base64url(payload JSON) . base64url(HMAC-SHA256(secret, payload JSON))
//
// 服务端不保存会话：登录时签发，之后每个请求验签即可，水平扩容也没有共享状态。
// 代价是无法单独吊销某一个 token——需要吊销能力时应叠加黑名单，或缩短 TTL。
//
// payload 只放身份声明（主体、角色、密级、签发/过期时间），不放口令、口令哈希、
// 手机号等敏感信息：token 在前端可被 base64 解码读出，它只被签名，并未被加密。
package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	// ErrEmptyToken 表示调用方没有携带 token（或 token 全是空白字符）。
	ErrEmptyToken = errors.New("auth: empty token")

	// ErrInvalidToken 表示 token 的结构、base64 编码、签名或声明不合法。
	// 出于安全考虑，不向调用方区分具体是哪一种——统一按"无效凭证"处理。
	ErrInvalidToken = errors.New("auth: invalid token")

	// ErrTokenExpired 表示签名有效，但当前时间已到达 ExpiresAt。
	ErrTokenExpired = errors.New("auth: token expired")

	// errNilSigner 用于防御 nil *Signer：中间件虽然会提前拦截，但直接调用
	// 包 API 时也不该因空指针 panic。
	errNilSigner = errors.New("auth: nil signer; create one with NewSigner")
)

const (
	// maxTokenSize 是允许的最大 token 长度。本项目的 token 只有几百字节；
	// 设上限是为了让超大输入在解码前就被拒绝，避免无谓的内存与 CPU 消耗。
	maxTokenSize = 8 << 10 // 8 KiB

	// separator 是 payload 段与签名段之间的分隔符。
	separator = '.'

	// signatureSize 是 HMAC-SHA256 的输出长度。
	signatureSize = sha256.Size
)

// Claims 是 token 里承载的身份声明。
//
// 字段保持最小集：认证只回答"你是谁、什么角色、什么密级、凭证何时失效"，
// 其余授权信息（例如可访问的具体资源）应由服务端按 Subject 查询，不放进 token，
// 否则角色/密级变更后旧 token 仍会携带过期权限。
//
// DataLevel 使用与演示账号一致的 "L1"~"L4" 字符串（见 api/demo_admin.go），
// 而不是 model.DataLevel 整数：token 是 API 边界上的凭证，保持字符串便于前端联调；
// 需要参与链上合约调用时再在服务端映射成枚举。
type Claims struct {
	Subject   string `json:"sub"`
	Role      string `json:"role"`
	DataLevel string `json:"data_level"`
	IssuedAt  int64  `json:"iat"`
	ExpiresAt int64  `json:"exp"`
}

// Signer 持有签名密钥与默认有效期。
//
// 创建后字段只读，可被多个 goroutine 并发使用（包括 HTTP 请求处理路径）。
type Signer struct {
	secret []byte
	ttl    time.Duration
}

// NewSigner 创建签名器。
//
// secret 为空时 panic：静默构造一个"接受任意 token"或"用空密钥签名"的签名器，
// 会把配置错误直接变成认证绕过。本构造函数按设计只返回 *Signer，
// 因此这类启动期错误用 panic 表达，让进程在启动阶段就失败。
//
// secret 会被复制一份，调用方随后修改原切片不会影响已创建的 Signer。
//
// ttl 是 Issue 未显式指定 ExpiresAt 时使用的默认有效期。非正的 ttl 不会 panic，
// 但签出的 token 会立即过期（Verify 一律拒绝），属于 fail-closed；
// 它主要用于测试构造过期凭证，生产配置应始终传正数。
func NewSigner(secret []byte, ttl time.Duration) *Signer {
	if len(secret) == 0 {
		panic("auth: NewSigner requires a non-empty secret")
	}
	key := make([]byte, len(secret))
	copy(key, secret)
	return &Signer{secret: key, ttl: ttl}
}

// Issue 为 Claims 签发一个 token。
//
// IssuedAt / ExpiresAt 为零值时自动填为"当前时间"与"当前时间 + ttl"；
// 调用方显式给出时原样保留，便于上层（以及测试）控制凭证寿命。
//
// Subject 为空会返回错误：没有主体的 token 无法表示调用者是谁，
// 签发出来只会在后续请求里变成难以排查的 401。
//
// Issue 不检查 ExpiresAt 是否已经过去——过期判定放在 Verify 中，
// 这样测试可以显式签发一个过期 token 来验证校验路径。
func (s *Signer) Issue(c Claims) (string, error) {
	if s == nil {
		return "", errNilSigner
	}
	if c.Subject == "" {
		return "", errors.New("auth: claims.subject is required")
	}

	now := time.Now()
	if c.IssuedAt == 0 {
		c.IssuedAt = now.Unix()
	}
	if c.ExpiresAt == 0 {
		c.ExpiresAt = now.Add(s.ttl).Unix()
	}

	payload, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("auth: marshal claims: %w", err)
	}

	return encodeSegment(payload) + string(separator) + encodeSegment(s.sign(payload)), nil
}

// Verify 校验 token 并返回其中的声明。
//
// 校验顺序：非空 → 长度上限 → 结构 → base64 → HMAC → JSON → 声明 → 过期。
// 先验签、后解析声明是有意的：攻击者没有密钥，就无法通过构造"已过期 payload"
// 得到 ErrTokenExpired 这种有区分度的反馈。
//
// 签名比较使用 hmac.Equal（常量时间），避免按字节提前返回带来的时序侧信道。
//
// 返回的错误是哨兵值，可直接用 errors.Is 或 == 判断：
//   - ErrEmptyToken：未携带 token；
//   - ErrInvalidToken：格式、编码、签名或声明不合法；
//   - ErrTokenExpired：签名有效，但已超过 ExpiresAt。
//
// 首尾空白会被忽略，方便调用方把请求头原样传进来。
func (s *Signer) Verify(token string) (Claims, error) {
	if s == nil {
		return Claims{}, errNilSigner
	}

	token = strings.TrimSpace(token)
	if token == "" {
		return Claims{}, ErrEmptyToken
	}
	if len(token) > maxTokenSize {
		return Claims{}, ErrInvalidToken
	}

	payloadPart, signaturePart, ok := splitToken(token)
	if !ok {
		return Claims{}, ErrInvalidToken
	}

	payload, err := base64.RawURLEncoding.DecodeString(payloadPart)
	if err != nil {
		return Claims{}, ErrInvalidToken
	}
	signature, err := base64.RawURLEncoding.DecodeString(signaturePart)
	if err != nil {
		return Claims{}, ErrInvalidToken
	}
	if len(signature) != signatureSize {
		return Claims{}, ErrInvalidToken
	}

	// 常量时间比较；不要用 bytes.Equal 或 ==，那会按首个不同字节提前返回。
	if !hmac.Equal(signature, s.sign(payload)) {
		return Claims{}, ErrInvalidToken
	}

	var claims Claims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return Claims{}, ErrInvalidToken
	}

	// 签名有效不代表声明有效：一个没有主体或没有过期时间的 token 不应该被放行。
	// ExpiresAt <= 0 必须拒绝，否则手工构造的 token 会变成永不过期的凭证。
	if claims.Subject == "" || claims.ExpiresAt <= 0 {
		return Claims{}, ErrInvalidToken
	}
	if time.Now().Unix() >= claims.ExpiresAt {
		return Claims{}, ErrTokenExpired
	}

	return claims, nil
}

// sign 计算 payload 的 HMAC-SHA256。
//
// mac.Write 对 hash.Hash 永不返回错误，因此这里没有 error 需要处理。
func (s *Signer) sign(payload []byte) []byte {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write(payload)
	return mac.Sum(nil)
}

// encodeSegment 使用不带 padding 的 URL-safe base64，保证 token 能安全地放在
// HTTP 头、URL 和日志里，也不会因为 '=' 被某些代理/客户端改写。
func encodeSegment(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

// splitToken 把 token 切成 payload 段和签名段。
//
// 必须恰好一个点号且两段都非空：多一个点号说明调用方拼错了格式，
// 少一个点号则是完全无效的输入，两者都按 ErrInvalidToken 处理。
func splitToken(token string) (payload, signature string, ok bool) {
	dot := strings.IndexByte(token, separator)
	if dot <= 0 || dot == len(token)-1 {
		return "", "", false
	}
	if strings.IndexByte(token[dot+1:], separator) >= 0 {
		return "", "", false
	}
	return token[:dot], token[dot+1:], true
}
