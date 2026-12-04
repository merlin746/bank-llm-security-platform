package contract

import (
	"encoding/hex"
	"fmt"
	"math/big"

	"github.com/chainwise/backend/internal/config"
	"github.com/chainwise/backend/internal/model"
)

// CompliancePolicy 合约的只读函数签名（见 chain/contracts/CompliancePolicy.sol）。
//
//   - currentVersionId 是 public 状态变量，自动生成同名 view getter currentVersionId()；
//   - versions 是 public mapping，getter versions(uint256) 按结构体成员顺序返回
//     (uint256 versionId, string description, bytes32 rulesRootHash,
//     uint256 effectiveTimestamp, address proposer, bool enacted)；
//   - getActiveRuleIds() 返回 string[]。
const (
	sigCurrentVersionID = "currentVersionId()"
	sigVersions         = "versions(uint256)"
	sigGetActiveRuleIDs = "getActiveRuleIds()"
)

type CompliancePolicyClient struct {
	cfg          *config.FiscoConfig
	contractAddr string
	rpc          *rpcClient
}

// NewCompliancePolicyClient 用配置里的节点地址与合约地址构造客户端。
// cfg 为 nil 时返回“未配置”客户端，方法返回 ErrChainUnavailable 而不是 panic。
func NewCompliancePolicyClient(cfg *config.FiscoConfig) *CompliancePolicyClient {
	if cfg == nil {
		return &CompliancePolicyClient{rpc: newRPCClient("")}
	}
	return &CompliancePolicyClient{
		cfg:          cfg,
		contractAddr: cfg.CompliancePolicyContract,
		rpc:          newRPCClient(cfg.NodeEndpoint),
	}
}

// NewCompliancePolicyClientWithEndpoint 允许测试/调用方直接注入节点与合约地址。
func NewCompliancePolicyClientWithEndpoint(endpoint, contractAddr string) *CompliancePolicyClient {
	return &CompliancePolicyClient{
		contractAddr: contractAddr,
		rpc:          newRPCClient(endpoint),
	}
}

func (c *CompliancePolicyClient) ensureReady() error {
	if c == nil {
		return fmt.Errorf("%w: compliance policy client is not initialized", ErrChainUnavailable)
	}
	if c.rpc == nil || c.rpc.endpoint == "" {
		return fmt.Errorf("%w: fisco.node_endpoint is not configured", ErrChainUnavailable)
	}
	if c.contractAddr == "" {
		return fmt.Errorf("%w: fisco.compliance_policy_contract is not configured", ErrChainUnavailable)
	}
	return nil
}

// GetActiveVersion 读取 currentVersionId()，再用 versions(uint256) 取该版本的完整信息。
//
// 合约初始状态 currentVersionId == 0（尚无生效版本），此时返回明确错误而不是
// 伪造一个版本：上层应该知道“链上还没有生效策略”，而不是把零值当策略展示。
func (c *CompliancePolicyClient) GetActiveVersion() (*model.PolicyVersionInfo, error) {
	if err := c.ensureReady(); err != nil {
		return nil, err
	}

	versionID, err := c.currentVersionID()
	if err != nil {
		return nil, fmt.Errorf("get active version: %w", err)
	}
	if versionID == 0 {
		return nil, fmt.Errorf("get active version: contract reports no active policy version (currentVersionId=0)")
	}

	version, err := c.versionByID(versionID)
	if err != nil {
		return nil, fmt.Errorf("get active version: %w", err)
	}
	return version, nil
}

// GetActiveRuleIDs 调用 getActiveRuleIds()，返回当前启用的规则 ID 列表。
// 返回空列表表示“合约里没有启用的规则”，这是合法状态，不是错误。
func (c *CompliancePolicyClient) GetActiveRuleIDs() ([]string, error) {
	if err := c.ensureReady(); err != nil {
		return nil, err
	}

	data, err := encodeCall(keccak256Selector(sigGetActiveRuleIDs))
	if err != nil {
		return nil, fmt.Errorf("get active rule ids: %w", err)
	}
	result, err := c.rpc.ethCall(c.contractAddr, data)
	if err != nil {
		return nil, fmt.Errorf("get active rule ids: %w", err)
	}

	rules, err := decodeStringArray(result)
	if err != nil {
		return nil, fmt.Errorf("get active rule ids: %w", err)
	}
	if rules == nil {
		rules = []string{}
	}
	return rules, nil
}

