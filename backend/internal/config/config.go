package config

import (
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// EnvDemoPassword 是覆盖演示账号口令的环境变量名。
//
// 优先级高于 config.yaml 的 demo.password，让"本地固定口令"不必落到受版本管理的文件里。
const EnvDemoPassword = "CHAINWISE_DEMO_PASSWORD"

// EnvAuthSecret 是覆盖 token 签名密钥的环境变量名。
//
// 密钥不进版本库：多实例部署必须通过它（或 config.yaml 的 auth.secret）注入同一个值，
// 否则实例之间签发的 token 互不认账。
const EnvAuthSecret = "CHAINWISE_AUTH_SECRET"

type Config struct {
	Server   ServerConfig   `yaml:"server"`
	Database DatabaseConfig `yaml:"database"`
	Redis    RedisConfig    `yaml:"redis"`
	RabbitMQ RabbitMQConfig `yaml:"rabbitmq"`
	Fisco    FiscoConfig    `yaml:"fisco"`
	AI       AIConfig       `yaml:"ai"`
	Log      LogConfig      `yaml:"log"`
	Demo     DemoConfig     `yaml:"demo"`
	Security SecurityConfig `yaml:"security"`
	Auth     AuthConfig     `yaml:"auth"`
}

// AuthConfig 是 token 认证的配置。
//
// Secret 为空时启动流程会生成一次性随机密钥并打印 WARN：仓库里不放密钥，
// 但要明确"重启后已签发的 token 全部失效"这个后果，而不是让人以为默认就安全。
type AuthConfig struct {
	Secret string `yaml:"secret"`
	// TokenTTLSeconds 是签发 token 的有效期，默认 2 小时。
	TokenTTLSeconds int `yaml:"token_ttl_seconds"`
}

// AI 语义检测不可用时的处置策略取值。
const (
	// PolicyDegrade 放行，但把该阶段标记为 degraded 并写入审计，让降级显式可见。
	PolicyDegrade = "degrade"
	// PolicyDeny 拒绝，fail-closed；适合高风险场景或生产环境。
	PolicyDeny = "deny"
)

// SecurityConfig 是安全相关的运行策略。
//
// AIUnavailablePolicy 决定"AI 语义检测挂了"这个故障面的语义：
//   - degrade（默认）：仍然放行，但阶段状态标记 degraded、响应带 degraded 标记、
//     审计单独记 risk_type=ai-unavailable，使降级可被观测；
//   - deny：直接拒绝，接受可用性损失换取安全确定性。
//
// 之所以做成配置而不是写死：同一份代码在演示环境与生产环境的可用性/安全性
// 偏好不同，把选择权交给部署方，比替它决定更诚实。
type SecurityConfig struct {
	AIUnavailablePolicy string `yaml:"ai_unavailable_policy"`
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

	// LLMBaseURL 是受管控的推理服务地址（OpenAI 兼容的 /v1/chat/completions）。
	//
	// 留空表示"未配置推理后端"：管道第四阶段会显式标记为 degraded，
	// 而不是像早先那样硬编码一个 46ms 的"推理完成"。演示环境可以不配，
	// 但那种情况下响应里必须能看出推理阶段没有真的执行。
	LLMBaseURL string `yaml:"llm_base_url"`

	// LLMModel 是请求里携带的模型名，随部署的推理服务而定。
	LLMModel string `yaml:"llm_model"`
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

	// WriteSigner 配置合约写交易的签名方式。留空表示只读模式：
	// 所有写接口一律返回 ErrSignerUnavailable，绝不伪造成功。
	WriteSigner WriteSignerConfig `yaml:"write_signer"`
}

// 写交易签名模式。
const (
	// SignerModeUnlocked 由节点代为签名（anvil / hardhat / 已解锁账户）。
	// 不接触私钥，适合本地联调与 CI；生产环境不要用。
	SignerModeUnlocked = "unlocked"
	// SignerModePrivateKey 从环境变量读取私钥，交给 cast 签名。
	// 私钥会出现在子进程参数里，进程列表可见——只在受控环境里用。
	SignerModePrivateKey = "private-key"
)

// WriteSignerConfig 是合约写交易的签名器配置。
//
// 为什么不在 Go 里自己签：secp256k1 + RLP 编码用标准库写不出来，
// 而引入 go-ethereum / FISCO Go-SDK 会打破本项目"零链 SDK 依赖"的约束。
// 折中方案是把签名交给外部工具（foundry 的 cast），Go 只负责构造调用与解析回执；
// 这样写交易是真实上链的，代价是多一个运行时依赖。
type WriteSignerConfig struct {
	// Mode 取值见 SignerMode*；留空 = 禁用写交易。
	Mode string `yaml:"mode"`
	// CastPath 是 cast 可执行文件路径，默认 "cast"（走 PATH）。
	CastPath string `yaml:"cast_path"`
	// RPCURL 默认取 fisco.node_endpoint。
	RPCURL string `yaml:"rpc_url"`
	// From 是 unlocked 模式下的发信地址（该账户必须已在节点解锁）。
	From string `yaml:"from"`
	// PrivateKeyEnv 是 private-key 模式下存放私钥的环境变量名。
	PrivateKeyEnv string `yaml:"private_key_env"`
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
	if cfg.AI.LLMModel == "" {
		cfg.AI.LLMModel = "qwen2-1.5b-instruct"
	}

	// 环境变量优先于配置文件：固定演示口令时无需改动受版本管理的 config.yaml。
	if v := os.Getenv(EnvDemoPassword); v != "" {
		cfg.Demo.Password = v
	}
	if v := os.Getenv(EnvAuthSecret); v != "" {
		cfg.Auth.Secret = v
	}
	if cfg.Auth.TokenTTLSeconds <= 0 {
		cfg.Auth.TokenTTLSeconds = 7200
	}

	if cfg.Security.AIUnavailablePolicy == "" {
		cfg.Security.AIUnavailablePolicy = PolicyDegrade
	}
	// 非法取值必须启动即失败：安全策略写错却静默回退回默认值，
	// 正是这个项目里踩过的"配置静默失效"（见 config_file_test.go）。
	switch cfg.Security.AIUnavailablePolicy {
	case PolicyDegrade, PolicyDeny:
	default:
		return nil, fmt.Errorf("security.ai_unavailable_policy must be %q or %q, got %q",
			PolicyDegrade, PolicyDeny, cfg.Security.AIUnavailablePolicy)
	}

	return &cfg, nil
}
