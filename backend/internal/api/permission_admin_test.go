package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chainwise/backend/internal/auth"
	"github.com/chainwise/backend/internal/contract"
	"github.com/chainwise/backend/internal/middleware"
)

// errFakeRevert 模拟"合约在链上回滚"（不是链路故障）。
var errFakeRevert = errors.New("execution reverted: AccessControl: user already exists")

// ==================== 链上权限写入接口 ====================
//
// POST /api/v1/permission/users 会真的发一笔 registerUser 交易。
// 这组用例锁三件事：
//  1. 只有管理员能写（角色取自 token，不取请求体）；
//  2. 没配签名器要 503，不能假装成功；
//  3. 写成功后返回的是从链上读回的状态，不是请求参数的回声。

// fakeWriteSigner 记录写调用，模拟一次成功的上链交易。
type fakeWriteSigner struct {
	calls     int
	signature string
	args      []string
	err       error
}

func (s *fakeWriteSigner) Send(to, signature string, args ...string) (*contract.TxReceipt, error) {
	s.calls++
	s.signature = signature
	s.args = args
	if s.err != nil {
		return nil, s.err
	}
	return &contract.TxReceipt{Hash: "0xfake", Status: 1, BlockNumber: 1}, nil
}

// tokenFor 签发一个指定角色的 token。
func tokenFor(t *testing.T, username, role string) string {
	t.Helper()
	token, err := testSigner.Issue(auth.Claims{Subject: username, Role: role, DataLevel: "L2"})
	if err != nil {
		t.Fatalf("issue token failed: %v", err)
	}
	return token
}

// postAs 用指定 token 发一次 POST。
func postAs(t *testing.T, r http.Handler, token, path string, body interface{}) (int, apiResponse) {
	t.Helper()

	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body failed: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(middleware.HeaderAuthorization, "Bearer "+token)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	var resp apiResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return w.Code, resp
}

// TestRegisterPermissionUserAllowsAdmin 管理员写入 → 200，且返回链上读回的状态。
func TestRegisterPermissionUserAllowsAdmin(t *testing.T) {
	chain := newFakeChain(t, true, "")
	signer := &fakeWriteSigner{}
	r := newEngineWithChainAndSigner(t, chain.URL, signer)

	code, resp := postAs(t, r, tokenFor(t, "admin", "管理员"), "/api/v1/permission/users", map[string]interface{}{
		"address":    "0x00000000000000000000000000000000000000a1",
		"role":       2,
		"data_level": 2,
	})

	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%+v)", code, resp)
	}
	if resp.Code != 0 {
		t.Fatalf("business code = %d, want 0 (%s)", resp.Code, resp.Message)
	}
	if signer.calls != 1 {
		t.Fatalf("signer calls = %d, want 1", signer.calls)
	}
	if signer.signature != "registerUser(address,uint8,uint8)" {
		t.Errorf("signature = %q", signer.signature)
	}

	// 返回值来自 getUserInfo（假链返回 OPERATOR/CONFIDENTIAL/active），
	// 而不是把请求体原样回显。
	var perm struct {
		Address        string `json:"address"`
		Role           int    `json:"role"`
		MaxAccessLevel int    `json:"max_access_level"`
		Active         bool   `json:"active"`
	}
	decodeData(t, resp, &perm)
	if !perm.Active || perm.Role != 2 || perm.MaxAccessLevel != 2 {
		t.Errorf("returned permission = %+v, want the state read back from chain", perm)
	}
}

// TestRegisterPermissionUserRejectsNonAdmin 非管理员写入必须 403，且不广播交易。
func TestRegisterPermissionUserRejectsNonAdmin(t *testing.T) {
	chain := newFakeChain(t, true, "")
	signer := &fakeWriteSigner{}
	r := newEngineWithChainAndSigner(t, chain.URL, signer)

	code, resp := postAs(t, r, tokenFor(t, "teller_01", "普通柜员"), "/api/v1/permission/users", map[string]interface{}{
		"address":    "0x00000000000000000000000000000000000000a1",
		"role":       4,
		"data_level": 4,
	})

	if code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", code)
	}
	if resp.Code != 403 {
		t.Errorf("business code = %d, want 403", resp.Code)
	}
	if signer.calls != 0 {
		t.Errorf("signer calls = %d, want 0 (no transaction for a non-admin)", signer.calls)
	}
}

// TestRegisterPermissionUserWithoutSigner 没配签名器时 503，绝不返回成功。
func TestRegisterPermissionUserWithoutSigner(t *testing.T) {
	chain := newFakeChain(t, true, "")
	r := newEngineWithChainAndSigner(t, chain.URL, nil)

	code, resp := postAs(t, r, tokenFor(t, "admin", "管理员"), "/api/v1/permission/users", map[string]interface{}{
		"address":    "0x00000000000000000000000000000000000000a1",
		"role":       2,
		"data_level": 2,
	})

	if code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", code)
	}
	if !strings.Contains(resp.Message, "write signer unavailable") {
		t.Errorf("message = %q, want it to mention the missing signer", resp.Message)
	}
}

// TestRegisterPermissionUserRejectsInvalidEnum 非法枚举值应在网关侧拦下。
func TestRegisterPermissionUserRejectsInvalidEnum(t *testing.T) {
	chain := newFakeChain(t, true, "")
	signer := &fakeWriteSigner{}
	r := newEngineWithChainAndSigner(t, chain.URL, signer)

	for _, body := range []map[string]interface{}{
		{"address": "0x00000000000000000000000000000000000000a1", "role": 0, "data_level": 2},
		{"address": "0x00000000000000000000000000000000000000a1", "role": 9, "data_level": 2},
		{"address": "0x00000000000000000000000000000000000000a1", "role": 2, "data_level": 9},
	} {
		code, _ := postAs(t, r, tokenFor(t, "admin", "管理员"), "/api/v1/permission/users", body)
		if code != http.StatusBadRequest {
			t.Errorf("body %v: status = %d, want 400", body, code)
		}
	}
	if signer.calls != 0 {
		t.Errorf("signer calls = %d, want 0 for invalid enums", signer.calls)
	}
}

// TestRegisterPermissionUserReportsChainRevert 合约 revert 应报 502，而不是成功。
func TestRegisterPermissionUserReportsChainRevert(t *testing.T) {
	chain := newFakeChain(t, true, "")
	signer := &fakeWriteSigner{err: errFakeRevert}
	r := newEngineWithChainAndSigner(t, chain.URL, signer)

	code, _ := postAs(t, r, tokenFor(t, "admin", "管理员"), "/api/v1/permission/users", map[string]interface{}{
		"address":    "0x00000000000000000000000000000000000000a1",
		"role":       2,
		"data_level": 2,
	})
	if code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502 for a contract revert", code)
	}
}
