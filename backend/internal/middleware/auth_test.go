package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/chainwise/backend/internal/auth"
)

const authTestSecret = "middleware-test-secret-do-not-use-in-production"

// authErrorBody 是中间件 401/500 响应体的最小结构。
// 只断言 code/message：响应体是给前端和攻击者看的契约，字段越少越稳定。
type authErrorBody struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// authHarness 组装一个挂载 AuthRequired 的最小引擎，并记录 handler 是否被执行、
// 以及 handler 从两个上下文里取到的身份。
type authHarness struct {
	engine *gin.Engine

	called        bool
	ginClaims     auth.Claims
	ginOK         bool
	contextClaims auth.Claims
	contextOK     bool
}

func newAuthHarness(signer *auth.Signer) *authHarness {
	h := &authHarness{}
	r := gin.New()
	r.Use(AuthRequired(signer))
	r.GET("/protected", func(c *gin.Context) {
		h.called = true
		h.ginClaims, h.ginOK = IdentityFromGin(c)
		h.contextClaims, h.contextOK = IdentityFromContext(c.Request.Context())
		c.Status(http.StatusOK)
	})
	h.engine = r
	return h
}

// serve 发起一次请求；header 为空字符串表示完全不带 Authorization 头。
func (h *authHarness) serve(header string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/protected", nil)
	if header != "" {
		req.Header.Set(HeaderAuthorization, header)
	}
	w := httptest.NewRecorder()
	h.engine.ServeHTTP(w, req)
	return w
}

func newAuthTestSigner(t *testing.T) *auth.Signer {
	t.Helper()
	return auth.NewSigner([]byte(authTestSecret), time.Hour)
}

func issueAuthToken(t *testing.T, signer *auth.Signer, claims auth.Claims) string {
	t.Helper()
	token, err := signer.Issue(claims)
	if err != nil {
		t.Fatalf("Issue(%+v) error = %v", claims, err)
	}
	return token
}

func decodeAuthError(t *testing.T, w *httptest.ResponseRecorder) authErrorBody {
	t.Helper()
	var body authErrorBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("response body %q is not JSON: %v", w.Body.String(), err)
	}
	return body
}

// TestAuthRequiredRejectsInvalidCredentials 覆盖所有应被拒绝的凭证形态。
//
// 每个 401 都断言同一段文案 "unauthorized"：响应体不能区分"没带 token /
// 签名错 / 已过期"，否则等于给攻击者一个免费的探测接口。
func TestAuthRequiredRejectsInvalidCredentials(t *testing.T) {
	signer := newAuthTestSigner(t)

	now := time.Now().Unix()
	valid := issueAuthToken(t, signer, auth.Claims{
		Subject:   "alice",
		Role:      "管理员",
		DataLevel: "L4",
		IssuedAt:  now,
		ExpiresAt: now + int64(time.Hour/time.Second),
	})
	expired := issueAuthToken(t, signer, auth.Claims{
		Subject:   "alice",
		Role:      "管理员",
		DataLevel: "L4",
		ExpiresAt: now - 60,
	})

	otherSigner := auth.NewSigner([]byte("another-secret"), time.Hour)
	fromOtherSecret := issueAuthToken(t, otherSigner, auth.Claims{
		Subject:   "alice",
		Role:      "管理员",
		DataLevel: "L4",
		IssuedAt:  now,
		ExpiresAt: now + int64(time.Hour/time.Second),
	})

	cases := []struct {
		name   string
		header string
	}{
		{name: "没有 Authorization 头", header: ""},
		{name: "空 Authorization 头", header: "Bearer "},
		{name: "非 Bearer 方案", header: "Basic dXNlcjpwYXNz"},
		{name: "Bearer 后没有 token", header: "Bearer"},
		{name: "Bearer 后有多余内容", header: "Bearer " + valid + " extra"},
		{name: "token 没有点号", header: "Bearer not-a-token"},
		{name: "token 已过期", header: "Bearer " + expired},
		{name: "token 由别的 secret 签发", header: "Bearer " + fromOtherSecret},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newAuthHarness(signer)
			w := h.serve(tc.header)

			if w.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want %d (body=%s)", w.Code, http.StatusUnauthorized, w.Body.String())
			}
			body := decodeAuthError(t, w)
			if body.Code != http.StatusUnauthorized {
				t.Errorf("body.code = %d, want %d", body.Code, http.StatusUnauthorized)
			}
			if body.Message != "unauthorized" {
				t.Errorf("body.message = %q, want %q", body.Message, "unauthorized")
			}
			if h.called {
				t.Error("protected handler must not run when authentication fails")
			}
		})
	}
}

