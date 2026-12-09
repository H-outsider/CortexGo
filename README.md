<div align="center">

# 🧠 CortexGo

**用 Go 写的生产级 AI Agent 框架：模型、工具、知识库、记忆、任务、安全，全部可替换**

*A modular, production-minded AI Agent framework in pure Go.*

[![CI](https://github.com/H-outsider/CortexGo/actions/workflows/ci.yml/badge.svg)](https://github.com/H-outsider/CortexGo/actions/workflows/ci.yml)
[![Go Version](https://img.shields.io/badge/Go-1.24+-00ADD8?logo=go&logoColor=white)](go.mod)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)
[![Tests](https://img.shields.io/badge/tests-437%20passing-brightgreen)](#-质量)
[![Race Detector](https://img.shields.io/badge/go%20test%20--race-clean-brightgreen)](#-质量)
[![GitHub Stars](https://img.shields.io/github/stars/H-outsider/CortexGo?style=social)](https://github.com/H-outsider/CortexGo/stargazers)
[![PRs Welcome](https://img.shields.io/badge/PRs-welcome-ff69b4.svg)](#-参与贡献)

[快速开始](#-快速开始) · [核心能力](#-核心能力) · [架构](#-架构) · [性能](#-性能) · [飞书机器人](#-接入飞书机器人) · [学习路线](DEVELOPMENT_STEPS.md)

</div>

---

## ✨ 为什么是 CortexGo？

大多数 Agent 框架只解决了“能跑”。真正上线时，你还要面对这些问题：

- 🔁 模型接口 429、超时、流式断开，**重试和计费要算对**
- 🏢 多个租户共用一套服务，**数据绝不能串**
- 🧵 同一个会话被并发请求打到，**历史不能被覆盖**
- 💸 Token 和成本需要**按租户限额**，而不是月底看账单
- 📄 用户上传的文档里藏着**压缩炸弹、Zip Slip、SSRF**

CortexGo 把这些都当成框架的一等公民来解决，并且**只依赖 Go 标准库风格的接口**：每一层都能换成你自己的实现，默认实现全部离线可跑、可测试。

> 🎓 它也是一份**可以从零读懂的 Agent 工程教材**。[`DEVELOPMENT_STEPS.md`](DEVELOPMENT_STEPS.md) 按阶段讲清了每个模块“为什么这样设计”。

## 🚀 核心能力

<table>
<tr>
<td width="50%" valign="top">

### 🤖 Agent
- ReAct 循环 + Tool Calling
- 同一 Session 串行、不同 Session 并行
- 上下文按 Token 预算自动压缩
- 工具权限、超时、审计事件

### 🔌 Provider
- OpenAI 兼容接口，内置 OpenAI / DeepSeek / GLM / Qwen / Groq
- 流式 SSE，正确拼装分片的 Tool Call
- 按错误类型重试，支持 `Retry-After`，总耗时受 Deadline 约束
- Token 用量统计

### 📚 Knowledge（RAG）
- 文档导入：PDF、Office、HTML、Markdown，支持 OCR
- **BM25F + 向量混合检索**，可接 Reranker
- 引用溯源：来源、页码、Chunk 序号
- 版本化索引：历史、回滚、原子切换
- 离线评测：Recall@K、Precision@K、MRR
- 可接 Milvus、pgvector

</td>
<td width="50%" valign="top">

### 🧠 Memory
- 内存 / 文件 / GORM（PostgreSQL、SQLite）三种存储
- Version / CAS 乐观并发，冲突显式报错
- TTL、归档、分页、长期事实记忆
- 文件存储：Advisory Lock + fsync + 原子替换

### ⏱️ Tasks
- Worker 队列 + 五字段 Cron（时区、Misfire 策略）
- Lease 租约、指数退避、Dead Letter
- PostgreSQL `FOR UPDATE SKIP LOCKED` 领取任务
- 优雅关闭：停止接收新任务，排空已有任务

### 🛡️ Security & Reliability
- API Key、JWT（防 `alg:none` 与算法混淆）、RBAC
- 多租户隔离贯穿记忆、向量、任务
- SSRF 防护：在**连接时**校验解析出的 IP，挡住 DNS Rebinding
- 按租户限制请求频率、并发、Token、成本

### 📡 Observability & HTTP
- OpenTelemetry 桥接、Langfuse（异步上报）
- OpenAI 兼容的 `/v1/chat/completions` + SSE
- `/healthz`、`/metrics`、`/openapi.json`

</td>
</tr>
</table>

## ⚡ 快速开始

**30 秒跑起来，不需要任何 API Key：**

```bash
git clone https://github.com/H-outsider/CortexGo.git
cd CortexGo
go run ./cmd/cortexgo
```

```text
CortexGo provider=echo session=default
输入内容开始对话，/exit 退出。
you> 你好
agent> 收到：你好
```

**接入真实模型：**

```bash
# DeepSeek（默认模型 deepseek-chat）
CORTEXGO_PROVIDER=deepseek CORTEXGO_API_KEY=sk-xxx go run ./cmd/cortexgo

# 任意 OpenAI 兼容接口
CORTEXGO_PROVIDER=openai \
CORTEXGO_BASE_URL=https://api.openai.com \
CORTEXGO_MODEL=gpt-4o-mini \
CORTEXGO_API_KEY=sk-xxx \
go run ./cmd/cortexgo
```

**检索你自己的文档（混合检索 + 引用溯源）：**

```bash
CORTEXGO_BASE_URL=https://api.openai.com CORTEXGO_API_KEY=sk-xxx \
go run ./cmd/cortexgo -provider openai -embedding-model text-embedding-3-small \
  -knowledge-file ./docs/handbook.md -knowledge-query "年假怎么申请？"
```

每条结果都带引用 ID、来源文件、页码、Chunk 序号和得分。支持 `.md`、`.txt`、`.html`、`.pdf`、`.docx`、`.xlsx`、`.pptx`。

> 💡 也可以把配置写进项目根目录的 `.env`（参考 [`.env.example`](.env.example)），CLI 和飞书入口会自动向上查找并读取。已 `export` 的环境变量优先。运行 `go run ./cmd/cortexgo -h` 查看全部参数。

## 🧩 在代码里组合

CortexGo 的各个模块都通过接口连接。克隆仓库后，按需拼装即可：

```go
model, _ := provider.NewProvider("glm", provider.ModelConfig{
    APIKey: os.Getenv("GLM_API_KEY"),
    Model:  "glm-4-plus",
})

store, _ := memory.OpenFileStore("sessions.json")

tools := tool.NewRegistry()
_ = tools.Register(tool.CurrentTime())
_ = tools.Register(knowledge.SearchTool(index)) // 让模型自己检索知识库

// Langfuse 包一层异步 Sink，观测后端变慢也不会拖慢请求
langfuse := observability.NewAsyncSink(&observability.Langfuse{
    BaseURL:   "https://cloud.langfuse.com",
    PublicKey: os.Getenv("LANGFUSE_PUBLIC_KEY"),
    SecretKey: os.Getenv("LANGFUSE_SECRET_KEY"),
}, observability.AsyncSinkConfig{})
defer langfuse.Close(context.Background())

a := agent.New(model, store,
    agent.WithTools(tools),
    agent.WithTelemetry(langfuse),
    agent.WithEventSink(langfuse),
)

// 暴露为 OpenAI 兼容的 HTTP 服务，带 JWT 鉴权
server := api.NewServer(a)
server.Authenticate = security.JWTRequestAuthenticator(verifier)
_ = api.Serve(ctx, &http.Server{Addr: ":8080", Handler: server.Handler()})
```

## 🏗️ 架构

```mermaid
flowchart LR
    subgraph Entry["入口"]
        CLI[CLI]
        HTTP["HTTP / SSE<br/>OpenAI 兼容"]
        FS[飞书机器人]
    end

    subgraph Guard["安全与准入"]
        AUTH["API Key / JWT / RBAC"]
        ADM["准入控制<br/>频率·并发·Token·成本"]
    end

    AG(("Agent<br/>ReAct 循环"))

    subgraph Deps["可替换的依赖"]
        PR["Provider<br/>OpenAI·DeepSeek·GLM·Qwen·Groq"]
        TL["Tools<br/>Schema 校验·权限·审计"]
        KN["Knowledge<br/>BM25F + 向量 + Rerank"]
        MEM["Memory<br/>InMemory·File·GORM"]
    end

    subgraph Infra["基础设施"]
        TK["Tasks<br/>Queue·Cron·Lease"]
        OB["Observability<br/>OTel·Langfuse"]
        VDB[("Milvus / pgvector")]
        DB[("PostgreSQL / SQLite")]
    end

    CLI --> AG
    HTTP --> AUTH --> ADM --> AG
    FS --> AG
    AG --> PR
    AG --> TL --> KN
    AG --> MEM --> DB
    KN --> VDB
    TK --> DB
    AG -. 事件 .-> OB
```

| 目录 | 职责 |
| --- | --- |
| `internal/agent` | Agent 编排：ReAct 循环、会话锁、上下文压缩 |
| `internal/provider` | 模型接入：Chat、流式、重试、Embedding |
| `internal/tool` | 工具注册、JSON Schema 校验、超时与审计 |
| `internal/knowledge` | 文档解析、切分、BM25F、向量、混合检索、评测 |
| `internal/memory` | 会话与长期记忆存储 |
| `internal/tasks` | 异步任务、Cron、租约、死信 |
| `internal/security` | 鉴权、RBAC、租户隔离、SSRF、上传校验 |
| `internal/reliability` | 按租户的准入控制 |
| `internal/api` | HTTP 服务、SSE、OpenAPI |
| `internal/observability` | 事件 Sink、Langfuse、异步上报 |
| `internal/feishu` | 飞书长连接机器人 |

## 📈 性能

数据来自仓库自带的 benchmark（`make bench`），在 Apple M2 上测得：

| 场景 | 耗时 | 内存分配 |
| --- | --- | --- |
| BM25F 检索，2000 篇文档 | **0.46 ms** | 71 次 / 90 KB |
| BM25F 检索，100 篇文档 | **26 µs** | 71 次 / 12 KB |
| 混合检索（BM25F + 向量），1000 篇文档 | **0.41 ms** | 750 次 / 162 KB |
| 向量检索，5000 条 × 256 维 | **1.5 ms** | 66 次 / 171 KB |
| 一次工具调用（含 Schema 校验） | **1.6 µs** | 32 次 / 1 KB |
| 会话追加消息（会话已满 1000 条） | **0.21 µs** | 3 次 / 374 B |

BM25F 在建索引时预先算好词频，查询时不再重复分词；Top-K 用堆选取，不对全量结果排序。

## 💬 接入飞书机器人

使用飞书官方 Go SDK 的**长连接**接收消息，本地开发**不需要公网回调地址**。

<details>
<summary><b>📋 第一步：在飞书开放平台配置应用</b></summary>

1. 创建企业自建应用
2. 添加机器人能力
3. 订阅“接收消息”事件（`im.message.receive_v1`）
4. 开通“以应用的身份发消息”权限
5. （可选）开通 `im:message.group_msg`，让机器人读取群聊历史作为上下文
6. 发布应用

</details>

**第二步：启动**

```bash
export FEISHU_APP_ID=cli_xxx
export FEISHU_APP_SECRET=xxx
export CORTEXGO_PROVIDER=deepseek      # 必填；本地联调可以用 echo
export CORTEXGO_API_KEY=sk-xxx

go run ./cmd/cortexgo-feishu
```

机器人的行为：

- 💬 单聊直接回复；群聊**只在被 @ 时回复**，并引用原消息
- 📜 首次被 @ 时加载最近 20 条群消息作为上下文；没有权限时自动退化为只用运行期间收到的消息
- 🔂 同一条消息只回复一次（飞书重投也不会重复回答），同一个群的消息按顺序处理
- 🛑 退出时等待正在回答的消息最多 30 秒，不会把用户晾在半路
- 🎨 `CORTEXGO_FEISHU_EXTRA_PROMPT` 可以追加业务背景或回答口吻
- 🔐 凭证只从环境变量读取，日志里不记录消息正文和密钥

## 🔒 生产化清单

CortexGo 已经替你处理了：

- ✅ 鉴权与 RBAC，租户上下文贯穿记忆、向量、任务全链路
- ✅ 统一错误结构，内部错误只进日志和审计，不泄露给客户端
- ✅ HTTP 服务默认的读超时和空闲超时，防慢连接攻击
- ✅ 文档解析的大小、时间、路径、压缩炸弹限制
- ✅ 流式请求中途断开不会退还已消耗的 Token 预算

上线时你还需要根据环境补充：

- 数据库和缓存连接池、分布式 Session 锁
- 任务告警与 Dead Letter 运维
- 静态加密、密钥托管、敏感字段脱敏
- 通过 `DocumentSecurityPolicy.AllowedRoots` 配置按租户隔离的上传目录

<details>
<summary><b>统一错误结构示例</b></summary>

```json
{
  "error": {
    "code": "internal_error",
    "message": "request failed"
  }
}
```

原始错误通过 `Server.ErrorLogger`、`Queue.ErrorLogger` 和 Tool Audit 进入日志或审计通道。

</details>

## 🧪 质量

```bash
make ci        # gofmt、vet、测试、竞态检测、构建
make coverage  # 覆盖率报告
make bench     # 基准测试
```

- **437** 个测试，`go test -race` 无数据竞争，golangci-lint 零告警
- 各包测试覆盖率在 **75%–100%** 之间，安全相关包超过 **90%**
- 每个修复过的 bug 都有一个回归测试守着

## 🎓 学习路线

如果你想**从零理解一个 Agent 框架是怎么搭起来的**，[`DEVELOPMENT_STEPS.md`](DEVELOPMENT_STEPS.md) 是为你准备的：

```text
Go 基础 → Provider → Agent → Tool → RAG / Knowledge → Memory → 企业化
```

每个阶段都写清了要学的概念、对应的代码、动手练习和验收问题。

## 🤝 参与贡献

欢迎各种形式的贡献：

- 🐛 [提 Issue](https://github.com/H-outsider/CortexGo/issues) 报告 bug 或提需求
- 🔧 提 Pull Request（请先跑通 `make ci`，并为改动补测试）
- 📖 改进文档或学习路线
- 💡 分享你用 CortexGo 做的项目

## ⭐ Star History

如果 CortexGo 对你有帮助，**点一个 Star** 是对作者最大的鼓励 🙏

[![Star History Chart](https://api.star-history.com/svg?repos=H-outsider/CortexGo&type=Date)](https://star-history.com/#H-outsider/CortexGo&Date)

## 📄 许可证

本项目基于 [MIT License](LICENSE) 开源，可自由用于个人和商业项目。

---

<div align="center">

**Made with ❤️ and Go**

[⬆ 回到顶部](#-cortexgo)

</div>
