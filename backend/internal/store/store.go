// Package store 提供平台的关系型数据持久化能力。
//
// 设计定位（与链上的分工）：
//
//	链上（FISCO BCOS）  规则、权限、四节点指纹 —— 需要多方共识、不可篡改的"权威数据"
//	关系型数据库        审计日志、调用正文指纹等 —— 量大、需要分页查询与索引的"链下留痕数据"
//
// 链下数据库不承担任何"裁决"职责：权限是否放行始终由链上合约决定，
// 本包只记录"发生过什么"，用于合规审计与态势统计。
package store

import (
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/chainwise/backend/internal/config"
)

// gormLogger 构造 GORM 的日志器。
//
// IgnoreRecordNotFoundError 是关键：本包用"查不到"表达正常业务分支
// （GetAuditLog 返回 nil 表示记录不存在），不应当成错误刷屏。
// 慢查询阈值设为 200ms，超过即打印，便于发现缺失索引的退化查询。
func gormLogger() logger.Interface {
	return logger.New(
		log.New(os.Stdout, "", log.LstdFlags),
		logger.Config{
			SlowThreshold:             200 * time.Millisecond,
			LogLevel:                  logger.Warn,
			IgnoreRecordNotFoundError: true,
			Colorful:                  false,
		},
	)
}

// Store 封装数据库连接，是链下持久化的唯一入口。
//
// 所有查询方法在 Store 为 nil 时不可调用；调用方（handler 层）必须显式判空并
// 降级到桩数据，这与项目对 Redis / RabbitMQ 的降级风格保持一致。
type Store struct {
	db *gorm.DB
}

// New 打开数据库连接并完成表结构迁移。
//
// 使用纯 Go 的 SQLite 驱动（modernc.org/sqlite），因此 CGO_ENABLED=0 也能编译，
// 无需在 Windows 上安装 gcc。换用 PostgreSQL 时只需替换 Dialector。
func New(cfg *config.DatabaseConfig) (*Store, error) {
	if cfg == nil {
		return nil, errors.New("database config is nil")
	}
	if cfg.DSN == "" {
		return nil, errors.New("database dsn is empty")
	}

	gdb, err := gorm.Open(sqlite.Open(cfg.DSN), &gorm.Config{
		Logger: gormLogger(),
		// 关闭 GORM 的默认事务包装：审计日志是单条写入，不需要为每条 INSERT 开事务。
		SkipDefaultTransaction: true,
	})
	if err != nil {
		return nil, fmt.Errorf("open database failed: %w", err)
	}

	sqlDB, err := gdb.DB()
	if err != nil {
		return nil, fmt.Errorf("get underlying sql.DB failed: %w", err)
	}

	// SQLite 是单文件写锁：并发写会返回 SQLITE_BUSY。把连接数限制为 1 让写操作
	// 在连接池层面串行化，配合 DSN 里的 busy_timeout 避免 "database is locked"。
	// 迁移到 PostgreSQL 后应放开到 10~20，否则会白白丢失并发能力。
	maxConns := cfg.MaxOpenConns
	if maxConns <= 0 {
		maxConns = 1
	}
	sqlDB.SetMaxOpenConns(maxConns)
	sqlDB.SetMaxIdleConns(maxConns)
	sqlDB.SetConnMaxLifetime(time.Hour)

	if err := gdb.AutoMigrate(&AuditLog{}); err != nil {
		return nil, fmt.Errorf("auto migrate failed: %w", err)
	}

	return &Store{db: gdb}, nil
}

// Close 释放底层连接池。
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	sqlDB, err := s.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// Ping 探活，供健康检查使用。
func (s *Store) Ping() error {
	if s == nil || s.db == nil {
		return errors.New("store is not initialized")
	}
	sqlDB, err := s.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Ping()
}

// DB 暴露原始 gorm 句柄，便于测试与后续扩展。
func (s *Store) DB() *gorm.DB {
	return s.db
}
