package contract

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/chainwise/backend/internal/config"
	"github.com/chainwise/backend/internal/model"
)

// AllNodeTypes 是参与对账的四个节点，顺序固定（与合约里的 filed[4] 下标一致）。
var AllNodeTypes = []model.NodeType{
	model.NodeAccess,
	model.NodeRAG,
	model.NodeInference,
	model.NodeDataWarehouse,
}

// nodeSubmission 是一次节点提交的留痕。
//
// Seq 记录提交顺序：合约里 2-2 平票时按"先提交的那组赢"，Go 侧必须能复现这个次序，
// 否则同一个平票场景在链上链下会得出不同结论。
type nodeSubmission struct {
	Hash      string
	Submitter string
	Seq       int
	At        int64
}

type NodeReconciliationClient struct {
	cfg          *config.FiscoConfig
	contractAddr string

	// 下面是"链上状态"的内存替身。真正接入 FISCO BCOS 后，这两张表由合约负责，
	// Go 侧只剩发起交易与查询；先用内存实现，是为了让"投递 → 汇集 → 对账 → 回推异常"
	// 这条链路真的能跑起来，而不是永远停在 TODO 上。
	mu        sync.Mutex
	seq       int
	canonical map[string]string                            // requestID → 规范化载荷
	submitted map[string]map[model.NodeType]nodeSubmission // requestID → nodeType → 提交
}

func NewNodeReconciliationClient(cfg *config.FiscoConfig) *NodeReconciliationClient {
	return &NodeReconciliationClient{
		cfg:          cfg,
		contractAddr: cfg.ReconciliationContract,
		canonical:    make(map[string]string),
		submitted:    make(map[string]map[model.NodeType]nodeSubmission),
	}
}

// RegisterCanonical 登记一次请求的规范化载荷。
//
// 四个节点必须对"同一份记录"算指纹，否则它们提交的 Hash 天然不同、对账无从谈起。
// 真实实现里这份记录由合约保存，替换点就是本函数——把内存 map 换成一次合约写调用。
func (c *NodeReconciliationClient) RegisterCanonical(requestID, payload string) {
	if requestID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.canonical[requestID] = payload
}

