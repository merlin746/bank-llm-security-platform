package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func init() {
	gin.SetMode(gin.TestMode)
}

// newEngine 构造一个挂载了 RequestID + AccessLog 的测试引擎。
func newEngine(t *testing.T) (*gin.Engine, *string, *string) {
	t.Helper()

	var (
		ginRID     string
		contextRID string
	)

	r := gin.New()
	r.Use(RequestID(), AccessLog())
	r.GET("/ping", func(c *gin.Context) {
		ginRID = RequestIDFromGin(c)
		contextRID = RequestIDFromContext(c.Request.Context())
		c.String(http.StatusOK, "pong")
	})
	return r, &ginRID, &contextRID
}

// TestRequestIDGenerated 客户端未带请求头时应由服务端生成。
func TestRequestIDGenerated(t *testing.T) {
	r, ginRID, contextRID := newEngine(t)

	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	respID := w.Header().Get(HeaderRequestID)
	if respID == "" {
		t.Fatal("response should carry an X-Request-ID header")
	}
	if *ginRID != respID {
		t.Errorf("gin context request id = %q, want %q", *ginRID, respID)
	}
	if *contextRID != respID {
		t.Errorf("request context request id = %q, want %q", *contextRID, respID)
	}
}

// TestRequestIDPropagated 客户端带了请求头时应原样沿用，便于跨服务串联。
func TestRequestIDPropagated(t *testing.T) {
	r, ginRID, _ := newEngine(t)

	const clientID = "trace-from-gateway-123"
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req.Header.Set(HeaderRequestID, clientID)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if got := w.Header().Get(HeaderRequestID); got != clientID {
		t.Errorf("response id = %q, want %q", got, clientID)
	}
	if *ginRID != clientID {
		t.Errorf("gin context id = %q, want %q", *ginRID, clientID)
	}
}

// TestRequestIDIsUnique 两次请求的自动生成标识必须不同。
func TestRequestIDIsUnique(t *testing.T) {
	r, _, _ := newEngine(t)

	seen := make(map[string]bool)
	for i := 0; i < 50; i++ {
		req := httptest.NewRequest(http.MethodGet, "/ping", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		id := w.Header().Get(HeaderRequestID)
		if id == "" {
			t.Fatal("empty request id")
		}
		if seen[id] {
			t.Fatalf("duplicate request id generated: %q", id)
		}
		seen[id] = true
	}
}

// TestRequestIDFromContextNil 空 context 不应 panic。
func TestRequestIDFromContextNil(t *testing.T) {
	if got := RequestIDFromContext(nil); got != "" {
		t.Errorf("got %q, want empty string", got)
	}
}
