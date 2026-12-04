package api

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/sha3"

	"github.com/chainwise/backend/internal/contract"
	"github.com/chainwise/backend/internal/mq"
)

// ==================== 权限由合约裁决：端到端 ====================
//
// 这组用例证明「权限由合约裁决」不是一句文案：
// 一个假 JSON-RPC 节点扮演链，网关通过真实的 ABI 编码 + eth_call 拿到裁决结果，
// 并把它写进 stage 的 decisionSource。节点说不行就是不行，哪怕本地角色表认为可以。

// keccakSelector 计算函数选择子（与 contract 包同一算法，测试里独立算一遍）。
func keccakSelector(sig string) []byte {
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write([]byte(sig))
	sum := h.Sum(nil)
	return sum[:4]
}

// encodeWord 把十六进制或十进制字面量补成 32 字节 ABI 字。
func encodeWord(hexBody string) string {
	for len(hexBody) < 64 {
		hexBody = "0" + hexBody
	}
	return hexBody
}

// abiBoolString 编码 returns (bool, string) 的返回值。
func abiBoolString(allowed bool, reason string) string {
	flag := "0"
	if allowed {
		flag = "1"
	}
	data := hex.EncodeToString([]byte(reason))
	// 头部 2 个字：bool + 动态 string 的偏移(0x40)
	out := encodeWord(flag) + encodeWord("40")
	// 尾部：长度 + 数据（右补零到 32 字节对齐）
	out += encodeWord(fmt.Sprintf("%x", len(reason)))
	padded := data
	for len(padded)%64 != 0 {
		padded += "0"
	}
	return "0x" + out + padded
}