// TestAuthRequiredAcceptsValidToken 覆盖成功路径：Bearer 方案大小写不敏感、
// 多余空白被折叠；handler 从 gin.Context 与 request.Context 都能取到同一份 Claims。
func TestAuthRequiredAcceptsValidToken(t *testing.T) {
	signer := newAuthTestSigner(t)

	now := time.Now().Unix()
	want := auth.Claims{
		Subject:   "teller_01",
		Role:      "普通柜员",
		DataLevel: "L2",
		IssuedAt:  now,
		ExpiresAt: now + int64(time.Hour/time.Second),
	}
	token := issueAuthToken(t, signer, want)

	headers := []struct {
		name  string
		value string
	}{
		{name: "标准 Bearer", value: "Bearer " + token},
		{name: "小写 bearer", value: "bearer " + token},
		{name: "大写 BEARER", value: "BEARER " + token},
		{name: "混合大小写", value: "bEaReR " + token},
		{name: "多余空格与首尾空白", value: "  Bearer    " + token + "  "},
		{name: "Tab 分隔", value: "Bearer\t" + token},
	}

	for _, tc := range headers {
		t.Run(tc.name, func(t *testing.T) {
			h := newAuthHarness(signer)
			w := h.serve(tc.value)

			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d (body=%s)", w.Code, http.StatusOK, w.Body.String())
			}
			if !h.called {
				t.Fatal("protected handler should run for a valid token")
			}
			if !h.ginOK {
				t.Fatal("handler could not read claims from gin.Context")
			}
			if h.ginClaims != want {
				t.Errorf("gin claims = %+v, want %+v", h.ginClaims, want)
			}
			if !h.contextOK {
				t.Fatal("handler could not read claims from request.Context")
			}
			if h.contextClaims != want {
				t.Errorf("context claims = %+v, want %+v", h.contextClaims, want)
			}
		})
	}
}

// TestAuthRequiredFailsClosedWhenSignerNil 认证未配置时必须 500 拒绝，
// 绝不能因为 signer 为空而放行。
func TestAuthRequiredFailsClosedWhenSignerNil(t *testing.T) {
	h := newAuthHarness(nil)
	w := h.serve("Bearer whatever")

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d (body=%s)", w.Code, http.StatusInternalServerError, w.Body.String())
	}
	body := decodeAuthError(t, w)
	if body.Code != http.StatusInternalServerError {
		t.Errorf("body.code = %d, want %d", body.Code, http.StatusInternalServerError)
	}
	if !strings.Contains(body.Message, "not configured") {
		t.Errorf("body.message = %q, want it to mention not configured", body.Message)
	}
	if h.called {
		t.Error("protected handler must not run when signer is nil")
	}
}

// TestIdentityAccessorsWithoutMiddleware 未经过认证中间件时，两个取值函数
// 都必须返回 ok=false，且 nil 输入不能 panic。
func TestIdentityAccessorsWithoutMiddleware(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	if _, ok := IdentityFromGin(c); ok {
		t.Error("IdentityFromGin() ok = true on a fresh context, want false")
	}
	if _, ok := IdentityFromGin(nil); ok {
		t.Error("IdentityFromGin(nil) ok = true, want false")
	}

	if _, ok := IdentityFromContext(context.Background()); ok {
		t.Error("IdentityFromContext(background) ok = true, want false")
	}
	if _, ok := IdentityFromContext(nil); ok {
		t.Error("IdentityFromContext(nil) ok = true, want false")
	}
}
