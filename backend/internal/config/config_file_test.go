package config

import (
	"os"
	"path/filepath"
	"testing"
)

// TestShippedConfigFileParses 守护仓库里真实交付的 config.yaml。
//
// 为什么需要这个测试：config_test.go 里的其它用例都用内联 YAML 字符串，
// 覆盖不到仓库里那份实际交付的文件。而该文件一旦语法出错（例如缩进不一致），
// 服务启动会直接 log.Fatalf 退出——这是单元测试发现不了、却必然导致
// 部署失败的缺陷。此用例把"交付文件本身可解析"纳入回归范围。
func TestShippedConfigFileParses(t *testing.T) {
	path := filepath.Join("..", "..", "config.yaml")
	if _, err := os.Stat(path); err != nil {
		t.Skipf("config.yaml not present, skipping: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("shipped config.yaml failed to parse: %v", err)
	}

	// 只断言"必须存在且非零/非空"的关键项，避免把演示环境的端口写死进测试。
	if cfg.Server.Port == 0 {
		t.Error("server.port should be resolved to a non-zero value")
	}
	if cfg.Server.Mode == "" {
		t.Error("server.mode should be resolved to a non-empty value")
	}
	if cfg.Database.DSN == "" {
		t.Error("database.dsn should be resolved to a non-empty value")
	}
	if cfg.Database.MaxOpenConns <= 0 {
		t.Error("database.max_open_conns should be resolved to a positive value")
	}
	if cfg.Redis.PolicyCacheTTLSecs <= 0 {
		t.Error("redis.policy_cache_ttl_seconds should be positive")
	}
	if cfg.RabbitMQ.Queue == "" {
		t.Error("rabbitmq.queue should be configured")
	}
	// fisco 与 log 段曾经因为缩进不一致被 yaml 静默丢弃（见 git 历史），
	// 这里显式断言它们真的进了结构体，防止同类问题复发。
	if cfg.Fisco.ChainID == 0 || cfg.Fisco.GroupID == 0 {
		t.Error("fisco.chain_id / group_id should be parsed as non-zero")
	}
	if cfg.Fisco.NodeEndpoint == "" {
		t.Error("fisco.node_endpoint should be parsed")
	}
	if cfg.Fisco.AccessControlContract == "" ||
		cfg.Fisco.CompliancePolicyContract == "" ||
		cfg.Fisco.ReconciliationContract == "" {
		t.Error("fisco contract addresses should all be parsed")
	}
	if cfg.Log.Level == "" || cfg.Log.File == "" {
		t.Error("log.level / log.file should be parsed")
	}
	if cfg.AI.BaseURL == "" {
		t.Error("ai.base_url should be resolved to a non-empty value")
	}
}