// newFakeChain 起一个应答 checkAccess / getUserInfo 的 JSON-RPC 节点。
//
// 按选择子分派：读路径的两个 view 返回结构完全不同（一个是 (bool,string)，
// 一个是三个静态字），用同一份结果糊弄会让"解码失败"看起来像"合约拒绝"。
func newFakeChain(t *testing.T, allowed bool, reason string) *httptest.Server {
	t.Helper()

	checkSel := hex.EncodeToString(keccakSelector("checkAccess(address,uint8)"))
	infoSel := hex.EncodeToString(keccakSelector("getUserInfo(address)"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			ID     int               `json:"id"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode json-rpc request failed: %v", err)
		}
		if req.Method != "eth_call" {
			t.Errorf("method = %q, want eth_call", req.Method)
		}
		if len(req.Params) != 2 {
			t.Fatalf("params length = %d, want [callObject, blockTag]", len(req.Params))
		}
		var call struct {
			To   string `json:"to"`
			Data string `json:"data"`
		}
		if err := json.Unmarshal(req.Params[0], &call); err != nil {
			t.Fatalf("decode call object failed: %v", err)
		}

		data := call.Data
		if len(data) < 2+8 {
			t.Fatalf("calldata too short: %q", data)
		}
		got := data[2:10]

		var result string
		switch got {
		case checkSel:
			result = abiBoolString(allowed, reason)
		case infoSel:
			// returns (Role role, DataLevel maxLevel, bool active)
			role := "02"  // OPERATOR
			level := "02" // CONFIDENTIAL
			active := "01"
			result = "0x" + encodeWord(role) + encodeWord(level) + encodeWord(active)
		default:
			t.Fatalf("unexpected selector %s (want checkAccess or getUserInfo)", got)
		}

		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  result,
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newEngineWithChain 构造一个把合约客户端指向假链的引擎。
func newEngineWithChain(t *testing.T, endpoint string) *gin.Engine {
	t.Helper()
	return newEngineWithChainAndSigner(t, endpoint, nil)
}

// newEngineWithChainAndSigner 额外注入写交易签名器。
func newEngineWithChainAndSigner(t *testing.T, endpoint string, signer contract.WriteSigner) *gin.Engine {
	t.Helper()
	resetDemoUsers(t)

	access := contract.NewAccessControlClientWithEndpoint(endpoint,
		"0x0000000000000000000000000000000000000001").WithWriteSigner(signer)

	h := NewHandler(nil, access, nil, nil, (*mq.MQClient)(nil), nil, "http://127.0.0.1:8000").
		WithAuth(testSigner)
	r := gin.New()
	h.RegisterRoutes(r)
	return r
}

// TestAccessDecisionComesFromContract 链上放行 → decisionSource=contract 且 pass。
func TestAccessDecisionComesFromContract(t *testing.T) {
	chain := newFakeChain(t, true, "")
	r := newEngineWithChain(t, chain.URL)

	w, resp := doRequest(t, r, http.MethodPost, "/api/gateway/access-test", map[string]string{
		"role":      "风控审核员",
		"dataLevel": "L3",
		"action":    "查询",
		"userAddr":  "0x00000000000000000000000000000000000000aa",
	})
	assertSuccess(t, w, resp)

	var result attackTestResponse
	decodeData(t, resp, &result)

	access := result.Stages[2]
	if access.Status != "pass" {
		t.Errorf("access-control status = %q, want pass", access.Status)
	}
	if source, _ := access.Extra["decisionSource"].(string); source != "contract" {
		t.Errorf("decisionSource = %q, want contract", access.Extra["decisionSource"])
	}
	if result.Verdict != "pass" {
		t.Errorf("verdict = %q, want pass", result.Verdict)
	}
}

// TestContractCanDenyDespiteLocalAllowance 合约否决时，本地角色表说"可以"也没用。
func TestContractCanDenyDespiteLocalAllowance(t *testing.T) {
	chain := newFakeChain(t, false, "clearance exceeded on chain")
	r := newEngineWithChain(t, chain.URL)

	// 本地规则：风控审核员上限 L3，访问 L2 是允许的。
	// 但合约说不行——必须听合约的，这正是"权限由合约裁决"的含义。
	w, resp := doRequest(t, r, http.MethodPost, "/api/gateway/access-test", map[string]string{
		"role":      "风控审核员",
		"dataLevel": "L2",
		"action":    "查询",
		"userAddr":  "0x00000000000000000000000000000000000000bb",
	})
	assertSuccess(t, w, resp)

	var result attackTestResponse
	decodeData(t, resp, &result)

	access := result.Stages[2]
	if access.Status != "block" {
		t.Errorf("access-control status = %q, want block (the contract denied)", access.Status)
	}
	if source, _ := access.Extra["decisionSource"].(string); source != "contract" {
		t.Errorf("decisionSource = %q, want contract", access.Extra["decisionSource"])
	}
	if reason, _ := access.Extra["contractReason"].(string); reason != "clearance exceeded on chain" {
		t.Errorf("contractReason = %v, want the reason returned by the chain", access.Extra["contractReason"])
	}
	if result.Verdict != "block" {
		t.Errorf("verdict = %q, want block", result.Verdict)
	}
	// 合约否决后仍然短路：推理与脱敏不执行。
	if result.Stages[3].Status != "skip" || result.Stages[4].Status != "skip" {
		t.Errorf("downstream stages should be skipped after a block, got %q / %q",
			result.Stages[3].Status, result.Stages[4].Status)
	}
}

// newRevertingChain 起一个对所有 eth_call 都返回 JSON-RPC error 的节点。
//
// 合约 revert（如用户未注册 / 已停用）与"节点连不上"是两件完全不同的事：
// 前者是明确的拒绝，后者才是依赖不可用。这个假节点用来锁住这条区分。
func newRevertingChain(t *testing.T, message string) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID int `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"error":   map[string]interface{}{"code": 3, "message": message},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestContractRevertIsDenialNotFallback 合约 revert 必须判为拒绝，不能退回本地放行。
func TestContractRevertIsDenialNotFallback(t *testing.T) {
	chain := newRevertingChain(t, "execution reverted: AccessControl: user not active")
	r := newEngineWithChain(t, chain.URL)

	// 本地规则认为"风控审核员可以访问 L2"，但合约说这个地址未启用。
	// 如果实现把 revert 当成"链不可用"退回本地，这里就会错误放行。
	w, resp := doRequest(t, r, http.MethodPost, "/api/gateway/access-test", map[string]string{
		"role":      "风控审核员",
		"dataLevel": "L2",
		"action":    "查询",
		"userAddr":  "0x00000000000000000000000000000000000000cc",
	})
	assertSuccess(t, w, resp)

	var result attackTestResponse
	decodeData(t, resp, &result)

	access := result.Stages[2]
	if access.Status != "block" {
		t.Errorf("access-control status = %q, want block (a revert is a denial)", access.Status)
	}
	if source, _ := access.Extra["decisionSource"].(string); source != "contract" {
		t.Errorf("decisionSource = %q, want contract (a revert is not an outage)", access.Extra["decisionSource"])
	}
	if reason, _ := access.Extra["contractReason"].(string); !strings.Contains(reason, "user not active") {
		t.Errorf("contractReason = %v, want the revert message", access.Extra["contractReason"])
	}
	if result.Verdict != "block" {
		t.Errorf("verdict = %q, want block", result.Verdict)
	}
}

// TestInvalidRoleIsNotOverriddenByContract 本地入参校验已拒绝时，合约放行不能翻转结论。
//
// 这不是假想场景：角色是请求方自报的，合约只看地址。若实现用
// `allowed := canAccess && !rateBlocked` 计算总裁决，合约返回 true 就会把
// canAccess 改写成 true，于是 stage 显示 block、verdict 却是 pass。
func TestInvalidRoleIsNotOverriddenByContract(t *testing.T) {
	chain := newFakeChain(t, true, "")
	r := newEngineWithChain(t, chain.URL)

	w, resp := doRequest(t, r, http.MethodPost, "/api/gateway/access-test", map[string]string{
		"role":      "未定义角色",
		"dataLevel": "L2",
		"action":    "查询",
		"userAddr":  "0x00000000000000000000000000000000000000dd",
	})
	assertSuccess(t, w, resp)

	var result attackTestResponse
	decodeData(t, resp, &result)

	if result.Stages[2].Status != "block" {
		t.Errorf("access-control status = %q, want block (unknown role)", result.Stages[2].Status)
	}
	if result.Verdict != "block" {
		t.Errorf("verdict = %q, want block — it must follow the access-control stage", result.Verdict)
	}
}

// TestChainUnavailableFallsBackToLocalWithVisibleSource 链挂了退回本地，但必须标明来源。
func TestChainUnavailableFallsBackToLocalWithVisibleSource(t *testing.T) {
	// 指向一个已关闭的端口：模拟节点不可达。
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	r := newEngineWithChain(t, deadURL)

	w, resp := doRequest(t, r, http.MethodPost, "/api/gateway/access-test", map[string]string{
		"role":      "风控审核员",
		"dataLevel": "L2",
		"action":    "查询",
	})
	assertSuccess(t, w, resp)

	var result attackTestResponse
	decodeData(t, resp, &result)

	access := result.Stages[2]
	if source, _ := access.Extra["decisionSource"].(string); source != "local-fallback" {
		t.Errorf("decisionSource = %q, want local-fallback", access.Extra["decisionSource"])
	}
	// 本地规则允许，所以仍然放行；但响应里能看出这次没用合约判定。
	if access.Status != "pass" {
		t.Errorf("access-control status = %q, want pass under local fallback", access.Status)
	}
}
