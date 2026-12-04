package contract

import (
	"errors"
	"os"
	"testing"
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
