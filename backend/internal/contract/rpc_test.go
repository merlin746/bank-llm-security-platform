package contract

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chainwise/backend/internal/model"
)

// TestRPCClientEthCallRequestAndResult 用 AccessControlClient 发一次真实的 eth_call，
// 校验 JSON-RPC 请求体（method / to / data 选择子 / latest），并断言 ABI 响应解析正确。
func TestRPCClientEthCallRequestAndResult(t *testing.T) {
	node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
		return encodeBoolStringResult(t, true, ""), nil
	})
	client := NewAccessControlClientWithEndpoint(node.URL(), testAccessContract)

	allowed, reason, err := client.CheckAccess(testUserAddress, int(model.LevelConfidential))
	if err != nil {
		t.Fatalf("CheckAccess returned error: %v", err)
	}
	if !allowed {
		t.Error("allowed = false, want true")
	}
	if reason != "" {
		t.Errorf("reason = %q, want empty", reason)
	}

	calls := node.Calls()
	if len(calls) != 1 {
		t.Fatalf("node received %d calls, want 1", len(calls))
	}
	call := calls[0]

	if call.JSONRPC != "2.0" {
		t.Errorf("jsonrpc = %q, want 2.0", call.JSONRPC)
	}
	if len(call.ID) == 0 {
		t.Error("request id is missing")
	}
	if call.Method != "eth_call" {
		t.Errorf("method = %q, want eth_call", call.Method)
	}
	if call.To != testAccessContract {
		t.Errorf("to = %q, want %q", call.To, testAccessContract)
	}
	if !bytes.Equal(call.Data[:4], keccak256Selector(sigCheckAccess)) {
		t.Errorf("data selector = %x, want %x", call.Data[:4], keccak256Selector(sigCheckAccess))
	}
	if len(call.Data) != 4+2*abiWordSize {
		t.Fatalf("calldata length = %d, want %d", len(call.Data), 4+2*abiWordSize)
	}

	address, err := decodeAddressWord(call.Data[4 : 4+abiWordSize])
	if err != nil {
		t.Fatalf("decode address argument: %v", err)
	}
	if address != testUserAddress {
		t.Errorf("encoded user = %s, want %s", address, testUserAddress)
	}
	level, err := decodeUint8Word(call.Data[4+abiWordSize:])
	if err != nil {
		t.Fatalf("decode data level argument: %v", err)
	}
	if level != uint8(model.LevelConfidential) {
		t.Errorf("encoded data level = %d, want %d", level, model.LevelConfidential)
	}
}

// TestRPCClientContractErrorIsNotChainUnavailable 合约 revert 是业务失败，
// 不能被归类为“链不可用”，否则上层会把它当成可重试的可用性故障。
func TestRPCClientContractErrorIsNotChainUnavailable(t *testing.T) {
	node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
		return "", &rpcError{
			Code:    -32000,
			Message: "execution reverted: AccessControl: user not active",
		}
	})
	client := newRPCClient(node.URL())

	_, err := client.ethCall(testAccessContract, []byte{0x01, 0x02, 0x03, 0x04})
	if err == nil {
		t.Fatal("ethCall should return an error for a JSON-RPC error response")
	}
	if errors.Is(err, ErrChainUnavailable) {
		t.Errorf("contract revert must not be reported as ErrChainUnavailable: %v", err)
	}
	var rpcErr *rpcError
	if !errors.As(err, &rpcErr) {
		t.Fatalf("error type = %T, want *rpcError", err)
	}
	if rpcErr.Code != -32000 {
		t.Errorf("rpc error code = %d, want -32000", rpcErr.Code)
	}
	if !strings.Contains(err.Error(), "execution reverted") {
		t.Errorf("error = %q, want it to contain the revert message", err)
	}
}

