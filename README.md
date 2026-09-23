# CortexGo

CortexGo 是一个使用 Go 构建的模块化 AI Agent 框架。

它把模型调用、工具执行、知识检索、记忆、任务调度和可观测性拆成可替换接口，
适合学习 Agent 工程，也适合作为企业应用的服务端基础。

## 能力概览

| 模块 | 核心能力 |
| --- | --- |
| Provider | OpenAI-compatible Chat、流式响应、Tool Calling、分类重试和 Token 统计 |
| Agent | ReAct 循环、工具权限、Session 串行化、上下文压缩和审计事件 |
| Knowledge | 文档导入、BM25F、向量检索、Reranker、Citation 和离线评测 |
| Memory | 内存、文件和 GORM Store，支持租户隔离、Version/CAS、TTL 和归档 |
| Tasks | Worker、Cron、Lease、指数退避、Dead Letter 和安全关闭 |
| Security | API Key、JWT、RBAC、CORS、SSRF 和文档解析保护 |
| Reliability | 请求、并发、Token 和成本的统一准入控制 |
| Observability | OpenTelemetry 桥接、Langfuse Sink 和统一事件抽象 |
| HTTP | 健康检查、Chat API、OpenAI-compatible API 和 SSE |

## 快速开始

```bash
go run ./cmd/cortexgo
```

### 接入飞书机器人

项目使用飞书官方 Go SDK 的长连接接收 `im.message.receive_v1` 事件，
本地开发不需要公网回调地址。

运行前需要在飞书开放平台完成以下配置：

1. 创建企业自建应用。
2. 添加机器人能力。
3. 订阅“接收消息”事件。
4. 开通“以应用的身份发消息”权限。
5. 发布应用。

启动机器人：

```bash
export FEISHU_APP_ID=cli_xxx
export FEISHU_APP_SECRET=xxx
export CORTEXGO_PROVIDER=openai
export CORTEXGO_BASE_URL=https://api.openai.com
export CORTEXGO_MODEL=gpt-4o-mini
export CORTEXGO_API_KEY=your-key

go run ./cmd/cortexgo-feishu
```

凭证只通过环境变量读取，不要提交到仓库。

其他行为：

- 飞书入口要求显式配置 `CORTEXGO_PROVIDER`
- 本地链路测试可以使用 `CORTEXGO_PROVIDER=echo`
- `CORTEXGO_FEISHU_EXTRA_PROMPT` 可以追加业务背景或回答口吻
- 单聊按会话 ID 回复
- 群聊引用原消息回复
- 当前只处理文本消息

#### 群聊上下文

如需加载群聊历史，请开通 `im:message.group_msg` 权限并重新发布应用。

机器人首次被 @ 时会加载最近 20 条文本消息，并在进程内缓存新消息。
未被 @ 的消息只记录、不回复；被 @ 时会将历史上下文和当前问题一起交给 Agent。

如果没有该权限，机器人会自动退化为只使用进程运行期间收到的消息。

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

也可以把配置放进项目根目录的 `.env`。

配置格式参考 [`.env.example`](.env.example)。
`.env` 已被 Git 忽略，CLI 和飞书入口会从当前目录向上自动查找并读取它。
终端中已 `export` 的环境变量优先级更高。

```bash
make ci       # 格式检查、vet、测试、竞态测试、构建
make coverage # 覆盖率
make bench    # 基准测试
```

## Provider 与观测

