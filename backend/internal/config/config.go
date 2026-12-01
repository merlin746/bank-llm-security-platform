package config

import (
	"os"

	"gopkg.in/yaml.v3"
)

// EnvDemoPassword 是覆盖演示账号口令的环境变量名。
//
// 优先级高于 config.yaml 的 demo.password，让"本地固定口令"不必落到受版本管理的文件里。
const EnvDemoPassword = "CHAINWISE_DEMO_PASSWORD"

type Config struct {
	Server   ServerConfig   `yaml:"server"`
	Database DatabaseConfig `yaml:"database"`
	Redis    RedisConfig    `yaml:"redis"`
	RabbitMQ RabbitMQConfig `yaml:"rabbitmq"`
	Fisco    FiscoConfig    `yaml:"fisco"`
	AI       AIConfig       `yaml:"ai"`
	Log      LogConfig      `yaml:"log"`
	Demo     DemoConfig     `yaml:"demo"`
}

// DemoConfig 是内置演示账号（admin / risk_01 / teller_01）的配置。
//
// 仓库内不保存任何明文口令：Password 留空时启动流程会生成一次性随机口令并打印到
// 启动日志；需要固定口令时优先用环境变量到 CHAINWISE_DEMO_PASSWORD 覆盖，避免把
// 口令提交进版本库。
type DemoConfig struct {
	Password string `yaml:"password"`
}

// DatabaseConfig 是链下审计数据库的配置。
//
// 演示与单机部署使用纯 Go 的 SQLite（无需 CGO、无需独立服务），
// 迁移到 PostgreSQL 时替换 DSN 与 Dialector 即可，表结构由 AutoMigrate 维护。
type DatabaseConfig struct {
	DSN string `yaml:"dsn"`
	// MaxOpenConns 连接池大小。SQLite 单文件写锁，默认 1 让写操作串行化；
	// 换成 PostgreSQL 后应调整到 10~20。
	MaxOpenConns int `yaml:"max_open_conns"`
}

type AIConfig struct {
	BaseURL string `yaml:"base_url"`
}

type ServerConfig struct {
	Port int    `yaml:"port"`
	Mode string `yaml:"mode"`
}

type RedisConfig struct {
	Addr               string `yaml:"addr"`
	Password           string `yaml:"password"`
	DB                 int    `yaml:"db"`
	PolicyCacheTTLSecs int    `yaml:"policy_cache_ttl_seconds"`
}

type RabbitMQConfig struct {
	URL        string `yaml:"url"`
	Exchange   string `yaml:"exchange"`
	Queue      string `yaml:"queue"`
	RoutingKey string `yaml:"routing_key"`
}

type FiscoConfig struct {
	ChainID                  int    `yaml:"chain_id"`
	GroupID                  int    `yaml:"group_id"`
	NodeEndpoint             string `yaml:"node_endpoint"`
	AccessControlContract    string `yaml:"access_control_contract"`
	CompliancePolicyContract string `yaml:"compliance_policy_contract"`
	ReconciliationContract   string `yaml:"reconciliation_contract"`
}

type LogConfig struct {
	Level string `yaml:"level"`
	File  string `yaml:"file"`
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}

	if cfg.Server.Port == 0 {
		cfg.Server.Port = 8080
	}
	if cfg.Server.Mode == "" {
		cfg.Server.Mode = "debug"
	}
	if cfg.Database.DSN == "" {
		// WAL 提升读写并发，busy_timeout 让写冲突时等待而非直接报错。
		cfg.Database.DSN = "file:chainwise.db?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	}
	if cfg.Database.MaxOpenConns <= 0 {
		cfg.Database.MaxOpenConns = 1
	}
	if cfg.Redis.PolicyCacheTTLSecs == 0 {
		cfg.Redis.PolicyCacheTTLSecs = 60
	}
	if cfg.AI.BaseURL == "" {
		cfg.AI.BaseURL = "http://127.0.0.1:8000"
	}

	// 环境变量优先于配置文件：固定演示口令时无需改动受版本管理的 config.yaml。
	if v := os.Getenv(EnvDemoPassword); v != "" {
		cfg.Demo.Password = v
	}

	return &cfg, nil
}
