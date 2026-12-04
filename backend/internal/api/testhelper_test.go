package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/chainwise/backend/internal/auth"
	"github.com/chainwise/backend/internal/config"
	"github.com/chainwise/backend/internal/middleware"
	"github.com/chainwise/backend/internal/mq"
	"github.com/chainwise/backend/internal/store"
)

// ==================== 测试公共脚手架 ====================

func init() {
	gin.SetMode(gin.TestMode)
}

// testDemoPassword 是测试用的演示账号口令。
//
// 生产代码里演示口令由启动流程注入（配置或一次性随机），仓库不保存明文口令；
// 测试需要一个确定的已知口令，因此在这里显式种入。
const testDemoPassword = "test-demo-password"

// testAuthSecret 是测试专用的 token 签名密钥（不是生产密钥，仅用于本地测试）。
const testAuthSecret = "chainwise-test-signing-secret"

// testSigner 是所有测试引擎共用的签名器。
var testSigner = auth.NewSigner([]byte(testAuthSecret), time.Hour)

// testToken 签发一个测试用的合法 token。
func testToken(t *testing.T) string {
	t.Helper()

	token, err := testSigner.Issue(auth.Claims{
		Subject:   "teller_01",
		Role:      "普通柜员",
		DataLevel: "L2",
	})
	if err != nil {
		t.Fatalf("issue test token failed: %v", err)
	}
	return token
}

// resetDemoUsers 把演示账号存储重置到已知状态（固定口令），供每个用例独立使用。
func resetDemoUsers(t *testing.T) {
	t.Helper()

	if err := SeedDemoPassword(testDemoPassword); err != nil {
		t.Fatalf("seed demo password failed: %v", err)
	}
}

// newTestEngine 构造一个与生产路由完全一致的 gin 引擎。
//
// 所有外部依赖（Redis / RabbitMQ）均传 nil：生产代码对 nil 依赖做了降级处理
// （见 cmd/server/main.go 与各 handler 中的 nil 判断），这正好让测试无需任何
// 中间件即可覆盖路由注册与 handler 逻辑。
func newTestEngine(t *testing.T) *gin.Engine {
	t.Helper()

	resetDemoUsers(t)

	h := NewHandler(nil, nil, nil, nil, (*mq.MQClient)(nil), nil, "http://127.0.0.1:8000").
		WithAuth(testSigner)
	r := gin.New()
	h.RegisterRoutes(r)
	return r
}

// newTestEngineWithStore 构造一个挂了临时审计数据库的引擎。
//
// 与 newTestEngine 的差别只在 db 非 nil：用于覆盖"数据库可用"的分支
// （审计写入、审计列表读库、态势统计实时聚合）。数据库用 t.TempDir() 隔离，
// 每个用例独立，互不干扰。
func newTestEngineWithStore(t *testing.T) (*gin.Engine, *store.Store) {
	t.Helper()

	resetDemoUsers(t)

	dsn := filepath.ToSlash(filepath.Join(t.TempDir(), "audit.db")) +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := store.New(&config.DatabaseConfig{DSN: dsn, MaxOpenConns: 1})
	if err != nil {
		t.Fatalf("open test store failed: %v", err)
	}
	t.Cleanup(func() {
		if cerr := db.Close(); cerr != nil {
			t.Errorf("close test store failed: %v", cerr)
		}
	})

	h := NewHandler(nil, nil, nil, nil, (*mq.MQClient)(nil), db, "http://127.0.0.1:8000").
		WithAuth(testSigner)
	r := gin.New()
	h.RegisterRoutes(r)
	return r, db
}

// apiResponse 对应 model.APIResponse 的统一响应结构。
type apiResponse struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Msg     string          `json:"msg"`
	Data    json.RawMessage `json:"data"`
}

// doRequest 发起一次请求并返回 recorder 与解析后的统一响应体。
func doRequest(
	t *testing.T,
	r *gin.Engine,
	method, path string,
	body interface{},
) (*httptest.ResponseRecorder, apiResponse) {
	t.Helper()

	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body failed: %v", err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}

	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// 受保护路由统一带一个合法 token：默认用例关心的是业务逻辑，
	// 认证失败的场景由 doRequestNoAuth 单独覆盖，两者不要混在一起。
	req.Header.Set(middleware.HeaderAuthorization, "Bearer "+testToken(t))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	var resp apiResponse
	if w.Body.Len() > 0 {
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response failed: %v (body=%s)", err, w.Body.String())
		}
	}
	return w, resp
}

// decodeData 将统一响应中的 data 反序列化到 dest。
func decodeData(t *testing.T, resp apiResponse, dest interface{}) {
	t.Helper()

	if len(resp.Data) == 0 {
		t.Fatalf("response contains no data field (code=%d msg=%s)", resp.Code, resp.Message)
	}
	if err := json.Unmarshal(resp.Data, dest); err != nil {
		t.Fatalf("decode data failed: %v (data=%s)", err, string(resp.Data))
	}
}

// assertStatus 断言响应状态码。
func assertStatus(t *testing.T, w *httptest.ResponseRecorder, want int) {
	t.Helper()

	if w.Code != want {
		t.Fatalf("unexpected HTTP status: got %d, want %d (body=%s)", w.Code, want, w.Body.String())
	}
}

// assertSuccess 断言 HTTP 200 且业务码为 0。
func assertSuccess(t *testing.T, w *httptest.ResponseRecorder, resp apiResponse) {
	t.Helper()

	assertStatus(t, w, http.StatusOK)
	if resp.Code != 0 {
		t.Fatalf("expected business code 0, got %d (msg=%s)", resp.Code, resp.Message)
	}
}

// doRequestRaw 发送原始字符串请求体（用于构造非法 JSON 等边界场景）。
func doRequestRaw(
	t *testing.T,
	r *gin.Engine,
	method, path, rawBody string,
) (*httptest.ResponseRecorder, apiResponse) {
	t.Helper()

	req := httptest.NewRequest(method, path, bytes.NewReader([]byte(rawBody)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(middleware.HeaderAuthorization, "Bearer "+testToken(t))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	var resp apiResponse
	if w.Body.Len() > 0 {
		// 非法请求体下响应体本身仍是合法 JSON，但这里不强制解析失败即测试失败
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
	}
	return w, resp
}

// doRequestNoAuth 发起一次不带 token 的请求。
//
// 认证失败的用例必须走这个入口：如果沿用 doRequest（默认带合法 token），
// "401 拦截"这类断言就永远测不到。
func doRequestNoAuth(
	t *testing.T,
	r *gin.Engine,
	method, path string,
	body interface{},
) (*httptest.ResponseRecorder, apiResponse) {
	t.Helper()

	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body failed: %v", err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}

	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	var resp apiResponse
	if w.Body.Len() > 0 {
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
	}
	return w, resp
}

// contains 判断 s 是否包含 substr。
func contains(s, substr string) bool {
	return bytes.Contains([]byte(s), []byte(substr))
}