```go
model, _ := provider.NewProvider(
    "glm",
    provider.ModelConfig{
        APIKey: "your-key",
        Model:  "glm-4-plus",
    },
)

langfuse := &observability.Langfuse{
    BaseURL:   "https://cloud.langfuse.com",
    PublicKey: os.Getenv("LANGFUSE_PUBLIC_KEY"),
    SecretKey: os.Getenv("LANGFUSE_SECRET_KEY"),
}

a := agent.New(
    model,
    store,
    agent.WithTelemetry(langfuse),
    agent.WithEventSink(langfuse),
)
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

主要目录：

- `internal/agent`：Agent 编排
- `internal/api`：HTTP 和 SSE
- `internal/core`：核心抽象
- `internal/knowledge`：知识库
- `internal/memory`：会话与长期记忆
- `internal/observability`：可观测性
- `internal/provider`：模型 Provider
- `internal/tasks`：异步任务和 Cron

## 可靠性与一致性

### Session 与 Memory

- 同一租户、同一 Session 串行执行
- 不同 Session 和不同租户可以并行
- Session 锁支持 Context 取消和自动清理
- `FileStore` 使用 Advisory Lock、`fsync` 和原子替换
- `FileStore`、`InMemory` 和 `GORMStore` 支持 Version/CAS
- Session 支持 TTL、分页、归档和消息数量限制

版本冲突会返回 `ErrVersionConflict`，不会静默覆盖其他请求写入的历史。

### HTTP 与准入控制

- 日志记录真实状态码、响应大小和耗时
- 普通响应和 SSE 使用统一错误结构
- 内部错误通过 Error Logger 或审计通道记录完整 Cause
- CORS 使用可配置白名单
- 支持 CSP、Referrer-Policy 和 Permissions-Policy

`reliability.AdmissionController` 在同一个租户决策中检查：

- 请求频率
- 当前并发数
- Token 预算
- 成本预算

### Provider

- 限制非流式响应体大小
- 区分连接错误、超时、HTTP 429、HTTP 5xx 和不可重试错误
- HTTP 429 支持 `Retry-After`
- 总重试时间受请求 Deadline 限制
- Stream 会监听客户端 Context
- 回调失败会立即取消上游请求
- 不完整的流式响应不会作为正常 Assistant 消息持久化

### Knowledge

文档生命周期：

- `VersionedIndex` 维护不可变版本和 Current 指针
- 支持查看历史、回滚和删除指定版本
- `AsyncImporter` 按解析、切分、Embedding 和建索引分阶段执行
- 导入任务记录进度、失败阶段和失败原因

检索质量：

- BM25F 使用语料级 IDF、长度归一化和字段权重
- `WithReranker` 支持接入二阶段排序模型
- 结果分别返回 Lexical、Vector、Rerank 和最终分数
- Citation 包含来源、页码和 Chunk 序号
- 离线评测输出 Recall@K、Precision@K、MRR 和 HitRate@K

向量一致性：

- 索引保存 Embedding Model、Dimension 和格式版本
- 写入、查询和重新打开索引时校验维度
- 切换 Embedding Model 时返回明确错误
- `FileVectorIndex` 使用临时文件、`fsync` 和原子替换
- 生产环境可以接入 `MilvusVectorStore` 或 `PGVectorStore`

文档解析安全：

- 限制文件大小、抽取文本大小和解析时间
- 校验扩展名与 MIME
- 拒绝越界路径和符号链接
- 检查 Zip Slip、加密条目和压缩炸弹
- 默认拒绝 Office 和 HTML 外部资源

生产环境应通过 `DocumentSecurityPolicy.AllowedRoots`
配置租户隔离的上传暂存目录。

### Tasks

- PostgreSQL 使用 `FOR UPDATE SKIP LOCKED` 领取任务
- Lease 过期后允许其他 Worker 接管
- 支持指数退避、最大尝试次数和 Dead Letter
- Worker Panic 会被隔离
- `Queue.Shutdown` 停止接收新任务并排空已有任务
- `Queue.Wait` 等待任务到达终态
- Cron 支持标准五字段表达式、时区和 Misfire 策略

## 生产化说明

框架通过接口隔离数据库、队列、缓存、向量库和观测后端。

生产部署建议接入 PostgreSQL、Redis、Milvus 和 OpenTelemetry Collector，
并根据业务环境补充以下能力：

- 数据库和缓存连接池
- 分布式 Session 锁
- 任务告警和 Dead Letter 运维
- 备份加密与密钥托管
- 敏感字段脱敏
- 租户级上传目录隔离

`FileStore` 提供跨进程 Advisory Lock、Version/CAS 和原子落盘。
`GORMStore` 提供基于数据库事务和行锁的版本化会话存储，可接入 PostgreSQL。

本地实现不提供静态加密、复杂 OCR 版面恢复和持久化导入任务进度。
这些能力应由正式基础设施或专用适配器承担。

安全层提供 API Key、JWT、RBAC、SSRF 校验、Prompt 清理和审计脱敏。
多租户入口应始终通过 `security.WithTenant` 建立租户上下文。

HTTP 和 SSE 使用统一错误结构：

```json
{
  "error": {
    "code": "internal_error",
    "message": "request failed"
  }
}
```

原始错误通过 `Server.ErrorLogger`、`Queue.ErrorLogger` 和 Tool Audit
进入日志或审计通道，不会写入客户端响应。

HTTP 鉴权可以直接接入：

```go
server.Authenticate = security.APIKeyRequestAuthenticator(store)
```

或者使用 JWT：

```go
server.Authenticate = security.JWTRequestAuthenticator(verifier)
```

认证成功后，租户和角色会进入请求上下文并参与 RBAC 判断。

详细的分阶段学习与开发说明见
[`DEVELOPMENT_STEPS.md`](DEVELOPMENT_STEPS.md)。

欢迎提交 Issue 或 Pull Request。
