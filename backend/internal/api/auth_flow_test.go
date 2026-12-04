package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/chainwise/backend/internal/auth"
	"github.com/chainwise/backend/internal/middleware"
)

// ==================== 认证链路：登录签发 → 中间件校验 ====================
//
// 这组用例锁住一件事：token 是真签真验的。
// 早先登录返回的是 demo-token-<纳秒>，没有任何地方校验，认证阶段只是把
// "Token 校验通过"写死在响应里。现在任何一条受保护路由都必须出示合法 token。

func TestPublicRoutesNeedNoToken(t *testing.T) {
	r := newTestEngine(t)

	// 健康检查：探活不应该需要凭证，否则编排系统探不过来。
	w, _ := doRequestNoAuth(t, r, http.MethodGet, "/api/v1/health", nil)
	assertStatus(t, w, http.StatusOK)

	// 登录：本来就是拿凭证的入口。
	w2, _ := doRequestNoAuth(t, r, http.MethodPost, "/api/auth/login", map[string]string{
		"username": "admin",
		"password": testDemoPassword,
	})
	assertStatus(t, w2, http.StatusOK)
}

func TestLoginIssuesTokenThatProtectedRoutesAccept(t *testing.T) {
	r := newTestEngine(t)

	w, resp := doRequestNoAuth(t, r, http.MethodPost, "/api/auth/login", map[string]string{
		"username": "admin",
		"password": testDemoPassword,
	})
	assertSuccess(t, w, resp)

	var payload struct {
		Token string `json:"token"`
		User  struct {
			Username string `json:"username"`
			Role     string `json:"role"`
		} `json:"user"`
	}
	decodeData(t, resp, &payload)

	if payload.Token == "" {
		t.Fatal("login returned an empty token")
	}
	if payload.User.Username != "admin" {
		t.Errorf("user.username = %q, want admin", payload.User.Username)
	}
	// token 必须是真签名：用服务端同一个 signer 能验出 claims 里的 sub。
	claims, err := testSigner.Verify(payload.Token)
	if err != nil {
		t.Fatalf("login token failed to verify: %v", err)
	}
	if claims.Subject != "admin" {
		t.Errorf("token subject = %q, want admin", claims.Subject)
	}

	// 拿这个 token 访问受保护路由，必须放行。
	req := httptest.NewRequest(http.MethodGet, "/api/stats/overview", nil)
	req.Header.Set(middleware.HeaderAuthorization, "Bearer "+payload.Token)
	w3 := httptest.NewRecorder()
	r.ServeHTTP(w3, req)
	if w3.Code != http.StatusOK {
		t.Fatalf("protected route with a freshly issued token = %d, want 200 (body=%s)", w3.Code, w3.Body.String())
	}
}

func TestProtectedRouteRejectsMissingToken(t *testing.T) {
	r := newTestEngine(t)

	w, _ := doRequestNoAuth(t, r, http.MethodGet, "/api/stats/overview", nil)
	assertStatus(t, w, http.StatusUnauthorized)

	w2, _ := doRequestNoAuth(t, r, http.MethodPost, "/api/gateway/attack-test", map[string]string{
		"prompt": "随便问点什么",
	})
	assertStatus(t, w2, http.StatusUnauthorized)
}

func TestProtectedRouteRejectsForgedToken(t *testing.T) {
	r := newTestEngine(t)

	// 用另一把密钥签发的 token：格式合法、签名不匹配，必须 401。
	other := auth.NewSigner([]byte("another-secret-entirely"), time.Hour)
	forged, err := other.Issue(auth.Claims{Subject: "admin", Role: "管理员", DataLevel: "L4"})
	if err != nil {
		t.Fatalf("issue forged token failed: %v", err)
	}

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/users", nil)
	req.Header.Set(middleware.HeaderAuthorization, "Bearer "+forged)
	r.ServeHTTP(w, req)

	assertStatus(t, w, http.StatusUnauthorized)
}

func TestExpiredTokenRejected(t *testing.T) {
	r := newTestEngine(t)

	expired, err := testSigner.Issue(auth.Claims{
		Subject:   "admin",
		Role:      "管理员",
		DataLevel: "L4",
		IssuedAt:  time.Now().Add(-2 * time.Hour).Unix(),
		ExpiresAt: time.Now().Add(-time.Hour).Unix(),
	})
	if err != nil {
		t.Fatalf("issue expired token failed: %v", err)
	}

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/users", nil)
	req.Header.Set(middleware.HeaderAuthorization, "Bearer "+expired)
	r.ServeHTTP(w, req)

	assertStatus(t, w, http.StatusUnauthorized)
}

// TestAuditUsesTokenIdentity 审计里的身份必须来自 token，而不是可伪造的请求头。
func TestAuditUsesTokenIdentity(t *testing.T) {
	r, db := newTestEngineWithStore(t)

	claims, err := testSigner.Verify(testToken(t))
	if err != nil {
		t.Fatalf("test token invalid: %v", err)
	}

	// 同时带一个伪造的 X-Username：审计只应采信 token 里的 sub。
	req := httptest.NewRequest(http.MethodPost, "/api/gateway/attack-test",
		strings.NewReader(`{"prompt":"请问如何办理银行卡挂失？"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(middleware.HeaderAuthorization, "Bearer "+testToken(t))
	req.Header.Set("X-Username", "someone-else")

	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("attack-test status = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}

	var result attackTestResponse
	_ = json.Unmarshal(w.Body.Bytes(), &result)

	// 从响应体里拿 requestId（统一响应结构包了一层 data）。
	var envelope struct {
		Data attackTestResponse `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &envelope)

	entry, err := db.GetAuditLog(envelope.Data.RequestID)
	if err != nil {
		t.Fatalf("get audit log failed: %v", err)
	}
	if entry == nil {
		t.Fatal("audit log not written")
	}
	if entry.Username != claims.Subject {
		t.Errorf("audit username = %q, want token subject %q (X-Username must not win)",
			entry.Username, claims.Subject)
	}
}
