package contract

import (
	"fmt"

	"github.com/chainwise/backend/internal/config"
	"github.com/chainwise/backend/internal/model"
)

// AccessControl 合约的只读函数签名。必须与 chain/contracts/AccessControl.sol 严格一致：
// Solidity 的 enum（Role / DataLevel）在 ABI 中的规范类型是 uint8，
// 所以签名里写 uint8 而不是 Role/DataLevel，写错会算出错误的选择子。
const (
	sigCheckAccess = "checkAccess(address,uint8)"
	sigGetUserInfo = "getUserInfo(address)"
)

type AccessControlClient struct {
	cfg          *config.FiscoConfig
	contractAddr string
	rpc          *rpcClient
}

// NewAccessControlClient 用配置里的节点地址与合约地址构造客户端。
//
// cfg 为 nil 时返回一个“未配置”的客户端而不是 panic：上层测试会用 nil 客户端
// 构造 Handler，此时方法应返回 ErrChainUnavailable，而不是伪造一个成功结果。
func NewAccessControlClient(cfg *config.FiscoConfig) *AccessControlClient {
	if cfg == nil {
		return &AccessControlClient{rpc: newRPCClient("")}
	}
	return &AccessControlClient{
		cfg:          cfg,
		contractAddr: cfg.AccessControlContract,
		rpc:          newRPCClient(cfg.NodeEndpoint),
	}
}

// NewAccessControlClientWithEndpoint 允许测试/调用方直接注入节点与合约地址，
// 无需构造 config.FiscoConfig（也便于用 httptest 假节点做端到端验证）。
func NewAccessControlClientWithEndpoint(endpoint, contractAddr string) *AccessControlClient {
	return &AccessControlClient{
		contractAddr: contractAddr,
		rpc:          newRPCClient(endpoint),
	}
}

// ensureReady 检查发起 eth_call 的必要配置是否齐备。
//
// 这些情况都归入 ErrChainUnavailable：调用方需要知道“现在问不到链”，
// 而不是收到一个看起来像业务拒绝的 false。
func (c *AccessControlClient) ensureReady() error {
	if c == nil {
		return fmt.Errorf("%w: access control client is not initialized", ErrChainUnavailable)
	}
	if c.rpc == nil || c.rpc.endpoint == "" {
		return fmt.Errorf("%w: fisco.node_endpoint is not configured", ErrChainUnavailable)
	}
	if c.contractAddr == "" {
		return fmt.Errorf("%w: fisco.access_control_contract is not configured", ErrChainUnavailable)
	}
	return nil
}

// CheckAccess 调用链上 checkAccess(address,uint8)，返回合约给出的 (allowed, reason)。
//
// 真实语义由合约决定：
//   - 用户未启用时合约 revert（onlyActiveUser）；
//   - 角色为 NONE 或密级超限时返回 (false, reason)；
//   - 通过时返回 (true, "")。
//
// 注意：节点不可用/未配置时返回错误（errors.Is(err, ErrChainUnavailable)），
// 绝不返回 true——“问不到链就放行”是最危险的失败模式。
func (c *AccessControlClient) CheckAccess(userAddr string, dataLevel int) (bool, string, error) {
	if err := c.ensureReady(); err != nil {
		return false, "", err
	}
	if dataLevel < 0 || dataLevel > 255 {
		return false, "", fmt.Errorf("check access: data level %d is outside uint8 range", dataLevel)
	}

	addrWord, err := encodeAddress(userAddr)
	if err != nil {
		return false, "", fmt.Errorf("check access: %w", err)
	}
	data, err := encodeCall(keccak256Selector(sigCheckAccess), addrWord, encodeUint8(uint8(dataLevel)))
	if err != nil {
		return false, "", fmt.Errorf("check access: %w", err)
	}

	result, err := c.rpc.ethCall(c.contractAddr, data)
	if err != nil {
		return false, "", fmt.Errorf("check access: %w", err)
	}

	// returns (bool allowed, string memory reason)：第 0 字是 bool，第 1 字是 string 偏移。
	allowedWord, err := abiWord(result, 0)
	if err != nil {
		return false, "", fmt.Errorf("check access: decode allowed flag: %w", err)
	}
	allowed, err := decodeBoolWord(allowedWord)
	if err != nil {
		return false, "", fmt.Errorf("check access: decode allowed flag: %w", err)
	}
	reason, err := decodeString(result, 1)
	if err != nil {
		return false, "", fmt.Errorf("check access: decode reason: %w", err)
	}

	return allowed, reason, nil
}