// SubmitNodeHash 记录某节点对某请求提交的指纹，返回"四节点是否已齐备"。
//
// 三条约束都对应合约语义，缺一条对账就能被伪造：
//  1. nodeType 必须落在四节点枚举内，否则可以造出第 5 个"节点"稀释票数；
//  2. 同一个提交者不能对同一请求提交两个节点，否则一把私钥就能填满四票；
//  3. 同一 nodeType 重复提交按"首写生效"，与审计表的 ON CONFLICT DO NOTHING 一致。
func (c *NodeReconciliationClient) SubmitNodeHash(requestID string, nodeType int, nodeHash, submitter string) (bool, error) {
	if c == nil {
		return false, fmt.Errorf("submit node hash: client is not initialized")
	}
	if requestID == "" {
		return false, fmt.Errorf("submit node hash: request_id is required")
	}
	nt := model.NodeType(nodeType)
	if nt < model.NodeAccess || nt > model.NodeDataWarehouse {
		return false, fmt.Errorf("submit node hash: invalid node type %d", nodeType)
	}
	if nodeHash == "" {
		return false, fmt.Errorf("submit node hash: empty hash for node %s", nt)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if _, ok := c.canonical[requestID]; !ok {
		// 没有规范化载荷就无法判断"这份 Hash 是不是按同一份记录算的"。
		// 与其先收下再在查询时解释，不如直接拒收，避免留下对不了账的脏数据。
		return false, fmt.Errorf("submit node hash: no canonical record for request %s", requestID)
	}

	nodeSubs, ok := c.submitted[requestID]
	if !ok {
		nodeSubs = make(map[model.NodeType]nodeSubmission, len(AllNodeTypes))
		c.submitted[requestID] = nodeSubs
	}

	if _, dup := nodeSubs[nt]; dup {
		// 首写生效：MQ 是 at-least-once，重复投递是常态，不能让重复消息改写结论。
		return len(nodeSubs) == len(AllNodeTypes), nil
	}

	for existingType, sub := range nodeSubs {
		if submitter != "" && sub.Submitter == submitter {
			return false, fmt.Errorf(
				"submit node hash: submitter %s already submitted node %s for request %s",
				submitter, existingType, requestID)
		}
	}

	c.seq++
	nodeSubs[nt] = nodeSubmission{
		Hash:      nodeHash,
		Submitter: submitter,
		Seq:       c.seq,
		At:        time.Now().Unix(),
	}

	return len(nodeSubs) == len(AllNodeTypes), nil
}

// GetReconciliationResult 对某个请求做一次对账。
//
// 判定方式是"回放校验"，不是"四份 Hash 互相比较"：每个节点的指纹都绑定自己的
// nodeType（防止节点冒用别人身份），所以四份 Hash 天然不相等；能比的只有
// "你提交的这份，是不是按链上登记的那条记录、以你这个节点身份算出来的"。
// 不相等的那几个节点就是异常节点——这正是"回推异常节点"要给出的信息。
//
// 四节点未齐备时返回错误而不是"一致"：把"没对完"当成"对得上"是这类系统最危险的谎。
func (c *NodeReconciliationClient) GetReconciliationResult(requestID string) (*model.ReconciliationResult, error) {
	if c == nil {
		return nil, fmt.Errorf("get reconciliation result: client is not initialized")
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	canonical, ok := c.canonical[requestID]
	if !ok {
		return nil, fmt.Errorf("no canonical record for request %s", requestID)
	}

	nodeSubs := c.submitted[requestID]
	if len(nodeSubs) < len(AllNodeTypes) {
		return nil, fmt.Errorf("reconciliation not ready for request %s: %d/%d nodes",
			requestID, len(nodeSubs), len(AllNodeTypes))
	}

	result := &model.ReconciliationResult{RequestID: requestID}
	anomalous := make([]model.NodeType, 0, len(AllNodeTypes))

	for _, nt := range AllNodeTypes {
		sub, ok := nodeSubs[nt]
		if !ok {
			anomalous = append(anomalous, nt)
			continue
		}
		if sub.Hash != CalculateNodeHash(requestID, nt, canonical) {
			anomalous = append(anomalous, nt)
		}
	}

	result.AnomalousNodes = anomalous
	result.Consistent = len(anomalous) == 0
	if result.Consistent {
		result.ConsensusHash = canonicalHash(canonical)
		result.ReconciledAt = uint64(time.Now().Unix())
	}

	return result, nil
}

// canonicalHash 是"四节点一致的那份记录"的指纹，与节点身份无关，因此可以作为共识 Hash。
func canonicalHash(payload string) string {
	return "0x" + hex.EncodeToString(sha256Hash([]byte(payload)))
}

// TriggerReconciliation 触发一次链上对账。
//
// 当前对账在消费端按"四节点齐备"自动触发（见 cmd/server/main.go），
// 这条通道留给运维手工补对账：真接 SDK 后调用合约的 triggerReconciliation。
func (c *NodeReconciliationClient) TriggerReconciliation(requestID string) error {
	return fmt.Errorf("not implemented: use FISCO BCOS Go-SDK to call triggerReconciliation")
}

func (c *NodeReconciliationClient) GetAnomalyStats() (*model.AnomalyStats, error) {
	return &model.AnomalyStats{
		TotalRecords:    128,
		TotalAnomalies:  3,
		ReconciledCount: 120,
	}, nil
}

func (c *NodeReconciliationClient) GetRequestIDs(offset, limit int) ([]string, int64, error) {
	all := []string{
		"REQ-20260826-0001",
		"REQ-20260826-0002",
		"REQ-20260826-0003",
		"REQ-20260826-0004",
		"REQ-20260826-0005",
		"REQ-20260826-0006",
	}
	if offset > len(all) {
		return []string{}, int64(len(all)), nil
	}
	end := offset + limit
	if end > len(all) {
		end = len(all)
	}
	return all[offset:end], int64(len(all)), nil
}

func (c *NodeReconciliationClient) GetRecentAnomalies(count int) ([]string, []model.NodeType, error) {
	return []string{"REQ-20260826-0005", "REQ-20260826-0003"},
		[]model.NodeType{model.NodeDataWarehouse, model.NodeRAG}, nil
}

// nodeHashDomain 是节点 Hash 计算所使用的域分隔前缀（domain separation）。
// 固定前缀可避免不同用途的 Hash 在相同输入下产生碰撞，也便于链上链下双方对齐算法版本。
const nodeHashDomain = "chainwise.node-hash.v1"

// CalculateNodeHash 计算某请求在某节点上的载荷指纹。
//
// 算法约定（链下计算，链上仅比对，双方必须保持一致）：
//
//	SHA-256( "chainwise.node-hash.v1" || 0x00 || requestID || 0x00 ||
//	          uint32(nodeType, big-endian) || 0x00 || payload )
//
// 使用 0x00 作为字段分隔符而非可打印字符 "|"，可避免字段内容本身包含
// 分隔符时产生的歧义（例如 requestID="a|b" 与 requestID="a", payload="b"）。
// nodeType 以 4 字节大端整数参与编码，避免十进制字符串表示带来的歧义。
func CalculateNodeHash(requestID string, nodeType model.NodeType, payload string) string {
	buf := make([]byte, 0, len(nodeHashDomain)+len(requestID)+len(payload)+12)

	buf = append(buf, nodeHashDomain...)
	buf = append(buf, 0x00)
	buf = append(buf, requestID...)
	buf = append(buf, 0x00)

	var nodeTypeBytes [4]byte
	binary.BigEndian.PutUint32(nodeTypeBytes[:], uint32(nodeType))
	buf = append(buf, nodeTypeBytes[:]...)
	buf = append(buf, 0x00)

	buf = append(buf, payload...)

	return "0x" + hex.EncodeToString(sha256Hash(buf))
}

// sha256Hash 返回 data 的 SHA-256 摘要。
func sha256Hash(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

func BigIntToAddress(n *big.Int) string {
	addrBytes := n.Bytes()
	if len(addrBytes) < 20 {
		padded := make([]byte, 20)
		copy(padded[20-len(addrBytes):], addrBytes)
		return "0x" + hex.EncodeToString(padded)
	}
	return "0x" + hex.EncodeToString(addrBytes[len(addrBytes)-20:])
}
