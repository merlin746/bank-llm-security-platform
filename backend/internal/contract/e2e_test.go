package contract

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"testing"

	"github.com/chainwise/backend/internal/config"
	"github.com/chainwise/backend/internal/model"
)

// ==================== 真实链上联调（可选执行） ====================
//
// 默认跳过：这里要的是"能连到真节点"的证明，而单元测试不能假设有链。
// 需要用真实节点时设置以下环境变量后运行：
//
//	CHAINWISE_CHAIN_E2E=1
//	CHAINWISE_CHAIN_ENDPOINT=http://127.0.0.1:8545
//	CHAINWISE_ACCESS_CONTROL_CONTRACT=0x<已部署的 AccessControl 地址>
//	CHAINWISE_E2E_ADDRESS=0x<已注册且启用的地址>
//
// 仓库不自带节点与部署脚本的依赖，具体的起链 + 部署步骤见 README 的
// 「本机链上联调」一节。
func chainE2EConfig(t *testing.T) (endpoint, contractAddr, address string) {
	t.Helper()

	if os.Getenv("CHAINWISE_CHAIN_E2E") == "" {
		t.Skip("skip: set CHAINWISE_CHAIN_E2E=1 to run against a live node")
	}

	endpoint = os.Getenv("CHAINWISE_CHAIN_ENDPOINT")
	contractAddr = os.Getenv("CHAINWISE_ACCESS_CONTROL_CONTRACT")
	address = os.Getenv("CHAINWISE_E2E_ADDRESS")

	if endpoint == "" || contractAddr == "" || address == "" {
		t.Fatal("CHAINWISE_CHAIN_ENDPOINT / CHAINWISE_ACCESS_CONTROL_CONTRACT / CHAINWISE_E2E_ADDRESS must all be set")
	}
	return endpoint, contractAddr, address
}

// TestChainE2ECheckAccess 用真实节点验证 checkAccess 与 getUserInfo。
func TestChainE2ECheckAccess(t *testing.T) {
	endpoint, contractAddr, address := chainE2EConfig(t)

	client := NewAccessControlClientWithEndpoint(endpoint, contractAddr)

	allowed, reason, err := client.CheckAccess(address, 3)
	if err != nil {
		t.Fatalf("CheckAccess against a live node failed: %v", err)
	}
	if !allowed {
		t.Errorf("CheckAccess(%s, L3) = false (%q), want true for a registered admin", address, reason)
	}

	perm, err := client.GetUserInfo(address)
	if err != nil {
		t.Fatalf("GetUserInfo against a live node failed: %v", err)
	}
	if perm == nil || !perm.Active {
		t.Fatalf("GetUserInfo returned an inactive or nil permission: %+v", perm)
	}
	if perm.Role != 4 {
		t.Errorf("role = %d, want 4 (ADMIN) for the contract owner", perm.Role)
	}
	if perm.MaxAccessLevel != 4 {
		t.Errorf("max_access_level = %d, want 4 (TOP_SECRET)", perm.MaxAccessLevel)
	}
}

// TestChainE2EUnknownUserIsDenied 未注册地址由合约 revert 拒绝。
//
// 这条用例锁住一个容易搞错的边界：revert 是**合约的拒绝**，不是「链不可用」，
// 上层不能把它当成降级信号，否则会把明确的拒绝退回本地规则放行。
func TestChainE2EUnknownUserIsDenied(t *testing.T) {
	endpoint, contractAddr, _ := chainE2EConfig(t)

	client := NewAccessControlClientWithEndpoint(endpoint, contractAddr)

	_, _, err := client.CheckAccess("0x00000000000000000000000000000000000000aa", 2)
	if err == nil {
		t.Fatal("CheckAccess for an unregistered address should fail (contract revert)")
	}
	if errors.Is(err, ErrChainUnavailable) {
		t.Errorf("a revert must not be reported as ErrChainUnavailable: %v", err)
	}
}

// randomAddress 生成一个随机的 20 字节地址，避免与历史运行的状态冲突。
func randomAddress(t *testing.T) string {
	t.Helper()
	buf := make([]byte, 20)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("generate random address failed: %v", err)
	}
	// 置零最高字节：保证地址是一个合法的 20 字节数值，不会变成 0x00... 之外的怪值。
	buf[0] = 0x00
	return "0x" + hex.EncodeToString(buf)
}

// TestChainE2ERegisterUser 用 cast 签名器发一笔真实交易，再读回验证。
//
// 需要额外设置 CHAINWISE_E2E_FROM 为一个**已在节点解锁**的账户地址：
//
//	CHAINWISE_E2E_FROM=0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266   # anvil 默认账户
//
// 这会把 write_signer 配成 unlocked 模式，由节点代签；私钥不进入 Go 进程。
func TestChainE2ERegisterUser(t *testing.T) {
	endpoint, contractAddr, _ := chainE2EConfig(t)

	from := os.Getenv("CHAINWISE_E2E_FROM")
	if from == "" {
		t.Skip("skip write test: set CHAINWISE_E2E_FROM to an unlocked account address")
	}

	cfg := &config.FiscoConfig{
		NodeEndpoint:          endpoint,
		AccessControlContract: contractAddr,
		WriteSigner: config.WriteSignerConfig{
			Mode: config.SignerModeUnlocked,
			From: from,
		},
	}

	signer, err := NewCastSigner(cfg)
	if err != nil {
		t.Fatalf("NewCastSigner failed: %v", err)
	}
	client := NewAccessControlClient(cfg).WithWriteSigner(signer)

	user := randomAddress(t)
	if err := client.RegisterUser(user, model.RoleOperator, model.LevelInternal); err != nil {
		t.Fatalf("RegisterUser on a live chain failed: %v", err)
	}

	perm, err := client.GetUserInfo(user)
	if err != nil {
		t.Fatalf("GetUserInfo after registration failed: %v", err)
	}
	if perm.Role != model.RoleOperator {
		t.Errorf("role = %d, want %d", perm.Role, model.RoleOperator)
	}
	if perm.MaxAccessLevel != model.LevelInternal {
		t.Errorf("max level = %d, want %d", perm.MaxAccessLevel, model.LevelInternal)
	}
	if !perm.Active {
		t.Error("newly registered user should be active")
	}

	// 写完之后，读路径应该能给出裁决：INTERNAL 允许，CONFIDENTIAL 拒绝。
	if ok, _, err := client.CheckAccess(user, int(model.LevelInternal)); err != nil || !ok {
		t.Errorf("CheckAccess(INTERNAL) = %v, %v; want true", ok, err)
	}
	if ok, _, err := client.CheckAccess(user, int(model.LevelConfidential)); err != nil || ok {
		t.Errorf("CheckAccess(CONFIDENTIAL) = %v, %v; want false", ok, err)
	}
}
