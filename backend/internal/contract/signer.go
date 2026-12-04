package contract

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/chainwise/backend/internal/config"
)

// ==================== 合约写交易 ====================
//
// 读路径（eth_call）用标准库就能实现；写路径绕不过 secp256k1 交易签名，
// 而标准库没有，引入 go-ethereum / FISCO Go-SDK 又会打破"零链 SDK 依赖"的约束。
//
// 因此这里把签名交给外部工具（foundry 的 cast）：Go 只负责拼调用、广播、解析回执。
// 好处是写交易真的上链、可验证；代价是多一个运行时依赖（cast 必须在 PATH 里），
// 以及私钥权限落在 cast 进程上——所以优先用 unlocked 模式（节点代签，不碰私钥）。

// TxReceipt 是一条已上链交易的凭证。
type TxReceipt struct {
	Hash        string `json:"hash"`
	Status      uint64 `json:"status"`
	BlockNumber uint64 `json:"block_number"`
}

// ErrSignerUnavailable 表示"没有可用的签名器"，属于配置缺失而不是业务失败。
//
// 调用方必须把它与合约 revert 区分开：前者是依赖不可用（503），
// 后者是链上明确的拒绝。混为一谈会让"没配签名器"看起来像"合约拒绝"。
var ErrSignerUnavailable = errors.New("write signer unavailable")

// WriteSigner 是合约写交易的签名与广播器。
type WriteSigner interface {
	// Send 调用 to 合约的 signature 函数并等待回执。
	Send(to, signature string, args ...string) (*TxReceipt, error)
}

// commandRunner 抽出"执行外部命令"，让测试不必真的调用 cast。
type commandRunner func(ctx context.Context, name string, args ...string) (stdout []byte, stderr []byte, err error)

// CastSigner 通过 foundry 的 cast 发送交易。
type CastSigner struct {
	mode          string
	castPath      string
	rpcURL        string
	from          string
	privateKeyEnv string
	timeout       time.Duration
	run           commandRunner
}

// NewCastSigner 按配置构造签名器。
//
// 未配置（mode 为空）时返回 ErrSignerUnavailable：写交易默认关闭，
// 让"没配签名器"显式失败，比静默跳过更能避免"以为上链了其实没上"。
func NewCastSigner(cfg *config.FiscoConfig) (*CastSigner, error) {
	if cfg == nil {
		return nil, fmt.Errorf("%w: fisco config is nil", ErrSignerUnavailable)
	}

	ws := cfg.WriteSigner
	if ws.Mode == "" {
		return nil, fmt.Errorf("%w: fisco.write_signer.mode is empty (write transactions disabled)", ErrSignerUnavailable)
	}

	castPath := ws.CastPath
	if castPath == "" {
		castPath = "cast"
	}
	rpcURL := ws.RPCURL
	if rpcURL == "" {
		rpcURL = cfg.NodeEndpoint
	}
	if rpcURL == "" {
		return nil, fmt.Errorf("%w: neither fisco.write_signer.rpc_url nor fisco.node_endpoint is configured", ErrSignerUnavailable)
	}

	switch ws.Mode {
	case config.SignerModeUnlocked:
		if ws.From == "" {
			return nil, fmt.Errorf("%w: fisco.write_signer.from is required in unlocked mode", ErrSignerUnavailable)
		}
	case config.SignerModePrivateKey:
		if ws.PrivateKeyEnv == "" {
			return nil, fmt.Errorf("%w: fisco.write_signer.private_key_env is required in private-key mode", ErrSignerUnavailable)
		}
	default:
		return nil, fmt.Errorf("%w: unknown fisco.write_signer.mode %q (want %q or %q)",
			ErrSignerUnavailable, ws.Mode, config.SignerModeUnlocked, config.SignerModePrivateKey)
	}

	return &CastSigner{
		mode:          ws.Mode,
		castPath:      castPath,
		rpcURL:        rpcURL,
		from:          ws.From,
		privateKeyEnv: ws.PrivateKeyEnv,
		timeout:       60 * time.Second,
		run:           runCommand,
	}, nil
}