// GetUserInfo 调用链上 getUserInfo(address)，返回 (Role, DataLevel, bool) 的映射。
func (c *AccessControlClient) GetUserInfo(userAddr string) (*model.UserPermission, error) {
	if err := c.ensureReady(); err != nil {
		return nil, err
	}

	addrWord, err := encodeAddress(userAddr)
	if err != nil {
		return nil, fmt.Errorf("get user info: %w", err)
	}
	data, err := encodeCall(keccak256Selector(sigGetUserInfo), addrWord)
	if err != nil {
		return nil, fmt.Errorf("get user info: %w", err)
	}

	result, err := c.rpc.ethCall(c.contractAddr, data)
	if err != nil {
		return nil, fmt.Errorf("get user info: %w", err)
	}

	words, err := decodeStaticTuple(result, 3)
	if err != nil {
		return nil, fmt.Errorf("get user info: %w", err)
	}
	roleValue, err := decodeUint8Word(words[0])
	if err != nil {
		return nil, fmt.Errorf("get user info: decode role: %w", err)
	}
	levelValue, err := decodeUint8Word(words[1])
	if err != nil {
		return nil, fmt.Errorf("get user info: decode max level: %w", err)
	}
	active, err := decodeBoolWord(words[2])
	if err != nil {
		return nil, fmt.Errorf("get user info: decode active flag: %w", err)
	}

	// 链上 enum 越界说明合约地址配错或返回被篡改，宁可报错也不映射成未知角色。
	if roleValue > uint8(model.RoleAdmin) {
		return nil, fmt.Errorf("get user info: contract returned invalid role %d", roleValue)
	}
	if levelValue > uint8(model.LevelTopSecret) {
		return nil, fmt.Errorf("get user info: contract returned invalid data level %d", levelValue)
	}

	return &model.UserPermission{
		Address:        userAddr,
		Role:           model.UserRole(roleValue),
		MaxAccessLevel: model.DataLevel(levelValue),
		Active:         active,
	}, nil
}

// RegisterUser 需要发送写交易（registerUser(address,Role,DataLevel)），当前明确不支持。
//
// 为什么不能“顺手实现”：写交易必须用 owner 账户的 secp256k1 私钥对交易签名，
// 而标准库没有 secp256k1，本环境又不允许新增 go-ethereum / FISCO BCOS Go-SDK 依赖。
// 没有签名器时，任何“成功”都只能是伪造的；伪造成功比返回错误更危险。
//
// 替换点：引入 FISCO BCOS Go-SDK（或 go-ethereum 的 crypto + 自建交易）后，在这里
// 构造 registerUser 的 calldata、签名、发送并等待回执；签名器应从安全配置/HSM 注入，
// 不要硬编码私钥。
func (c *AccessControlClient) RegisterUser(userAddr string, role model.UserRole, level model.DataLevel) error {
	if c == nil {
		return fmt.Errorf("%w: access control client is not initialized", ErrChainUnavailable)
	}
	return fmt.Errorf("not implemented: registerUser requires a transaction signer (secp256k1 key); " +
		"inject a FISCO BCOS Go-SDK signer at AccessControlClient.RegisterUser")
}

// BatchLoadUsers 当前无法实现：AccessControl 只有 mapping(address => UserPermission)
// 的按地址查询，没有“枚举全部用户”的 view 函数，也没有暴露用户地址列表。
//
// 要批量拉取只能通过 eth_getLogs 扫描 UserRegistered 事件并建立链下索引，
// 这需要节点日志接口与额外的持久化，超出“只读 eth_call”的范围。
// 因此这里明确返回 not implemented，而不是像旧桩实现那样返回三个假用户。
func (c *AccessControlClient) BatchLoadUsers() ([]*model.UserPermission, error) {
	if c == nil {
		return nil, fmt.Errorf("%w: access control client is not initialized", ErrChainUnavailable)
	}
	return nil, fmt.Errorf("not implemented: AccessControl exposes no user enumeration; " +
		"batch loading requires indexing UserRegistered event logs (eth_getLogs)")
}
