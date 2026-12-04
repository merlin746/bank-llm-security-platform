package contract

import (
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// 测试里共用的合约地址与用户地址。
const (
	testAccessContract     = "0x00000000000000000000000000000000000000aa"
	testComplianceContract = "0x00000000000000000000000000000000000000bb"
	testUserAddress        = "0x1111111111111111111111111111111111111111"
)

// fakeNodeCall 是假节点收到的一次 eth_call，供测试断言请求内容。
type fakeNodeCall struct {
	JSONRPC string
	ID      json.RawMessage
	Method  string
	To      string
	Data    []byte
}

// Selector 返回 calldata 的前 4 字节（函数选择子）。
func (c fakeNodeCall) Selector() [4]byte {
	var sel [4]byte
	copy(sel[:], c.Data)
	return sel
}

// fakeNode 是一个只实现 eth_call 的 JSON-RPC 2.0 假节点。
//
// 用它可以在没有链节点、没有 forge 的环境里做端到端验证：
// 客户端发出的 HTTP 请求会被完整记录，响应则由测试构造的 ABI 字节返回。
type fakeNode struct {
	t       *testing.T
	handler func(fakeNodeCall) (string, *rpcError)

	mu    sync.Mutex
	calls []fakeNodeCall
	srv   *httptest.Server
}

func newFakeNode(t *testing.T, handler func(fakeNodeCall) (string, *rpcError)) *fakeNode {
	t.Helper()
	node := &fakeNode{t: t, handler: handler}
	node.srv = httptest.NewServer(http.HandlerFunc(node.serveHTTP))
	t.Cleanup(node.srv.Close)
	return node
}

func (n *fakeNode) URL() string {
	return n.srv.URL
}

// Close 用于模拟“节点不可达”。
func (n *fakeNode) Close() {
	n.srv.Close()
}

// Calls 返回已收到请求的快照。
func (n *fakeNode) Calls() []fakeNodeCall {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]fakeNodeCall, len(n.calls))
	copy(out, n.calls)
	return out
}

func (n *fakeNode) serveHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	var req struct {
		JSONRPC string            `json:"jsonrpc"`
		ID      json.RawMessage   `json:"id"`
		Method  string            `json:"method"`
		Params  []json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		n.t.Errorf("fake node: request is not valid JSON: %v", err)
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}

	if req.Method != "eth_call" {
		n.t.Errorf("fake node: method = %q, want eth_call", req.Method)
	}
	if len(req.Params) != 2 {
		n.t.Errorf("fake node: params length = %d, want 2", len(req.Params))
		http.Error(w, "bad params", http.StatusBadRequest)
		return
	}

	var callParams struct {
		To   string `json:"to"`
		Data string `json:"data"`
	}
	if err := json.Unmarshal(req.Params[0], &callParams); err != nil {
		n.t.Errorf("fake node: params[0] is not a call object: %v", err)
		http.Error(w, "bad params", http.StatusBadRequest)
		return
	}
	var blockTag string
	if err := json.Unmarshal(req.Params[1], &blockTag); err != nil {
		n.t.Errorf("fake node: params[1] is not a string: %v", err)
	}
	if blockTag != "latest" {
		n.t.Errorf("fake node: block tag = %q, want latest", blockTag)
	}

	callData, err := hex.DecodeString(strings.TrimPrefix(callParams.Data, "0x"))
	if err != nil {
		n.t.Errorf("fake node: call data is not valid hex: %v", err)
	}

	call := fakeNodeCall{
		JSONRPC: req.JSONRPC,
		ID:      req.ID,
		Method:  req.Method,
		To:      callParams.To,
		Data:    callData,
	}
	n.mu.Lock()
	n.calls = append(n.calls, call)
	n.mu.Unlock()

	result, rpcErr := n.handler(call)

	resp := map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      req.ID,
	}
	if rpcErr != nil {
		resp["error"] = rpcErr
	} else {
		resp["result"] = result
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		n.t.Errorf("fake node: write response: %v", err)
	}
}

// selectorOf 返回签名的 4 字节选择子（测试里用于和请求 calldata 比对）。
func selectorOf(sig string) [4]byte {
	var sel [4]byte
	copy(sel[:], keccak256Selector(sig))
	return sel
}

// hexResult 把 ABI 字节编码成 JSON-RPC 的 0x 十六进制结果。
func hexResult(data []byte) string {
	return "0x" + hex.EncodeToString(data)
}

// encodeBoolStringResult 构造 checkAccess 的返回值 (bool, string)。
func encodeBoolStringResult(t *testing.T, allowed bool, reason string) string {
	t.Helper()
	data, err := encodeArgs(staticArg(encodeBool(allowed)), dynamicArg(encodeString(reason)))
	if err != nil {
		t.Fatalf("encode (bool,string) result: %v", err)
	}
	return hexResult(data)
}

// encodeStaticWordsResult 把若干个 32 字节字拼成静态返回值元组。
func encodeStaticWordsResult(t *testing.T, words ...[]byte) string {
	t.Helper()
	data := make([]byte, 0, len(words)*abiWordSize)
	for i, word := range words {
		if len(word) != abiWordSize {
			t.Fatalf("result word %d is %d bytes, want %d", i, len(word), abiWordSize)
		}
		data = append(data, word...)
	}
	return hexResult(data)
}
