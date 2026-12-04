package contract

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/chainwise/backend/internal/config"
)

// ==================== 写交易签名器（cast） ====================

const (
	testRPC      = "http://127.0.0.1:8545"
	testContract = "0x5FbDB2315678afecb367f032d93F642f64180aa3"
	testFrom     = "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266"
)

func fiscoCfgWithSigner(ws config.WriteSignerConfig) *config.FiscoConfig {
	return &config.FiscoConfig{
		NodeEndpoint: testRPC,
		WriteSigner:  ws,
	}
}

// TestNewCastSignerValidation 配置不全时必须返回 ErrSignerUnavailable，而不是半残的签名器。
func TestNewCastSignerValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  *config.FiscoConfig
	}{
		{"nil config", nil},
		{"empty mode", fiscoCfgWithSigner(config.WriteSignerConfig{})},
		{"unlocked without from", fiscoCfgWithSigner(config.WriteSignerConfig{Mode: config.SignerModeUnlocked})},
		{"private-key without env", fiscoCfgWithSigner(config.WriteSignerConfig{Mode: config.SignerModePrivateKey})},
		{"unknown mode", fiscoCfgWithSigner(config.WriteSignerConfig{Mode: "ledger"})},
		{"no rpc url", &config.FiscoConfig{WriteSigner: config.WriteSignerConfig{Mode: config.SignerModeUnlocked, From: testFrom}}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			signer, err := NewCastSigner(tc.cfg)
			if signer != nil {
				t.Errorf("signer = %+v, want nil", signer)
			}
			if !errors.Is(err, ErrSignerUnavailable) {
				t.Errorf("error = %v, want ErrSignerUnavailable", err)
			}
		})
	}
}

// TestCastSignerUnlockedMode 校验 cast 命令的参数形状（不真的调用 cast）。
func TestCastSignerUnlockedMode(t *testing.T) {
	signer, err := NewCastSigner(fiscoCfgWithSigner(config.WriteSignerConfig{
		Mode:     config.SignerModeUnlocked,
		CastPath: "cast",
		From:     testFrom,
	}))
	if err != nil {
		t.Fatalf("NewCastSigner failed: %v", err)
	}

	var gotName string
	var gotArgs []string
	signer.run = func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		gotName = name
		gotArgs = args
		return []byte(`{"transactionHash":"0xdeadbeef","status":"0x1","blockNumber":"0x2"}`), nil, nil
	}

	receipt, err := signer.Send(testContract, sigRegisterUser, "0x00000000000000000000000000000000000000a1", "2", "2")
	if err != nil {
		t.Fatalf("Send failed: %v", err)
	}

	if gotName != "cast" {
		t.Errorf("executable = %q, want cast", gotName)
	}
	joined := strings.Join(gotArgs, " ")
	for _, want := range []string{
		"send", testContract, sigRegisterUser,
		"0x00000000000000000000000000000000000000a1", "--rpc-url " + testRPC,
		"--json", "--unlocked", "--from " + testFrom,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("cast args %q missing %q", joined, want)
		}
	}
	if receipt.Hash != "0xdeadbeef" || receipt.Status != 1 || receipt.BlockNumber != 2 {
		t.Errorf("receipt = %+v, want hash/status/block parsed", receipt)
	}
}

// TestCastSignerPrivateKeyMode 私钥从环境变量读取，不进配置文件。
func TestCastSignerPrivateKeyMode(t *testing.T) {
	const envName = "CHAINWISE_TEST_KEY"
	t.Setenv(envName, "0xkey-from-env")

	signer, err := NewCastSigner(fiscoCfgWithSigner(config.WriteSignerConfig{
		Mode:          config.SignerModePrivateKey,
		PrivateKeyEnv: envName,
	}))
	if err != nil {
		t.Fatalf("NewCastSigner failed: %v", err)
	}

	var gotArgs []string
	signer.run = func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		gotArgs = args
		return []byte(`{"transactionHash":"0x01","status":"0x1"}`), nil, nil
	}

	if _, err := signer.Send(testContract, sigRegisterUser, "0x00000000000000000000000000000000000000a1", "2", "2"); err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	joined := strings.Join(gotArgs, " ")
	if !strings.Contains(joined, "--private-key 0xkey-from-env") {
		t.Errorf("cast args %q should carry the key from %s", joined, envName)
	}
	if strings.Contains(joined, "--unlocked") {
		t.Error("private-key mode must not pass --unlocked")
	}
}

// TestCastSignerMissingKeyEnv 环境变量为空时明确失败。
func TestCastSignerMissingKeyEnv(t *testing.T) {
	signer, err := NewCastSigner(fiscoCfgWithSigner(config.WriteSignerConfig{
		Mode:          config.SignerModePrivateKey,
		PrivateKeyEnv: "CHAINWISE_TEST_KEY_ABSENT",
	}))
	if err != nil {
		t.Fatalf("NewCastSigner failed: %v", err)
	}
	signer.run = func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		t.Fatal("cast must not be invoked without a key")
		return nil, nil, nil
	}

	if _, err := signer.Send(testContract, sigRegisterUser, "0x01", "2", "2"); !errors.Is(err, ErrSignerUnavailable) {
		t.Errorf("error = %v, want ErrSignerUnavailable", err)
	}
}

// TestCastSignerReverted 回执 status=0 表示链上回滚，必须当失败。
func TestCastSignerReverted(t *testing.T) {
	signer, _ := NewCastSigner(fiscoCfgWithSigner(config.WriteSignerConfig{
		Mode: config.SignerModeUnlocked,
		From: testFrom,
	}))
	signer.run = func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		return []byte(`{"transactionHash":"0x02","status":"0x0"}`), nil, nil
	}

	_, err := signer.Send(testContract, sigRegisterUser, "0x01", "2", "2")
	if err == nil || !strings.Contains(err.Error(), "reverted") {
		t.Errorf("error = %v, want a reverted-transaction error", err)
	}
}

// TestCastSignerBinaryMissing cast 不存在时应归为 ErrSignerUnavailable（依赖缺失）。
func TestCastSignerBinaryMissing(t *testing.T) {
	signer, _ := NewCastSigner(fiscoCfgWithSigner(config.WriteSignerConfig{
		Mode: config.SignerModeUnlocked,
		From: testFrom,
	}))
	signer.run = func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		return nil, nil, ErrSignerUnavailable
	}

	if _, err := signer.Send(testContract, sigRegisterUser, "0x01", "2", "2"); !errors.Is(err, ErrSignerUnavailable) {
		t.Errorf("error = %v, want ErrSignerUnavailable", err)
	}
}

// TestParseCastReceipt 回执解析的边界：空输出、无 JSON、非法状态码。
func TestParseCastReceipt(t *testing.T) {
	if _, err := parseCastReceipt(nil); err == nil {
		t.Error("empty receipt should fail")
	}
	if _, err := parseCastReceipt([]byte("not json at all")); err == nil {
		t.Error("non-JSON receipt should fail")
	}
	if _, err := parseCastReceipt([]byte(`{"status":"0x1"}`)); err == nil {
		t.Error("receipt without transactionHash should fail")
	}
	if _, err := parseCastReceipt([]byte(`{"transactionHash":"0x01","status":"zz"}`)); err == nil {
		t.Error("invalid status should fail")
	}

	receipt, err := parseCastReceipt([]byte(`{"transactionHash":"0x01","status":"0x1","blockNumber":"0x10"}`))
	if err != nil {
		t.Fatalf("valid receipt failed: %v", err)
	}
	if receipt.BlockNumber != 16 {
		t.Errorf("block = %d, want 16", receipt.BlockNumber)
	}
}
