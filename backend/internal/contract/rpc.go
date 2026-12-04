package contract

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// ErrChainUnavailable 表示“链不可用”：节点未配置、网络不可达、连接/读响应失败。
//
// 上层（api）应当用 errors.Is(err, ErrChainUnavailable) 把“链暂时不可用”
// 与“合约明确拒绝/返回 revert”区分开：前者可以降级或返回 503，后者是业务结论。
var ErrChainUnavailable = errors.New("chain unavailable")

const (
	// rpcTimeout 是单次 eth_call 的超时。读权限/策略属于在线校验，
	// 超过这个时间宁可快速失败，也不能把请求线程长期挂住。
	rpcTimeout = 3 * time.Second

	// rpcMaxResponseBytes 限制响应体大小，避免异常节点返回超大响应耗尽内存。
	rpcMaxResponseBytes = 4 << 20 // 4 MiB
)

// rpcClient 是最小化的 JSON-RPC 2.0 客户端，只实现 eth_call。
//
// 之所以自己用 net/http 拼 JSON-RPC，而不是引入 go-ethereum / FISCO Go-SDK：
// 本环境不允许新增模块依赖，而 eth_call 的协议本身只有“POST 一个 JSON”这么简单。
// 写交易则不同，需要 secp256k1 签名，故写接口保持 not implemented（见 access_control.go）。
type rpcClient struct {
	endpoint string
	http     *http.Client
	nextID   atomic.Uint64
}

// newRPCClient 创建只读 RPC 客户端。endpoint 为空时客户端仍可用，
// 但每次调用都会返回包装了 ErrChainUnavailable 的错误。
func newRPCClient(endpoint string) *rpcClient {
	return &rpcClient{
		endpoint: strings.TrimSpace(endpoint),
		http:     &http.Client{Timeout: rpcTimeout},
	}
}

type rpcRequest struct {
	JSONRPC string        `json:"jsonrpc"`
	ID      uint64        `json:"id"`
	Method  string        `json:"method"`
	Params  []interface{} `json:"params"`
}

// ethCallParams 是 eth_call 的交易对象。只读调用只需要 to + data。
type ethCallParams struct {
	To   string `json:"to"`
	Data string `json:"data"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

// rpcError 对应 JSON-RPC 的 error 对象。
//
// 合约 revert 在 FISCO BCOS / geth 上通常表现为 HTTP 200 + error 字段
// （code 多为 -32000，message 形如 "execution reverted: ..."），
// 因此它不能被归入 ErrChainUnavailable——链是通的，是合约拒绝了这次调用。
type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	if e == nil {
		return "rpc error"
	}
	if len(e.Data) > 0 && string(e.Data) != "null" {
		return fmt.Sprintf("rpc error %d: %s (data: %s)", e.Code, e.Message, string(e.Data))
	}
	return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message)
}

// ethCall 调用节点的 eth_call，返回 ABI 编码的原始返回值（已去掉 0x 并解码）。
//
// 错误分类：
//   - endpoint 为空、网络错误、读响应失败 → 包装 ErrChainUnavailable；
//   - HTTP 非 200、响应不是 JSON、缺少 result → 普通错误（节点有问题，但不属于“不可达”）；
//   - result.error 非空 → *rpcError（合约 revert 等业务失败）。
func (c *rpcClient) ethCall(to string, data []byte) ([]byte, error) {
	if c == nil || c.endpoint == "" {
		return nil, fmt.Errorf("%w: fisco node endpoint is not configured", ErrChainUnavailable)
	}
	if strings.TrimSpace(to) == "" {
		return nil, fmt.Errorf("rpc eth_call: contract address is empty")
	}

	body, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      c.nextID.Add(1),
		Method:  "eth_call",
		Params: []interface{}{
			ethCallParams{
				To:   to,
				Data: "0x" + hex.EncodeToString(data),
			},
			"latest",
		},
	})
	if err != nil {
		return nil, fmt.Errorf("rpc eth_call: encode request: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("rpc eth_call: build request for %q: %w", c.endpoint, err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: eth_call to %s failed: %v", ErrChainUnavailable, c.endpoint, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, rpcMaxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read eth_call response from %s: %v", ErrChainUnavailable, c.endpoint, err)
	}
	if len(respBody) > rpcMaxResponseBytes {
		return nil, fmt.Errorf("rpc eth_call: node %s returned more than %d bytes", c.endpoint, rpcMaxResponseBytes)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("rpc eth_call: node %s returned HTTP %d: %s",
			c.endpoint, resp.StatusCode, truncateForError(respBody))
	}

	var rpcResp rpcResponse
	if err := json.Unmarshal(respBody, &rpcResp); err != nil {
		return nil, fmt.Errorf("rpc eth_call: decode response from %s: %w (body: %s)",
			c.endpoint, err, truncateForError(respBody))
	}

	if rpcResp.Error != nil {
		return nil, rpcResp.Error
	}
	if len(rpcResp.Result) == 0 || string(rpcResp.Result) == "null" {
		return nil, fmt.Errorf("rpc eth_call: node %s returned neither result nor error", c.endpoint)
	}

	var resultHex string
	if err := json.Unmarshal(rpcResp.Result, &resultHex); err != nil {
		return nil, fmt.Errorf("rpc eth_call: result is not a hex string: %w", err)
	}
	if !strings.HasPrefix(resultHex, "0x") && !strings.HasPrefix(resultHex, "0X") {
		return nil, fmt.Errorf("rpc eth_call: result %q is not 0x-prefixed", truncateString(resultHex, 64))
	}

	result, err := hex.DecodeString(resultHex[2:])
	if err != nil {
		return nil, fmt.Errorf("rpc eth_call: result is not valid hex: %w", err)
	}
	return result, nil
}

// truncateForError 把响应体截断到适合放进错误信息的长度。
func truncateForError(body []byte) string {
	return truncateString(strings.TrimSpace(string(body)), 256)
}

// truncateString 按字节截断字符串，避免把超大节点响应原样写进日志/错误。
func truncateString(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