// GetPolicyForCache 组装缓存结构：活跃版本 + 活跃规则 ID。
func (c *CompliancePolicyClient) GetPolicyForCache() (map[string]interface{}, error) {
	version, err := c.GetActiveVersion()
	if err != nil {
		return nil, err
	}
	rules, err := c.GetActiveRuleIDs()
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"version": version,
		"rules":   rules,
	}, nil
}

// currentVersionID 调用 currentVersionId()，把 uint256 版本号收敛到 uint64。
func (c *CompliancePolicyClient) currentVersionID() (uint64, error) {
	data, err := encodeCall(keccak256Selector(sigCurrentVersionID))
	if err != nil {
		return 0, fmt.Errorf("encode currentVersionId call: %w", err)
	}
	result, err := c.rpc.ethCall(c.contractAddr, data)
	if err != nil {
		return 0, err
	}

	words, err := decodeStaticTuple(result, 1)
	if err != nil {
		return 0, fmt.Errorf("decode currentVersionId: %w", err)
	}
	versionID, err := decodeUint64Word(words[0])
	if err != nil {
		return 0, fmt.Errorf("decode currentVersionId: %w", err)
	}
	return versionID, nil
}

// versionByID 调用 public mapping getter versions(uint256) 并映射到 model.PolicyVersionInfo。
func (c *CompliancePolicyClient) versionByID(versionID uint64) (*model.PolicyVersionInfo, error) {
	arg, err := encodeUint256(new(big.Int).SetUint64(versionID))
	if err != nil {
		return nil, fmt.Errorf("encode versions argument: %w", err)
	}
	data, err := encodeCall(keccak256Selector(sigVersions), arg)
	if err != nil {
		return nil, fmt.Errorf("encode versions call: %w", err)
	}
	result, err := c.rpc.ethCall(c.contractAddr, data)
	if err != nil {
		return nil, err
	}

	return decodePolicyVersion(result, versionID)
}

// decodePolicyVersion 解码 versions(uint256) 的返回值。
//
// 返回元组含动态的 string，因此不能当成纯静态元组：head 有 6 个字，
// 第 1 个字是 description 的偏移量，其余各字直接是值。
func decodePolicyVersion(data []byte, requestedID uint64) (*model.PolicyVersionInfo, error) {
	words, err := decodeStaticTuple(data, 6)
	if err != nil {
		return nil, fmt.Errorf("decode policy version: %w", err)
	}

	versionID, err := decodeUint64Word(words[0])
	if err != nil {
		return nil, fmt.Errorf("decode policy version: versionId: %w", err)
	}
	// 防止节点返回错版本：调用方查的是 vN，拿到的必须是 vN。
	if versionID != requestedID {
		return nil, fmt.Errorf("decode policy version: contract returned version %d, want %d", versionID, requestedID)
	}

	description, err := decodeString(data, 1)
	if err != nil {
		return nil, fmt.Errorf("decode policy version: description: %w", err)
	}
	rootHash, err := decodeBytes32Word(words[2])
	if err != nil {
		return nil, fmt.Errorf("decode policy version: rulesRootHash: %w", err)
	}
	effectiveTimestamp, err := decodeUint64Word(words[3])
	if err != nil {
		return nil, fmt.Errorf("decode policy version: effectiveTimestamp: %w", err)
	}
	// proposer 不在 model.PolicyVersionInfo 中，但解码一次以校验元组结构完整。
	if _, err := decodeAddressWord(words[4]); err != nil {
		return nil, fmt.Errorf("decode policy version: proposer: %w", err)
	}
	enacted, err := decodeBoolWord(words[5])
	if err != nil {
		return nil, fmt.Errorf("decode policy version: enacted: %w", err)
	}

	return &model.PolicyVersionInfo{
		VersionID:          versionID,
		Description:        description,
		RulesRootHash:      "0x" + hex.EncodeToString(rootHash),
		EffectiveTimestamp: effectiveTimestamp,
		Enacted:            enacted,
	}, nil
}
