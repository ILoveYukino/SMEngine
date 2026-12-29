# Story Memory Engine

Story Memory Engine（SME）是面向长篇故事创作的记忆服务。它将人物、关系、剧情事实和设定保存在 PostgreSQL 中，通过 MCP 为写作模型召回相关上下文，并将新对话整理成待审核记忆。

## 功能

- 写作前通过 `story_recall` 按当前 prompt 检索；新剧情生成后通过 `story_ingest` 写回。
- 由 SME 服务端调用 OpenAI 兼容 LLM 抽取记忆，并通过 SiliconFlow Embeddings 生成向量。客户端只需提交上下文。
- 使用 PostgreSQL 全文检索和 pgvector 语义相似度进行混合召回，并扩展人物关系。
- 管理台提供人物关系网、剧情线和「悬念」视图。悬念合并展示伏笔与秘密，并保留各自类型；秘密支持模糊显示。
- 管理台「模型设置」页可配置 LLM 与 Embedding 供应商、Base URL、API Key 和模型，探测模型列表并测试真实接口连接。
- 抽取结果先进入 candidate 待审核；确认后才参与默认召回。记忆修改保留版本记录。
- 按 workspace、story、branch、thread 管理可见范围；thread 记忆默认私有，可申请晋升共享。

## 本机运行

需要 Docker Desktop（Linux containers）和 Docker Compose。

```powershell
Copy-Item .env.example .env
# 编辑 .env，设置随机 SME_API_TOKEN，并填写可选的模型 API Key
docker compose up --build
```

- 管理台：<http://localhost:8080/>
- 健康检查：<http://localhost:8080/health>
- MCP Streamable HTTP：<http://localhost:8080/mcp>

停止服务：`docker compose down`。数据库保存在 Docker volume `postgres_data`；`docker compose down -v` 会删除数据库数据。

## 配置

复制 `.env.example` 为 `.env`。`.env` 已被 Git 忽略，请勿提交 API key。

| 变量 | 说明 | 默认值 |
|---|---|---|
| `POSTGRES_PASSWORD` | Compose PostgreSQL 密码 | 需自行设置 |
| `SME_API_TOKEN` | HTTP API 与 MCP Bearer Token | 本地开发默认值，仅限本机 |
| `SME_LLM_API_KEY` | OpenAI 兼容聊天模型 API Key | 空 |
| `SME_LLM_BASE_URL` | 聊天模型 API 根地址 | `https://gcli.ggchan.dev/v1` |
| `SME_LLM_MODEL` | 聊天模型名称 | `pg-gemini-3.5-flash-lite` |
| `SILICONFLOW_API_KEY` | SiliconFlow Embeddings API Key | 空 |
| `SILICONFLOW_BASE_URL` | SiliconFlow API 根地址 | `https://api.siliconflow.cn/v1` |
| `SILICONFLOW_EMBEDDING_MODEL` | 向量模型（数据库使用 1024 维） | `BAAI/bge-m3` |
| `SME_LOG_FILE` | 日志文件路径 | `logs/sme.log` |

未配置 LLM key 时，手动记忆和全文检索可用，自动抽取不可用。未配置 Embeddings key 时，可使用全文检索，语义召回不可用。替换向量模型时请确认其输出维度为 1024。

也可以在管理台右上角打开「模型设置」。探测模型会读取供应商的 `/models` 接口；若供应商不支持模型列表，可手动填写模型 ID。连接测试会发起最小请求，Embedding 测试会检查数据库要求的 1024 维输出。配置保存在 PostgreSQL 的应用设置表中，保存后服务端立即使用；API Key 不会通过设置读取接口返回。

## MCP 接入

Codex CLI 或 IDE 扩展可在 `~/.codex/config.toml` 中设置：

```toml
[mcp_servers.story_memory_engine]
url = "http://127.0.0.1:8080/mcp"
bearer_token_env_var = "SME_API_TOKEN"
```

客户端环境变量 `SME_API_TOKEN` 必须与服务端 `.env` 一致。HTTP API 和 MCP 使用 `Authorization: Bearer <SME_API_TOKEN>`。

推荐流程：

1. 用 `story_threads` 选择目标故事和线程，用 `story_session` 获取活动 session。
2. 写作前调用一次 `story_recall`，传入 `session_id` 和当前用户 prompt。服务端完成范围过滤、混合检索、关系扩展和上下文组装。
3. 按返回的 `context_text` 和来源信息生成响应。
4. 新剧情生成后调用 `story_ingest`，将对话上下文提交给服务端抽取为待审核候选。
5. 在管理台审核候选；确认后的记忆才会进入默认召回结果。

`story_recall` 支持 `pov_character`、`audience`、`max_context_tokens` 和 `include_candidates`。默认不召回待审核候选；设置 POV 后会按角色知情情况过滤秘密。`story_ingest` 的 LLM 和 embedding 调用均在 SME 服务端执行。

## MCP 工具

| 工具 | 用途 |
|---|---|
| `story_threads` | 查找故事、线程和活动 session |
| `story_session` | 获取或创建线程活动 session |
| `story_recall` | 混合检索并返回写作上下文包 |
| `story_ingest` | 服务端抽取上下文并创建候选记忆 |
| `story_context` | 读取当前 session 可见上下文 |
| `memory_search` | 检索记忆 |
| `memory_capture` | 手动保存记忆 |
| `memory_promote` | 申请记忆范围晋升 |
| `plot_snapshot` | 保存剧情检查点 |

## HTTP API 摘要

除 `/health` 和静态管理台外，API 需要 Bearer Token。

| 路径 | 用途 |
|---|---|
| `/api/workspaces`、`/api/workspaces/{id}/stories` | workspace 和故事管理 |
| `/api/stories/{id}/branches`、`/api/branches/{id}/threads` | 分支和线程管理 |
| `/api/threads/{id}/sessions` | 会话管理 |
| `/api/memories`、`/api/memories/{id}` | 创建、检索、修改、归档记忆 |
| `/api/recall`、`/api/context` | 召回和上下文读取 |
| `/api/promotions`、`/api/promotions/{id}/review` | 记忆晋升审核 |
| `/api/extractions`、`/api/extractions/{id}` | 提交、查询和重试抽取任务 |
| `/api/snapshot` | 保存剧情检查点 |

## 项目结构

```text
cmd/sme/main.go          服务入口和配置
internal/sme/server.go   HTTP API、MCP、召回和抽取逻辑
migrations/              PostgreSQL schema 与 pgvector 索引
web/                     管理台
docs/recall-network-design.md
Dockerfile               容器构建
docker-compose.yml       PostgreSQL + SME 部署
```

本机 Go 构建：

```powershell
go build ./cmd/sme
```

## 当前范围

- 当前部署使用一个共享 Bearer Token，尚无用户账户或多租户身份管理。
- 晋升会复制记忆到目标范围，并保留原线程记录供追溯。
- 自动抽取结果需审核；人物、伏笔和秘密依赖模型及输入原文，不会补造原文没有的事实。
