# 链安智御（ChainWise Guard）

面向银行大模型生产应用的全链路安全管控平台。

> **本项目为「工行杯」金融安全服务赛道参赛作品**，代码与文档按通用开源工程项目的标准维护。

> 不是给大模型叠加更多"补丁式"内容过滤，而是为大模型在银行核心业务中的每一次调用建立
> **事前硬拦截、事中语义脱敏、事后链上定责**的全链路安全管控闭环。

## 三大核心创新

| 创新 | 内容 | 支撑技术 |
| --- | --- | --- |
| **创新一** 事前规则硬拦截 | 数据密级与合规策略固化于链上，结合缓存预加载，在回答生成**之前**完成毫秒级访问管控 | Solidity 合约 + Redis 预加载 |
| **创新二** 异步四节点对账 | 访问 / RAG / 推理 / 数仓四节点指纹链上比对，主流程与写链解耦，高并发下精准定责 | RabbitMQ + NodeReconciliation |
| **创新三** AI 语义防护 × 区块链确定性执行 | AI 解决非结构化语言的语义安全与脱敏，区块链保证规则确定执行与多方信任 | Qwen2 / NER / 孤立森林 + FISCO BCOS |

## 技术栈

- **链上**：FISCO BCOS v3.x · Solidity ^0.8.0（+ Foundry 测试）
- **后端**：Go 1.21 · Gin · go-redis · RabbitMQ · 手写 ABI 编码 + JSON-RPC `eth_call`（不依赖第三方链 SDK）
- **认证**：HMAC-SHA256 签名 token（`Authorization: Bearer`），受保护路由统一校验
- **数据**：SQLite（纯 Go 驱动，免 CGO）· GORM —— 链下审计日志，可平滑切 PostgreSQL
- **AI**：Python · FastAPI · PyTorch · Qwen2 · Scikit-learn · SpaCy
- **前端**：Vue 3 · Element Plus · ECharts · Pinia · Vite

## 目录结构

```
backend/     Go 安全网关（cmd、internal/api、internal/store、internal/cache、internal/mq、internal/middleware、internal/contract）
chain/       链上合约与 Foundry 测试（contracts/、test/、foundry.toml）
FastAPI/     AI 安全风控微服务（main.py、app/models、scripts）
frontend/    Vue 3 可视化管理平台
docs/        交付文档（API 规范 / 架构设计书）
```

## 交付文档

| 文档 | 内容 |
| --- | --- |
| [API 接口规范文档](docs/API接口规范文档.md) | 统一响应结构、全部 29 条路由的请求/响应契约、管道阶段契约、指纹计算规范 |
| [系统架构设计书](docs/系统架构设计书.md) | 分层架构、核心模块设计、时序流程、数据设计、降级策略、技术决策与测试保障 |

## 快速开始

### 1. 启动 AI 服务（可选，缺失时网关自动降级）

```bash
cd FastAPI
pip install -r requirements.txt
python -m spacy download zh_core_web_sm
uvicorn main:app --host 0.0.0.0 --port 8000
```

### 2. 启动 Go 安全网关

```bash
cd backend
go build -o chainwise-server ./cmd/server
./chainwise-server config.yaml          # 默认监听 :8080
```

> Redis / RabbitMQ 未启动时网关**仍可运行**（自动降级：无缓存、无异步对账），便于本地演示。
> 审计数据库用文件型 SQLite，首次启动自动建表（`chainwise.db`），无需安装任何服务。

> **演示账号**：`admin`（管理员）/ `risk_01`（风控审核员）/ `teller_01`（普通柜员）。
> 仓库**不保存明文口令**——启动日志会打印本次运行生成的随机口令（`[WARN] ... 口令 = xxx`）；
> 需要固定口令时用环境变量 `CHAINWISE_DEMO_PASSWORD` 或 `config.yaml` 的 `demo.password` 指定。
> 除这三个账号外没有其他登录途径。

