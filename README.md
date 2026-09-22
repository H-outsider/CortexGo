# CortexGo

CortexGo 是一个使用 Go 构建的模块化 AI Agent 框架。它把模型调用、工具执行、知识检索、记忆、任务调度和可观测性拆成可替换接口，适合学习 Agent 工程，也适合作为企业应用的服务端基础。

## 能力概览

- **模型 Provider**：OpenAI-compatible Chat、流式响应、Tool Calling、超时、重试和 Token 统计；提供 GLM、DeepSeek、Qwen、Groq 预设。
- **ReAct Agent**：模型与工具多轮循环、权限校验、超时、审计，以及 `run/model/tool` 事件流。
- **知识库**：txt/Markdown/HTML/PDF/Office 导入，OCR 检测，Unicode 分块，BM25 风格词法检索、向量检索、Hybrid Search、metadata 过滤、文档版本和增量导入。
- **向量存储**：本地持久化 VectorDatabase，以及 Milvus 适配器。
- **记忆系统**：`FileStore`/`GORMStore` 会话持久化、跨进程锁与 Version/CAS、长期事实、隐私策略、TTL、按用户遗忘和 Token 预算上下文压缩。
- **任务平台**：异步 Worker 队列、Cron 调度、GORM/PostgreSQL 持久化、原子 Lease 领取、指数退避重试和 DeadLetter。
- **可靠性与成本**：租户级请求/Token/成本预算、并发背压、Redis/PostgreSQL 适配契约、备份恢复工具。
- **可观测性**：统一 Task/Run/Event/Tool 抽象，OpenTelemetry 桥接接口和 Langfuse ingestion sink。
- **HTTP 服务**：`/healthz`、`/chat`、OpenAI-compatible `/v1/chat/completions`、SSE 流式响应和基础指标。

## 快速开始

```bash
go run ./cmd/cortexgo
```

### 接入飞书机器人

项目使用飞书官方 Go SDK 的长连接接收 `im.message.receive_v1` 事件，因此本地开发不需要公网回调地址。先在飞书开放平台创建企业自建应用，添加机器人能力，订阅“接收消息”事件，并开通“以应用的身份发消息”权限。发布应用后运行：

```bash
FEISHU_APP_ID=cli_xxx FEISHU_APP_SECRET=xxx \
CORTEXGO_PROVIDER=openai CORTEXGO_BASE_URL=https://api.openai.com \
CORTEXGO_MODEL=gpt-4o-mini CORTEXGO_API_KEY=your-key \
go run ./cmd/cortexgo-feishu
```

凭证只通过环境变量读取，不要提交到仓库。飞书入口要求显式配置 `CORTEXGO_PROVIDER`，避免生产环境误用 Echo 复读模型；本地只测试飞书消息链路时可显式设置 `CORTEXGO_PROVIDER=echo`。可通过 `CORTEXGO_FEISHU_EXTRA_PROMPT` 追加业务背景、回答口吻或团队约定。单聊按会话 ID 发送消息，群聊引用原消息回复；当前只接收文本消息，并会清理机器人自身的 @ 提及后再交给 Agent。

群聊上下文：在飞书开放平台为应用开通「读取群聊中所有消息」权限（`im:message.group_msg`）并重新发布后，机器人会在首次被 @ 时从飞书历史消息 API 加载最近 20 条文本消息，并持续缓存新消息（仅内存，重启后再次按需加载）；未被 @ 的消息只记录不回复，被 @ 时会把历史上下文和当前问题一起交给 Agent。未开通该权限时机器人只能收到 @ 它的消息，功能自动退化为仅使用进程运行期间收到的消息。

接入模型：

```bash
CORTEXGO_PROVIDER=openai CORTEXGO_BASE_URL=https://api.openai.com \
CORTEXGO_MODEL=gpt-4o-mini CORTEXGO_API_KEY=your-key \
go run ./cmd/cortexgo
```

接入 DeepSeek（CLI 与飞书入口相同，默认模型为 `deepseek-chat`）：

```bash
CORTEXGO_PROVIDER=deepseek CORTEXGO_API_KEY=your-key \
go run ./cmd/cortexgo
```

也可以把配置放进项目根目录的 `.env`（参考 `.env.example`，该文件已被 git 忽略）。CLI 和飞书入口启动时会从当前目录向上自动查找并读取它，终端里已 `export` 的环境变量优先级更高。

