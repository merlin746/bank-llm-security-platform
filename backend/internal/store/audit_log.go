package store

import (
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// AuditLog 是一次受保护的大模型调用的链下审计留痕。
//
// 为什么这些字段不放链上：
//   - 调用量大（每次交互一行），链上存储成本不可接受；
//   - 需要按用户 / 结论 / 时间做分页与聚合查询，链上不支持这类查询；
//   - 合规上正文不能上链，这里只留"提示词指纹"（SHA-256），不留明文。
//
// 链上负责"不可篡改的裁决记录"，本表负责"可检索的行为留痕"，两者通过
// RequestID 关联，可交叉核对。
type AuditLog struct {
	// ID 自增主键。
	ID uint `gorm:"primaryKey" json:"id"`

	// RequestID 请求唯一标识。唯一索引同时提供了"重复消费的幂等性"：
	// MQ 重投或网关重试时，同一个 RequestID 只会落库一次。
	RequestID string `gorm:"type:varchar(64);uniqueIndex:uk_audit_request;not null" json:"request_id"`

	// Username 发起调用的账号（演示阶段为用户名，接入链上身份后为地址）。
	Username string `gorm:"type:varchar(64);index:idx_audit_username" json:"username"`

	// Role / DataLevel 调用发生时的角色与密级快照。
	// 快照而非外键：权限可能事后被调整，审计必须还原"当时"的上下文。
	Role      string `gorm:"type:varchar(32)" json:"role"`
	DataLevel string `gorm:"type:varchar(8)" json:"data_level"`

	// Scene 场景标识：attack-test（注入攻防）/ access-test（越权攻防）。
	Scene string `gorm:"type:varchar(32);index:idx_audit_scene" json:"scene"`

	// PromptHash 提示词指纹（SHA-256，带 0x 前缀共 66 字符）。
	PromptHash string `gorm:"type:varchar(66)" json:"prompt_hash"`

	// Verdict 裁决结果：pass / block。
	Verdict string `gorm:"type:varchar(16);index:idx_audit_verdict" json:"verdict"`

	// BlockStage 被拦截的阶段 key（未拦截时为空）。
	BlockStage string `gorm:"type:varchar(32)" json:"block_stage"`

	// RiskType 风险类型标签，用于大屏风险分布统计。
	RiskType string `gorm:"type:varchar(32)" json:"risk_type"`

	// TotalLatencyMs 主链路总耗时，用于性能分析。
	TotalLatencyMs int `gorm:"not null;default:0" json:"total_latency_ms"`

	// CreatedAt 写入时间，列表分页与"今日拦截数"统计都依赖它。
	CreatedAt time.Time `gorm:"index:idx_audit_created" json:"created_at"`
}

// TableName 固定表名，避免 GORM 复数化规则变化导致表名漂移。
func (AuditLog) TableName() string {
	return "audit_log"
}

// AuditFilter 是审计日志的查询条件，零值字段不参与过滤。
type AuditFilter struct {
	Username string
	Verdict  string
	Scene    string
	Since    time.Time
}

// applyFilter 把过滤条件附加到查询上。
//
// 单独抽成函数是为了让"计数"和"取数"两次查询都从干净的条件构建开始：
// 复用同一个 *gorm.DB 依次执行 Count 与 Find 会残留 SELECT 子句，容易出错。
func applyFilter(db *gorm.DB, f AuditFilter) *gorm.DB {
	if f.Username != "" {
		db = db.Where("username = ?", f.Username)
	}
	if f.Verdict != "" {
		db = db.Where("verdict = ?", f.Verdict)
	}
	if f.Scene != "" {
		db = db.Where("scene = ?", f.Scene)
	}
	if !f.Since.IsZero() {
		db = db.Where("created_at >= ?", f.Since)
	}
	return db
}

// CreateAuditLog 写入一条审计日志。
//
// 使用 ON CONFLICT DO NOTHING 实现幂等：同一 RequestID 重复写入不会报错，
// 也不会产生重复行。这是 MQ"至少一次投递"语义下的必要保护。
func (s *Store) CreateAuditLog(entry *AuditLog) error {
	if s == nil || s.db == nil {
		return errors.New("store is not initialized")
	}
	if entry == nil {
		return errors.New("audit log is nil")
	}
	if entry.RequestID == "" {
		return errors.New("audit log request_id is required")
	}
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = time.Now()
	}

	return s.db.Clauses(clause.OnConflict{DoNothing: true}).Create(entry).Error
}

// ListAuditLogs 按条件分页查询审计日志，返回列表与总数的组合。
func (s *Store) ListAuditLogs(f AuditFilter, offset, limit int) ([]AuditLog, int64, error) {
	if s == nil || s.db == nil {
		return nil, 0, errors.New("store is not initialized")
	}
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 || limit > 200 {
		limit = 20
	}

	var total int64
	if err := applyFilter(s.db.Model(&AuditLog{}), f).Count(&total).Error; err != nil {
		return nil, 0, err
	}

	items := make([]AuditLog, 0, limit)
	if err := applyFilter(s.db.Model(&AuditLog{}), f).
		Order("created_at DESC, id DESC").
		Offset(offset).
		Limit(limit).
		Find(&items).Error; err != nil {
		return nil, 0, err
	}

	return items, total, nil
}

// GetAuditLog 按 RequestID 查询单条审计日志，未找到时返回 (nil, nil)。
//
// 是否"未找到"交给调用方判断，避免把 gorm.ErrRecordNotFound 泄露到 api 层。
func (s *Store) GetAuditLog(requestID string) (*AuditLog, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store is not initialized")
	}
	if requestID == "" {
		return nil, errors.New("request_id is required")
	}

	var entry AuditLog
	err := s.db.Where("request_id = ?", requestID).First(&entry).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &entry, nil
}

// CountAuditLogs 统计 since 之后、指定结论的日志条数；verdict 为空表示不区分。
func (s *Store) CountAuditLogs(since time.Time, verdict string) (int64, error) {
	if s == nil || s.db == nil {
		return 0, errors.New("store is not initialized")
	}

	var count int64
	err := applyFilter(s.db.Model(&AuditLog{}), AuditFilter{Since: since, Verdict: verdict}).
		Count(&count).Error
	return count, err
}

// CountDistinctUsers 统计 since 之后出现过的不同调用账号数量。
func (s *Store) CountDistinctUsers(since time.Time) (int64, error) {
	if s == nil || s.db == nil {
		return 0, errors.New("store is not initialized")
	}

	var count int64
	err := applyFilter(s.db.Model(&AuditLog{}), AuditFilter{Since: since}).
		Distinct("username").
		Count(&count).Error
	return count, err
}