> **认证**：`POST /api/auth/login` 返回 HMAC-SHA256 签名 token，之后所有受保护路由需带
> `Authorization: Bearer <token>`（签发密钥用 `CHAINWISE_AUTH_SECRET` 注入；未配置时
> 每次启动生成随机密钥，重启后已签发 token 失效）。
>
> **链上裁决**：`fisco.node_endpoint` 指向节点的 JSON-RPC 端点，权限查询走 `eth_call`。
> 未部署节点时查询接口返回 503，权限判定退回本地角色表并在 stage 标
> `decisionSource=local-fallback`——不会伪造一份"合约裁决通过"。
>
> **推理后端**：`ai.llm_base_url` 配置 OpenAI 兼容的推理服务；留空时管道的推理与脱敏
> 阶段标记 `degraded` 并说明未执行，耗时一律是实测值。

### 3. 启动前端

```bash
cd frontend
npm install
npm run dev                             # http://localhost:5173
```

前端默认 `VITE_USE_MOCK=true`，可**脱离后端独立演示**三个页面；联调时将
`frontend/.env.development.local` 的 `VITE_USE_MOCK` 设为 `false`。

## 测试

```bash
# 智能合约（Foundry，73 个用例；已用 forge 1.10.1 + solc 0.8.34 实跑全绿）
cd chain && forge test

# Go 后端（210 个用例：认证 / 合约读写 / 五阶段编排 / 审计库）
cd backend && go test ./...

# 前端构建校验
cd frontend && npm run build
```

## 本机链上联调（可选，不需要 FISCO 节点）

合约是普通 Solidity，网关只发标准 JSON-RPC，所以任意 EVM 节点都能跑通。
仓库提供一个一键脚本：起 anvil → 编译部署 `AccessControl` → 起网关 →
断言「权限由合约裁决」并**真实发一笔 `registerUser` 写交易**。

```powershell
# 需要 foundry（anvil / forge / cast）与 go
pwsh -ExecutionPolicy Bypass -File scripts/chain-e2e.ps1
```

成功时输出四段断言：

```
[PASS] registered owner is allowed by contract
[PASS] unknown address is denied by contract revert
[PASS] verdict follows the access-control stage
[PASS] registerUser wrote to chain and reads back
E2E OK — decisions came from the deployed contract
```

想对已有节点跑集成测试，设置环境变量后执行：

```bash
CHAINWISE_CHAIN_E2E=1 \
CHAINWISE_CHAIN_ENDPOINT=http://127.0.0.1:8545 \
CHAINWISE_ACCESS_CONTROL_CONTRACT=0x<已部署地址> \
CHAINWISE_E2E_ADDRESS=0x<已注册且启用的地址> \
CHAINWISE_E2E_FROM=0x<节点已解锁的账户地址> \   # 设置后才会跑写交易用例
go test ./internal/contract/ -run TestChainE2E -v
```

> 若 svm 无法下载 solc，给脚本加 `-SolcPath <solc 可执行文件路径>` 跳过自动安装。

### 写交易怎么签名

写交易签名器由 `backend/config.yaml` 的 `fisco.write_signer` 配置，有两种模式：

| 模式 | 含义 | 适用场景 |
| --- | --- | --- |
| `unlocked` | 由节点用已解锁账户代签，私钥不进 Go 进程 | 本地 anvil / hardhat 联调、CI |
| `private-key` | 从环境变量读私钥，交给 `cast` 签名（私钥会进子进程参数） | 受控的测试网环境 |

`mode` 留空即只读模式：写接口统一返回 `503`，不会返回"成功"。

> 为什么不用 Go 自己签：标准库没有 secp256k1，引入 go-ethereum / FISCO Go-SDK
> 会打破本项目"零链 SDK 依赖"的约束。把签名交给 `cast` 是折中：写交易真的上链、
> 可验证，代价是多一个运行时依赖。

## 协作规范

所有代码提交请遵守 [Git协作与代码提交规范.md](./Git协作与代码提交规范.md)。

## 项目信息

- 成员：同学一（Go 后端与链上合约）· 同学二（前端可视化与联调契约）· 同学三（AI 算法）
- 源码仓库：<https://github.com/merlin746/bank-llm-security-platform>

## 许可

[MIT](LICENSE)