```bash
make ci       # 格式检查、vet、测试、竞态测试、构建
make coverage # 覆盖率
make bench    # 基准测试
```

## Provider 与观测

```go
model, _ := provider.NewProvider("glm", provider.ModelConfig{APIKey: "your-key", Model: "glm-4-plus"})
langfuse := &observability.Langfuse{BaseURL: "https://cloud.langfuse.com", PublicKey: os.Getenv("LANGFUSE_PUBLIC_KEY"), SecretKey: os.Getenv("LANGFUSE_SECRET_KEY")}
a := agent.New(model, store, agent.WithTelemetry(langfuse), agent.WithEventSink(langfuse))
```

## 架构

```text
HTTP / CLI → Agent (ReAct + Memory + Tools)
                 ├─ Provider (OpenAI-compatible / GLM / DeepSeek / ...)
                 ├─ Knowledge (Loader / BM25 / Vector / Milvus)
                 ├─ Tasks (Queue / Cron / GORM)
                 ├─ Core (Task / Run / Event / Tool)
                 └─ Observability (OTel bridge / Langfuse)
```

主要目录：`internal/agent`（编排）、`internal/provider`（模型）、`internal/knowledge`（知识库）、`internal/memory`（记忆）、`internal/tasks`（任务）、`internal/core`（抽象）、`internal/observability`（观测）、`internal/api`（HTTP）。

## 可靠性与一致性

- **Memory 写入**：`FileStore` 使用 sidecar advisory lock、锁内重新加载、fsync 和原子 rename；`FileStore`、`InMemory`、`memory.GORMStore` 支持 Version/CAS，过期的整轮对话提交会返回 `ErrVersionConflict`，不会静默覆盖。
- **HTTP 错误边界**：普通响应和 SSE 统一返回稳定错误码与简短消息；Provider、工具、任务和未知内部错误通过 `Server.ErrorLogger`、`Queue.ErrorLogger` 或审计通道记录完整 cause。
- **任务领取**：`tasks.GORMStore` 在 PostgreSQL 上使用 `FOR UPDATE SKIP LOCKED`，其他数据库使用候选重试加条件更新；过期 lease 可重新领取，旧 Worker 无法完成已被接管的任务。
- **任务重试**：`RetryPolicy` 提供最大尝试次数和指数退避；`Retryable` 错误进入 `Retrying`，永久错误或达到上限后进入 `DeadLetter`，避免无限重试。

## 生产化说明

框架通过接口隔离数据库、队列、缓存、向量库和观测后端。生产部署建议接入 PostgreSQL、Redis、Milvus、OpenTelemetry Collector，并补充连接池、分布式锁、任务重试/死信、备份加密、敏感字段脱敏和租户隔离。

当前 `FileStore` 的会话存储已提供跨进程 advisory lock、版本/CAS 冲突检测和原子落盘；`GORMStore` 提供基于数据库事务和行锁的版本化会话存储，可直接接入 PostgreSQL。本地实现不提供静态加密、完整 BM25 IDF、复杂 OCR 版面恢复和持久化任务进度，这些能力应由正式基础设施或专用适配器承担。

安全层提供 API Key/JWT、RBAC、租户上下文与 Memory/Knowledge 隔离包装器、SSRF URL 校验、上传路径/类型校验、Prompt 清理和审计脱敏。多租户使用时应始终通过 `security.WithTenant` 建立请求上下文。

HTTP 和 SSE 错误统一返回 `{"error":{"code":"...","message":"..."}}`，Provider、工具、任务和未知内部错误只暴露稳定错误码与简短信息。原始错误通过 `Server.ErrorLogger`、`Queue.ErrorLogger` 和 Tool Audit 进入日志/审计，不会写入面向客户端的响应。

HTTP 鉴权可直接接入：`Server.Authenticate = security.APIKeyRequestAuthenticator(store)` 或 `security.JWTRequestAuthenticator(verifier)`，认证成功后租户和角色会进入请求上下文并参与 RBAC 判断。

详细的分阶段学习与开发说明见 [`DEVELOPMENT_STEPS.md`](DEVELOPMENT_STEPS.md)。欢迎提交 Issue 或 Pull Request。