// runCommand 是默认的命令执行实现：只取 stdout，失败时把 stderr 带进错误信息。
func runCommand(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil && (errors.Is(err, exec.ErrNotFound) ||
		strings.Contains(err.Error(), "executable file not found")) {
		// cast 不存在 / 不在 PATH：这是缺依赖，不是交易失败。
		return nil, nil, fmt.Errorf("%w: %q is not available: %v", ErrSignerUnavailable, name, err)
	}
	return []byte(stdout.String()), []byte(stderr.String()), err
}

// Send 构造 cast send 调用并解析回执。
func (s *CastSigner) Send(to, signature string, args ...string) (*TxReceipt, error) {
	if s == nil {
		return nil, fmt.Errorf("%w: signer is nil", ErrSignerUnavailable)
	}
	if to == "" {
		return nil, errors.New("send: contract address is empty")
	}
	if signature == "" {
		return nil, errors.New("send: function signature is empty")
	}

	argv := []string{"send", to, signature}
	argv = append(argv, args...)
	argv = append(argv, "--rpc-url", s.rpcURL, "--json")

	switch s.mode {
	case config.SignerModeUnlocked:
		// --unlocked 让节点用自己已解锁的账户签名：私钥不进 Go 进程。
		argv = append(argv, "--unlocked", "--from", s.from)
	case config.SignerModePrivateKey:
		key := os.Getenv(s.privateKeyEnv)
		if key == "" {
			return nil, fmt.Errorf("%w: environment variable %s is empty", ErrSignerUnavailable, s.privateKeyEnv)
		}
		argv = append(argv, "--private-key", key)
	default:
		return nil, fmt.Errorf("%w: unknown signer mode %q", ErrSignerUnavailable, s.mode)
	}

	ctx, cancel := context.WithTimeout(context.Background(), s.timeout)
	defer cancel()

	stdout, stderr, err := s.run(ctx, s.castPath, argv...)
	if err != nil {
		detail := strings.TrimSpace(string(stderr))
		if detail == "" {
			detail = strings.TrimSpace(string(stdout))
		}
		if errors.Is(err, ErrSignerUnavailable) {
			return nil, err
		}
		return nil, fmt.Errorf("cast send failed: %w: %s", err, truncateForError([]byte(detail)))
	}

	receipt, perr := parseCastReceipt(stdout)
	if perr != nil {
		return nil, perr
	}
	if receipt.Status != 1 {
		return nil, fmt.Errorf("transaction reverted on chain (tx=%s, status=%d)", receipt.Hash, receipt.Status)
	}
	return receipt, nil
}

// castReceiptJSON 对应 cast send --json 的输出字段。
type castReceiptJSON struct {
	TransactionHash string `json:"transactionHash"`
	Status          string `json:"status"`
	BlockNumber     string `json:"blockNumber"`
}

// parseCastReceipt 解析 cast 的回执 JSON。
func parseCastReceipt(raw []byte) (*TxReceipt, error) {
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return nil, errors.New("cast returned an empty receipt")
	}

	// cast 正常输出单行 JSON；若前面混入诊断信息，从第一个 '{' 开始解析。
	if start := strings.Index(text, "{"); start >= 0 {
		text = text[start:]
	} else {
		return nil, fmt.Errorf("cast returned no JSON receipt: %s", truncateForError([]byte(text)))
	}

	var parsed castReceiptJSON
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		return nil, fmt.Errorf("decode cast receipt: %w", err)
	}
	if parsed.TransactionHash == "" {
		return nil, errors.New("cast receipt has no transactionHash")
	}

	receipt := &TxReceipt{Hash: parsed.TransactionHash, Status: 1}
	if parsed.Status != "" {
		status, err := strconv.ParseUint(strings.TrimPrefix(parsed.Status, "0x"), 16, 64)
		if err != nil {
			return nil, fmt.Errorf("decode receipt status %q: %w", parsed.Status, err)
		}
		receipt.Status = status
	}
	if parsed.BlockNumber != "" {
		if block, err := strconv.ParseUint(strings.TrimPrefix(parsed.BlockNumber, "0x"), 16, 64); err == nil {
			receipt.BlockNumber = block
		}
	}
	return receipt, nil
}