func TestRPCClientHTTPStatusError(t *testing.T) {
	srv := newRawServer(t, http.StatusBadGateway, "bad gateway")
	client := newRPCClient(srv.URL)

	_, err := client.ethCall(testAccessContract, []byte{0x01, 0x02, 0x03, 0x04})
	if err == nil {
		t.Fatal("ethCall should fail when the node returns HTTP 502")
	}
	if !strings.Contains(err.Error(), "HTTP 502") {
		t.Errorf("error = %q, want it to mention HTTP 502", err)
	}
}

func TestRPCClientMalformedJSON(t *testing.T) {
	srv := newRawServer(t, http.StatusOK, `{"jsonrpc":`)
	client := newRPCClient(srv.URL)

	_, err := client.ethCall(testAccessContract, []byte{0x01, 0x02, 0x03, 0x04})
	if err == nil {
		t.Fatal("ethCall should fail on malformed JSON")
	}
	if !strings.Contains(err.Error(), "decode response") {
		t.Errorf("error = %q, want a JSON decode error", err)
	}
}

func TestRPCClientMissingResult(t *testing.T) {
	srv := newRawServer(t, http.StatusOK, `{"jsonrpc":"2.0","id":1}`)
	client := newRPCClient(srv.URL)

	_, err := client.ethCall(testAccessContract, []byte{0x01, 0x02, 0x03, 0x04})
	if err == nil {
		t.Fatal("ethCall should fail when the response has neither result nor error")
	}
	if !strings.Contains(err.Error(), "neither result nor error") {
		t.Errorf("error = %q, want missing-result error", err)
	}
}

func TestRPCClientInvalidHexResult(t *testing.T) {
	srv := newRawServer(t, http.StatusOK, `{"jsonrpc":"2.0","id":1,"result":"0xzz"}`)
	client := newRPCClient(srv.URL)

	_, err := client.ethCall(testAccessContract, []byte{0x01, 0x02, 0x03, 0x04})
	if err == nil {
		t.Fatal("ethCall should fail when result is not valid hex")
	}
	if !strings.Contains(err.Error(), "not valid hex") {
		t.Errorf("error = %q, want invalid-hex error", err)
	}
}

// TestRPCClientUnreachable 节点关闭后，所有网络错误都必须包装 ErrChainUnavailable。
func TestRPCClientUnreachable(t *testing.T) {
	node := newFakeNode(t, func(call fakeNodeCall) (string, *rpcError) {
		return "0x", nil
	})
	node.Close()

	client := newRPCClient(node.URL())
	_, err := client.ethCall(testAccessContract, []byte{0x01, 0x02, 0x03, 0x04})
	if err == nil {
		t.Fatal("ethCall should fail when the node is unreachable")
	}
	if !errors.Is(err, ErrChainUnavailable) {
		t.Errorf("error = %v, want it to wrap ErrChainUnavailable", err)
	}
}

func TestRPCClientUnconfiguredEndpoint(t *testing.T) {
	var nilClient *rpcClient
	if _, err := nilClient.ethCall(testAccessContract, nil); !errors.Is(err, ErrChainUnavailable) {
		t.Errorf("nil client error = %v, want ErrChainUnavailable", err)
	}

	blank := newRPCClient("   ")
	if _, err := blank.ethCall(testAccessContract, nil); !errors.Is(err, ErrChainUnavailable) {
		t.Errorf("blank endpoint error = %v, want ErrChainUnavailable", err)
	}
}

func TestRPCClientEmptyContractAddress(t *testing.T) {
	client := newRPCClient("http://127.0.0.1:1")
	if _, err := client.ethCall("", nil); err == nil {
		t.Fatal("ethCall should reject an empty contract address")
	}
}

func TestRPCClientTimeoutConfigured(t *testing.T) {
	if got := newRPCClient("http://127.0.0.1:8545").http.Timeout; got != rpcTimeout {
		t.Errorf("http client timeout = %v, want %v", got, rpcTimeout)
	}
}

// newRawServer 起一个固定返回指定状态码/响应体的假节点，用于模拟协议层故障。
func newRawServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}
