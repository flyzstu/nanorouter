# nanorouter

为 Agent、Open WebUI 等下游提供一个 OpenAI 兼容入口，并把逻辑模型名路由到多个独立上游。若上游在返回首个成功响应前发生网络错误，返回候选级的 `401/403/404`，或返回 `408`、`425`、`429`、`500/502/503/504`，聚合路由会切换至下一个可用候选；`400/422` 等请求错误不会触发切换。

已实现：

- `POST /v1/chat/completions`
- `POST /v1/responses`（包括 SSE 原样透传）
- `POST /v1/messages`（Anthropic Messages 透传，含无 `/v1` 兼容形式）
- `GET /v1/models`（`name` 发布人类可读显示名，`metadata` 发布 `context_length`、`supported_reasoning_levels`、`messages: true`（整条路由都是 Anthropic 候选时）与 `input_modalities`（路由里有候选声明 `vision` 时））
- `nanorouter login zcode`：ZCode Coding Plan 设备码登录子命令（`login` 命令组按供应商拆分，另有 `login mistral` / `login qwen`）
- 每个上游的加权轮转、429/错误冷却与请求内指数退避重试
- SQLite 调用账本、Prometheus `/metrics`
- Chat Completions 与 Responses 的非流式/流式 `usage` 采集
- 将受支持的 Responses 请求适配至只提供 Chat Completions 的 SenseNova 上游
- llama.cpp `llama-server` 本地上游（可直接填写服务根地址）

## 依赖

- `net/http`：HTTP 客户端、代理与 SSE
- `github.com/go-chi/chi/v5`：本地 API 路由
- `github.com/ncruces/go-sqlite3/driver`：纯 Go/WASM SQLite 驱动（按项目要求）
- `github.com/prometheus/client_golang`：指标导出
- `go.uber.org/zap`：结构化 JSON 日志
- `gopkg.in/yaml.v3`：路由配置

## 启动

```sh
cp config.example.yaml config.yaml
export NANOROUTER_API_KEY='replace-with-a-local-secret'
export OPENROUTER_API_KEY='...'
export GROQ_API_KEY='...'
go run ./cmd/nanorouter --config config.yaml
```

CLI 基于 cobra：`nanorouter --help` 列出全部命令与旗标（`-c` 是 `--config` 的短写），
`nanorouter --version` 查看构建注入的版本号（本地构建默认 `dev`，`make build` 注入
git tag/describe，容器镜像由 CI 传入 tag 或分支名），子命令 `login zcode` 见
[ZCode Coding Plan 上游](#zcode-coding-plan-上游anthropic-messages-网关)。注意旗标
是双横线风格：旧命令行的 `--config` 需改为 `--config` 或 `-c`。

日志语言和最低输出等级可在配置文件中设置：

```yaml
logging:
  language: zh-CN # en 或 zh-CN，默认 en
  level: INFO     # DEBUG、INFO、WARN 或 ERROR，默认 INFO
  format: text    # text 或 json，默认 text
  color: true     # 文本日志是否显示彩色等级，默认 true
```

中文模式只翻译日志消息；用于检索和告警的结构化字段名及 `event` 值保持英文稳定。默认输出
带颜色的 `key=value` 文本；日志采集系统需要 JSON 时可设置 `format: json`，此时 `color` 不生效。
`--debug` 会强制使用彩色文本日志，并将本次启动的日志等级覆盖为 `DEBUG`。

## 数据库

默认使用 SQLite；旧的字符串形式 `database: ./nanorouter.db` 仍兼容。新的对象形式可明确指定
驱动和连接信息：

```yaml
database:
  driver: sqlite
  dsn: ./nanorouter.db
```

也支持 PostgreSQL（使用 `github.com/lib/pq`）。连接串应通过环境变量提供，避免数据库凭据写入
YAML；`lib/pq` 支持 `postgres://` 与 `postgresql://` DSN：

```yaml
database:
  driver: postgres
  dsn_env: NANOROUTER_POSTGRES_DSN
```

```sh
export NANOROUTER_POSTGRES_DSN='postgresql://nanorouter:replace-me@postgres:5432/nanorouter?sslmode=require&connect_timeout=5'
go run ./cmd/nanorouter --config config.yaml
```

两种数据库共享 `llm_requests` 账本表和迁移逻辑；PostgreSQL 会使用其原生参数占位符，SQLite
继续使用原有的 `?` 占位符。

## 容器运行

镜像运行阶段使用 Distroless 静态 Debian 基础镜像，以非 root 用户运行，默认读取
`/etc/nanorouter/config.yaml`；请挂载自己的配置文件，并以环境变量传入其中
`api_key_env` 引用的密钥。SQLite 数据库默认写入
`/var/lib/nanorouter`，生产环境应为该目录挂载持久卷。

```sh
docker build -t nanorouter:local .
docker run --rm -p 8080:8080 \
  --env NANOROUTER_API_KEY \
  --env OPENROUTER_API_KEY \
  --mount type=bind,src="$PWD/config.yaml",dst=/etc/nanorouter/config.yaml,readonly \
  --mount type=volume,src=nanorouter-data,dst=/var/lib/nanorouter \
  nanorouter:local
```

仓库的 Gitea Actions 工作流只在**推送 tag** 时构建镜像（`main` 分支 push 与 Pull Request 都不触发，
避免同一次发布被 main push 和 tag push 各构建一遍）；`workflow_dispatch` 用于手动重跑。
tag 构建把产物推送到同名 Gitea 容器包，同时打三个标签：
`coding.fly97.fun/fly97/nanorouter:<commit-sha>`、`coding.fly97.fun/fly97/nanorouter:<tag>`
与 `coding.fly97.fun/fly97/nanorouter:latest`；手动触发非 tag 引用时推 `:<commit-sha>` 与 `:main`。

推送前需在仓库 Actions Secrets 设置 `REGISTRY_USERNAME`（PAT 所属用户名）和
`REGISTRY_TOKEN`（具有 Package Read/Write 权限的个人访问令牌）。Gitea 的内置作业令牌
在部分版本无法发布 OCI 包，因此工作流不依赖它。

将 `config.yaml` 中每一个 `model` 改为供应商当前实际支持的模型 ID，并为非 OpenAI 兼容供应商填入其兼容 API 基地址。只有实际支持 Responses API 的候选才应设为 `responses: true`；否则该候选只会参与 Chat Completions 路由。

## llama-server 本地上游

启动模型时建议用 `--alias` 固定其模型 ID，并避免与网关监听端口冲突：

```sh
llama-server -m ./model.gguf --alias local-llama --host 127.0.0.1 --port 8081
```

配置 `llama_server: true` 后，`base_url` 填服务根地址即可，网关会请求
`http://127.0.0.1:8081/v1/chat/completions`；无需人为补写 `/v1`。未使用
`--api-key` 时省略 `api_key_env`，不会发送 Authorization 请求头：

```yaml
routes:
  local-llama:
    strategy: weighted_round_robin
    candidates:
      - id: llama-server-local
        base_url: http://127.0.0.1:8081
        model: local-llama
        llama_server: true
        responses_via_chat_completions: true
```

上述配置对各版本稳定的 Chat Completions 接口生效；`/v1/responses` 请求经受限的
Responses→Chat 适配。若部署的 llama-server 已验证原生 Responses 兼容性，可改为
`responses: true`，以保留原始 Responses 字段。

## 候选并发与排队

候选可用 `max_concurrency` 保护本地模型或限额较小的上游。槽位从请求发往上游开始占用，
直到完整非流式响应或 SSE 流结束后释放；满载时最多等待 `queue_timeout`，超时会尝试同一路由
的其他候选，仍无可用槽位则返回 `429`（错误码 `upstream_concurrency_limit`）。未配置
`max_concurrency` 时不限制并发；`queue_timeout: 0s` 表示不排队、立即拒绝。

```yaml
- id: llama-server-local
  max_concurrency: 1
  queue_timeout: 30s
```

`attempt_timeout` 限制一次候选调用的完整生命周期，包括等待响应头、非流式正文和 SSE 流。超时发生在尚未向下游发送内容前时可继续故障切换；SSE 已经开始后只能终止该流，不能安全拼接另一模型。`0s` 表示只使用全局 `request_timeout`。

可选的自适应并发使用 AIMD：出现排队且 TTFB 达标时逐步加一，收到 429 或 TTFB 超过目标两倍时减半，并始终限制在 `min_concurrency` 与 `max_concurrency` 之间：

```yaml
max_concurrency: 32
queue_timeout: 2s
attempt_timeout: 60s
adaptive_concurrency: true
min_concurrency: 2
target_ttfb: 2s
```

## 全局背压

候选并发限制保护单个上游，全局背压保护网关进程。它在读取请求体前占用准入槽，因此上游整体变慢时，最多只有 `max_inflight + max_queue` 个生成请求占用网关资源。队列已满或等待超过 `queue_timeout` 时返回 `429 gateway_overloaded` 并带 `Retry-After: 1`；`max_inflight: 0`（默认）表示关闭。

```yaml
backpressure:
  max_inflight: 512
  max_queue: 128
  queue_timeout: 1s
```

## SenseNova 的 Responses 适配

SenseNova 候选使用 `responses_via_chat_completions: true` 时，下游可以照常请求 `/v1/responses`，网关会向上游调用 Chat Completions，并把结果包装回 Responses 格式。

SenseNova 目前推荐使用 `token.sensenova.cn/v1` 端点，该端点为标准 OpenAI Chat Completions 接口，无需额外适配配置。当前支持两个模型：

| 模型 ID | 说明 |
|---|---|
| `sensenova-6.7-flash-lite` | 轻量多模态，支持图像输入、工具调用、并行工具调用 |
| `deepseek-v4-flash` | 高性能对话模型，默认启用思考模式，支持工具调用与 JSON Output |

```yaml
- id: sensenova-flash-lite
  base_url: https://token.sensenova.cn/v1
  api_key_env: SENSENOVA_API_KEY
  model: sensenova-6.7-flash-lite
  responses_via_chat_completions: true
  max_tokens_limit: 65536

- id: sensenova-deepseek-v4-flash
  base_url: https://token.sensenova.cn/v1
  api_key_env: SENSENOVA_API_KEY
  model: deepseek-v4-flash
  responses_via_chat_completions: true
  max_tokens_limit: 65536
```

两个模型均支持 `reasoning_effort`（`"low"` / `"medium"` / `"high"` / `"none"`）。DeepSeek V4 Flash 思考模式下 Chat Completions 响应中会额外包含 `reasoning_content` 字段（推理过程），普通 Chat 请求会直接透传；Responses 适配无法把它伪装成原生 reasoning Item。

`max_tokens_limit` 会在选中候选后，把 Chat Completions 的 `max_tokens` /
`max_completion_tokens`、Responses 的 `max_output_tokens`，以及适配器生成的自定义 token
字段约束到 `[1, limit]`。因此 SenseNova 不会再因下游请求超过 `65536`（或传入 `0`）而返回
`field MaxTokens invalid`，同时原始值仍可供故障切换到限制不同的其他候选使用。

若路由中同时存在不支持 `reasoning_effort` 的其他候选（如 Groq、Agnes、Cerebras），应在那些候选上配置 `drop_request_fields: [reasoning_effort]`。Mistral Vibe 的思考型模型（`mistral-large-4-0` low/medium/high、`mistral-medium-3.5` none/high、`zai-glm-5-3*`）接受该字段，无需清洗；可用档位也可从 `/model-catalog` 的 `parameters.reasoning` 直接读到（见"Mistral Vibe 上游"）。清洗在选中候选后不影响故障转移时其他候选接收该字段的能力。

适配器支持：`input`（文本/图片消息及手动回传的 `output_text`）、`instructions`、常用采样参数、`max_output_tokens`、`reasoning.effort`、`text.verbosity`、`text.format` 结构化输出、自定义函数 `tools` / `tool_choice` / `parallel_tool_calls`、`function_call` / `function_call_output`、流式事件与 usage。Chat 返回的函数调用、拒绝和 token 截断状态也会转换为对应 Responses Item 或状态。

这不是 100% 的 API 等价层。`web_search`、`file_search`、Code Interpreter、MCP 等 OpenAI 托管工具，`previous_response_id` / Conversations 状态链、`background`、prompt 模板和 reasoning summary 没有纯 Chat Completions 等价物，会返回 `400 unsupported_response_feature`，不会静默丢弃。各上游对函数调用、严格 JSON Schema、推理参数的支持仍可能不同，可用候选级字段清洗处理无副作用的参数差异；需要完整 Responses 语义时应使用 `responses: true` 的原生候选。

Mistral Medium 3.5 使用 `https://api.mistral.ai/v1`、模型 ID `mistral-medium-3-5`，原生支持 Chat Completions；示例为其开启 Responses→Chat 适配。所有候选均可设置 `enabled: false` 临时下线，无需删除密钥或配置。未设置 `enabled` 时默认启用；全部候选均禁用的路由不会出现在 `/v1/models`。

Cerebras 的 `gpt-oss-120b` 使用 `https://api.cerebras.ai/v1`，原生支持 Chat Completions、流式、函数调用与结构化输出；示例为其启用 Responses→Chat 适配。普通 Chat 请求会完整透传工具调用；经适配的 Responses 请求仍只支持本文前述可无损映射的字段。

## Nous Research Hermes 上游

Nous Research 提供 OpenAI 兼容的 Chat Completions 接口，基础地址为
`https://inference-api.nousresearch.com/v1`。示例接入 `Hermes-4.3-36B`，并使用
`NOUS_API_KEY` 环境变量传入 API Key；下游请求 `/v1/responses` 时由网关适配到 Chat Completions：

```yaml
- id: nous-hermes-4-3-36b
  base_url: https://inference-api.nousresearch.com/v1
  api_key_env: NOUS_API_KEY
  model: Hermes-4.3-36B
  expose_as: hermes-4.3-36b
  weight: 1
  enabled: true
  responses_via_chat_completions: true
```

Nous 的 Free 级别有独立的 RPM/TPM 限制；请先确认账户额度和 `NOUS_API_KEY` 有效，再将生产部署模板中的候选设为 `enabled: true`。

## 智谱 GLM 上游（AI Coding Plan）

网关全面接入智谱专有编码端点 `https://open.bigmodel.cn/api/coding/paas/v4`，环境变量支持 `ZHIPU_API_KEY`（或 `ZHIPUAI_API_KEY`）。模型支持 `glm-5.3` 与 `glm-5.3-flash`，并深度模拟 OpenCode 客户端协议（伪装 User-Agent、自动注入 thinking 思维链与流式 include_usage、透传会话亲和性头，并剔除不支持的缓存字段）。下游可直接通过通用端点 `/v1/chat/completions`（指定 `model: glm-5.3` 或路由名 `zhipuaicoding`）访问，也可使用 `/zhipu-aicoding/v1`（或 `/zhipuaicoding/v1`）专属端点路径。

## ZCode Coding Plan 上游（Anthropic Messages 网关）

网关接入智谱 ZCode Coding Plan 的 Anthropic Messages 网关（`https://zcode.z.ai`）。该上游是 Anthropic 协议：候选声明 `anthropic: true` 后原生服务网关新增的 `/v1/messages` 端点（Anthropic 形状客户端如 Claude Code、dsh 直接接入，SSE 同方言透传）；OpenAI 协议下游则继续请求 `/v1/chat/completions` 或 `/v1/responses`，网关自动完成 Chat↔Messages 双向翻译（Responses 走 Responses→Chat→Messages 链式降级）。

`simulate_zcode: true` 深度模拟 ZCode 桌面客户端：发送 `User-Agent: ZCode/3.14.0` 与完整 CLI 身份/平台指纹头、`anthropic-version: 2023-06-01`、`x-api-key` + `Authorization: Bearer` 双凭据头，以及归因 id（`x-request-id`、`x-session-id`、`x-session-affinity`、`x-zcode-trace-id`）；会话 id 从对话首个 user turn 稳定派生（sha256 截断，不可逆），请求/追踪 id 每请求全新。上游路径按 `anthropic_messages_path`（显式覆盖）→ 渠道网关路径 → `v1/messages` 解析；`/v1/messages` 与 `/messages` 两个端点形式等价。对非 anthropic 路由请求 `/v1/messages` 会得到 503（Anthropic 错误信封）——该端点不服务 OpenAI 候选。`zcode_channel` 选择渠道（`bigmodel` 国内 ultra 路径 / `zai` 海外 ultra-zai 路径）——渠道是凭据的属性，同一批 `GLM-5.3` / `GLM-5.3-Flash` 模型在两个渠道上服务。

```sh
# 首次使用：设备码登录，兑换并验证 Coding Plan key，写入 ~/.nanorouter/zcode_token.json
nanorouter login zcode --channel bigmodel        # 或 --channel zai
# 其余旗标：-gateway <origin>、-timeout <duration>、-no-browser
```

也可以在网关运行中通过 HTTP 发起登录，省去登录宿主机这一步：

```sh
# 发起并返回授权链接（202）；链接同时写入网关日志
curl -X POST "http://127.0.0.1:8080/zcode/login" -H "Authorization: Bearer $NANOROUTER_API_KEY"
# 可选 ?channel=zai 换渠道

# 在浏览器里打开返回的 auth_url 完成授权，然后轮询进度直到 succeeded
curl "http://127.0.0.1:8080/zcode/login" -H "Authorization: Bearer $NANOROUTER_API_KEY"
```

授权完成后凭据落盘即生效，**无需重启网关**：凭据按请求实时读取，仅有 5 秒进程内缓存。状态机为 `idle → awaiting_authorization → exchanging → succeeded/failed`，设备码过期后自动回到可触发状态（再次 POST 即可）。同一时刻只允许一条登录链在进行，并发 POST 返回 409 与当前状态。

两个端点都在 `auth_env` 之内且**不接受浏览器的 Basic 回退**——它们能让调用方以网关身份登录第三方账号。`auth_env` 未配置时鉴权中间件直接放行，故**无鉴权实例上不要暴露这两个端点**。容器部署时凭据写入 `~/.nanorouter/`（即 `$HOME`），需保证该路径可写（根文件系统只读时把 `HOME` 指向 emptyDir）。

凭据按优先级解析：`api_key_env` 环境变量（支持 `ZCODE_API_KEY` 等自定义名）→ `zcode_token_file: true` 时回退读取 `~/.nanorouter/zcode_token.json`（login zcode 写入）→ **ZCode 桌面/CLI 的官方凭据文件 `~/.zcode/v2/credentials.json`**（只读解密，AES-256-GCM；`ZCODE_CREDENTIAL_SECRET` 环境变量优先，未设置时用同机默认推导串 `zcode-credential-fallback:{platform}:{homedir}:{username}`；机器上已登录 ZCode 时无需重复登录。注意该变量要填**种子串本身**，不是它的 SHA-256——填错会导致解密静默失败、凭据降级为空）→ 参考客户端的 `~/.zcode_coding_plan_token.json`（只读；过期或 `eyJhbGci` 平台 JWT 会自动跳过）。登录链在落盘前会用一次 `max_tokens: 1` 请求向网关验证 key，拒绝即失败，绝不存储网关不接受的凭据；OAuth token 与平台 JWT 一并保存于凭据文件。

翻译边界（显式 400 `unsupported_openai_feature`，不静默丢弃）：`n > 1`、`response_format` 结构化输出、非零 `presence/frequency_penalty`、`logit_bias`、`logprobs`、`top_logprobs`。下游未携带 `max_tokens` / `max_completion_tokens` 时，Messages 协议要求必填，网关默认注入 `max_tokens: 4096`——需要更长输出请显式传 `max_tokens`。已知无声降级记录于 design.md：assistant 历史的 `reasoning_content`（Anthropic 要求思维块签名，未签名的无法回传）、OpenAI 记账字段（`store`/`metadata` 等），以及白名单映射的自然舍弃 `parallel_tool_calls`/`verbosity`（流式 Responses 链上的 thinking_delta 同样不进入 Responses 事件）。`reasoning_effort` 映射为 thinking 预算（minimal→1K … max→32K），预算不足 `max_tokens` 时钳制，`"none"` 关闭。流式 usage 从 `message_start`（输入侧）与 `message_delta`（累计输出侧）合并采集，账本与 OpenAI 上游同一张表。

## Mistral Vibe 上游（浏览器登录）

网关支持 Mistral Vibe：`nanorouter login mistral` 通过浏览器完成 PKCE 登录
（对齐 mistral-vibe 客户端的 sign-in / poll / exchange 流程），换取的 Mistral
平台 API key 写入 `~/.nanorouter/mistral_token.json`（0600，原子写入）。上游是
OpenAI 兼容的 Chat Completions，但响应形状有偏差：thinking 模型把 `content`
返回成 parts 数组、流式 chunk 带私有字段 `p`、usage 内联在最后一个内容帧且
不补 `choices:[]` 独立帧、错误体是扁平对象而非 `{"error": {...}}` 信封。开启
`mistral_compat: true` 后网关在响应方向规整成标准 OpenAI 形状（thinking 移入
`reasoning_content`），请求体与凭据逻辑不变。唯一需要路由侧配合的是 `store`
字段：OpenAI 客户端（例如 omp）默认发送 `store: false`，Mistral 会以 422
`invalid_request_error` 拒绝，因此在候选上配置 `drop_request_fields: ["store"]`：

```yaml
routes:
  mistral-vibe:
    candidates:
      - id: mistral-catalog
        base_url: https://api.mistral.ai/v1
        mistral_token_file: true
        mistral_compat: true
        vibe_catalog: true
        drop_request_fields: ["store"]
        drop_message_fields: ["reasoning_content"]
        model: mistral-large-4-0   # 占位，目录里的 id 会覆盖它
```

`vibe_catalog: true` 让候选在启动时及之后每 15 分钟（失败 1 分钟）拉取
`GET {base_url}/model-catalog?surface=vibe-code`：目录里无 `requires` 套餐限制、
支持函数调用的模型会自动出现在 `GET /v1/models`（`publisher` 只是模型作者，
zai / deepseek 等第三方模型同样由 Mistral 第一方转发，照常发布），
带 `metadata.context_length`、`metadata.supported_reasoning_levels` 与
`metadata.input_modalities`（目录 `capabilities.vision` 为真时），其 `id`
与 `aliases` 都可直接作为 `model` 路由到该候选。拉取失败只记日志并沿用上次
结果（fail-open），配置里显式的路由名与 `expose_as` 始终优先。不需要自动发现时
可改用普通候选，并用 `context_length: <tokens>` 手动声明窗口。

`drop_message_fields: ["reasoning_content"]` 用于跨供应商复用 assistant 历史：
Mistral 的请求校验是 `extra_forbidden`，历史里带 `reasoning_content`（含空串）
会 422，网关会按候选配置剥掉该字段。`login mistral` 的三条请求都已携带
`User-Agent: Mistral-Vibe/3.1.4`（对齐官方客户端）。

凭据解析顺序：`MISTRAL_API_KEY` 环境变量 → 凭据文件（5 秒进程内缓存）。key
不会自动刷新，失效后重新 `login mistral` 即可；headless 机器加 `--no-browser`
复制 URL 授权。流程细节见 [MISTRAL_VIBE.md](MISTRAL_VIBE.md)。

## Qwen 上游（免费 OAuth 线 + 订阅线）

网关支持 Qwen 的两条鉴权线，移植自 qwen-code CLI 0.29.1：`nanorouter login qwen`
（默认免费 OAuth 线，chat.qwen.ai 设备码 + PKCE）与 `nanorouter login qwen
--line subscription`（订阅线，auth.qwen.ai 设备码）。凭据写入
`~/.nanorouter/qwen_oauth_creds.json` / `qwen_subscription_credentials.json`
（0600，原子写入）；未登录时只读回退官方 qwen CLI 的凭据（`~/.qwen/`），
本机已登录官方 CLI 可直接用。两条线都是 OpenAI 兼容 Chat Completions：

```yaml
routes:
  qwen-free:
    candidates:
      - id: qwen-oauth-coder
        qwen_oauth: true
        model: coder-model
        expose_as: qwen-coder
  qwen-subscription:
    reasoning_levels: [none, minimal, low, medium, high, xhigh, max]
    candidates:
      - id: qwen-sub-qwen4-max
        qwen_subscription: true
        model: qwen4-max
        expose_as: qwen4-max
        context_length: 1000000
```

`base_url` 两条线都可省略：免费线由凭据 `resource_url` 动态决定（缺省
DashScope 兼容端点），订阅线缺省 `https://api.qwen.ai/compatible-mode/v1`。
免费线推理带 `QwenCode/0.29.1` UA 与 `X-DashScope-*` 指纹头；订阅线带
Bearer + QwenCode UA（core 主线形状）。订阅线支持原生 `reasoning_effort`
思考强度档位（实测 2026-12-04，全档位透传可用），路由声明
`reasoning_levels` 后经 `/v1/models` 发布给下游。
自有凭据提前 30s 自动刷新（单飞锁）；**官方源永不刷新**——订阅线
refresh_token 每次刷新必轮换，替官方刷新会把官方 CLI 静默登出。
完整示例见 `config.example.qwen.yaml`，流程与合同细节见 [QWEN.md](QWEN.md)。

## OpenCode Go 上游

[OpenCode Go](https://opencode.ai/docs/zh-cn/go/) 是低成本的编程模型订阅服务（首月 5 美元，之后每月 10 美元），提供一批经基准测试的开源编程模型。在 [opencode.ai/auth](https://opencode.ai/auth) 订阅并复制 API 密钥，由 `OPENCODE_GO_API_KEY` 注入：

```yaml
routes:
  opencode-go:
    strategy: weighted_round_robin
    candidates:
      - id: opencode-go-deepseek-v4-flash
        base_url: https://opencode.ai/zen/go/v1
        api_key_env: OPENCODE_GO_API_KEY
        model: deepseek-v4-flash
        expose_as: opencode-go-deepseek-v4-flash
        weight: 3
      - id: opencode-go-gpt-5-6-luna
        base_url: https://opencode.ai/zen/go/v1
        api_key_env: OPENCODE_GO_API_KEY
        model: gpt-5.6-luna
        expose_as: opencode-go-gpt-5-6-luna
        responses: true
```

OpenCode Go 的模型大多通过 OpenAI 兼容的 `chat/completions` 提供，按普通候选接入即可；`gpt-5.6-luna` 使用原生 `/v1/responses`，需声明 `responses: true`。当前模型 ID 包括 `grok-4.5`、`glm-5.2`、`glm-5.1`、`kimi-k3`、`kimi-k2.7-code`、`kimi-k2.6`、`deepseek-v4-pro`、`deepseek-v4-flash`、`mimo-v2.5`、`mimo-v2.5-pro`、`hy3`（chat/completions）和 `gpt-5.6-luna`（responses），完整列表见 `https://opencode.ai/zen/go/v1/models`。

MiniMax（`minimax-m3`、`minimax-m2.7`、`minimax-m2.5`）与 Qwen（`qwen3.8-max`、`qwen3.7-max`、`qwen3.7-plus`、`qwen3.6-plus`）仅暴露 Anthropic 的 `/v1/messages` 端点，本网关目前不支持 Anthropic 协议，无法接入。

订阅包含 5 小时（12 美元）、每周（30 美元）与每月（60 美元）用量限制，实际请求数取决于所用模型；可通过 `max_concurrency` 限制并发，或在达到额度时让聚合路由切换到其他候选。仅暴露 Anthropic `/v1/messages` 的上游（如 MiniMax、Qwen）现在可经 `anthropic: true` 候选接入（见 ZCode Coding Plan 章节），但这些供应商未经实测，接入前需自行验证路径与字段兼容性。

## 上游字段兼容性清洗

每个候选可用 `drop_request_fields` 删除不支持的顶层字段，用 `drop_message_fields` 删除消息对象内字段。清洗在选择上游后进行，故不会影响故障切换到其他上游时的原始请求。Groq 示例默认删除其文档列出的 `logprobs`、`logit_bias`、`top_logprobs` 与 `messages[].name`，并去除标为暂不支持的 `metadata`、`store`。

## 公开单个候选

候选配置 `expose_as` 后，默认仍会参与其父路由（如 `free-fast`）的加权和故障切换，但也会以该值作为独立模型 ID 出现在 `GET /v1/models`。例如 `expose_as: agnes-flash` 后，下游可用 `model: agnes-flash` 直接选择 Agnes，不会切换到 `free-fast` 的其他候选。设置 `aggregate_enabled: false` 可让候选只通过 `expose_as` 开放，而不进入父路由；`enabled: false` 仍会将两种入口一起关闭。公开 ID 必须在全局唯一，且不能与顶层路由同名。如果父路由没有任何已启用且参与聚合的候选，它也不会出现在模型列表中。

不会自动改写语义性参数：例如 Groq 的 `n` 只支持 `1`，如果下游传 `n > 1`，网关会让 Groq 返回明确错误，而不是静默篡改成单个候选。

下游配置为：

```text
Base URL: http://127.0.0.1:8080/v1
API key:  $NANOROUTER_API_KEY
Model:    free-fast
```

调用返回额外包含 `X-Nanorouter-Route`、`X-Nanorouter-Upstream` 和 `X-Nanorouter-Attempts`，可用于排障。

### 显示名（`label`）

`GET /v1/models` 的每条记录除了 `id` 还会带一个可选的 `name`：它是给选择器用的人类可读名称，`id` 仍然是下游要填进 `model` 的 wire 值。来源按优先级：

1. 候选的 `label`（`expose_as` 条目优先用它）；
2. 候选没有时回退父路由的 `label`——一条路由只放一个 `expose_as` 时，把名字写在路由上最省事；
3. 目录模型（`vibe_catalog`）用目录自己的 `label`；
4. 都没有就不发 `name`，下游回退到 `id`。

顶层 `model_labels` 最后覆盖上述结果，键是下游填进 `model` 的 id。它存在的理由只有一个：目录的 `label` 来自上游，两个不同的 id 可能共用同一个名字（Mistral 目录就把 `zai-glm-5-3-flash` 与 `zai-glm-5-3-flash-vibe-free` 都叫 `GLM 5.3 Flash (Mistral Hosted)`），此时下游选择器只会显示两行无法区分的文字。键必须是确实会发布的 id——写错的 id 不会凭空多出一条模型。

```yaml
routes:
  zcode:
    # 单候选时写在路由上，expose_as 条目继承它。
    label: GLM-5.4 (Zcode)
    candidates:
      - id: zcode-bigmodel-glm54
        base_url: https://zcode.z.ai
        model: GLM-5.4
        expose_as: glm-5.4
        anthropic: true
  mixed:
    candidates:
      - id: fast
        base_url: https://up.test/v1
        model: fast-model
        expose_as: fast
        label: Fast Model            # 候选标签覆盖父路由标签
model_labels:
  # 目录重名时的逐 id 覆盖：键是下游构造请求时填进 model 的 id。
  zai-glm-5-3-flash: GLM 5.3 Flash (1M)
  zai-glm-5-3-flash-vibe-free: GLM 5.3 Flash (Vibe Free)
```

`label` 与 `model_labels` 只影响 `/v1/models` 的展示字段，不参与路由、鉴权、计费或统计口径。

## 会话亲和

下游传入非空的 `X-Session-Affinity` 时，网关会结合路由名对该值做稳定哈希；只要可用候选集合
不变，同一个会话会持续选择同一上游。哈希仍按候选 `weight` 分布，因此不会绕过配置权重。
若粘性候选进入冷却、达到并发上限或返回可故障切换的错误，当前请求仍会尝试其他候选。

该 Header 完全可选。下游未传、传入空值或只包含空白字符时，网关继续使用原有加权轮转，
不会返回错误。直接请求候选的 `expose_as` 模型仍天然固定到该候选。

## 临时错误重试与日志

当某个上游返回 `429/502/503/504` 时，网关会先将它暂时冷却并尝试同一路由的其他候选；若一轮候选都不可用，
网关默认在**同一个下游请求**中最多重试 5 次。`401/403/404/408/425/500` 仍可触发聚合路由切换，但不会原地重试。指数退避上限依次为 1、2、4、8、16 秒，实际等待加入
50%–100% 等抖动，避免大量请求同时苏醒。上游给出 `Retry-After` 时，它是该候选的最小冷却时间；
多个候选同时限流时只等待最早可恢复的候选。整个过程受 `request_timeout` 和客户端取消约束；
超过重试次数后才返回 `429 upstream_rate_limited`，无需下游重复提交同一请求。

可通过全局配置调整流量放大与尾延迟；`max_rate_limit_retries: 0` 会禁用请求内重试，但仍保留候选间故障切换：

```yaml
retry:
  max_rate_limit_retries: 5
  base_delay: 1s
  max_delay: 16s
```

每个候选可以覆盖重试次数和退避窗口；省略的字段继承全局值。通过 `expose_as` 直接请求时只重试该候选，不会进入父路由的其他候选。`enabled: false` 可对单个候选关闭内部重试：

```yaml
- id: sensenova
  expose_as: sensenova
  retry:
    enabled: true
    max_retries: 2
    base_delay: 500ms
    max_delay: 4s

- id: openrouter
  expose_as: openrouter
  retry:
    max_retries: 5
    base_delay: 2s
    max_delay: 30s
```

上游 `Retry-After` 始终是最小等待时间。重试受 `request_timeout` 和父路由 Retry Budget 约束；SSE 一旦向下游写出任何内容便不再重试。

聚合路由还可启用 Retry Budget，限制故障切换造成的请求放大。每个初始请求补充 `ratio` 个令牌，第二次及以后真正发往上游的调用各消耗一个；令牌最多积累到 `burst`。预算耗尽时返回 `429 retry_budget_exhausted`。本地候选排队失败不扣令牌；默认关闭以保持兼容。

```yaml
routes:
  free-fast:
    retry_budget:
      enabled: true
      ratio: 0.1
      burst: 10
```

每个 Chat Completions / Responses 请求会按 `request_started`、`upstream_attempt_started`、
`upstream_response_received`、`upstream_attempt_finished`、`retry_scheduled`、`request_completed`
或 `request_failed` 写结构化日志，并用 `request_id` 关联。默认输出带颜色的 `key=value` 文本；
配置 `logging.format: json` 可切换为 JSON。
`request_started` 会以扁平字段记录方法、路径、直连地址、转发链首个客户端 IP、User-Agent、请求体大小，
以及是否提供会话亲和键；不会输出完整 Header map，也不会记录会话键的值。日志不会包含 Authorization、
Cookie、请求正文、prompt、模型回复或密钥。
文本日志使用 `2026-07-28 14:18:38.629 +08:00` 格式；可通过环境变量 `TZ=Asia/Shanghai`
输出北京时间。程序已内嵌 IANA 时区数据，因此在 distroless 镜像中也无需额外挂载
`/usr/share/zoneinfo`。JSON 日志继续使用 ISO 8601，数据库中的请求时间仍统一保存为 UTC。
上游拒绝请求时，日志会提取错误消息及 OpenRouter `metadata` 中的错误类别、供应商、供应商错误码和参数；
可能包含用户输入的 `flagged_input`、prompt、content 以及未解析的原始响应不会写入日志，完整错误体仍透明返回下游。

## 内置统计页

浏览器访问 `GET /stats` 可查看调用次数、成功率、Token 用量、延迟分位、失败分类、模型分布（route → upstream_model）、
上游候选（upstream_id）、调用方 IP、客户端（User-Agent）与请求侧工具榜，支持 1h/24h/7d/30d 时间范围与每 10 秒
自动刷新。数据端点是 `GET /v1/stats/summary?range=24h`，返回同源 JSON。

页顶是**实时区块**：进行中（当前并发）、存活会话与活跃调用方（按 5 分钟滑动窗口去重计数，会话键取
`X-Session-Affinity`/`X-Session-Id`，只计数不存明文）。实时数据在进程内存中，重启清零；台账数据落库、重启保留。

两个路径走与其他端点相同的 `auth_env` 认证：API 客户端可用 `Authorization: Bearer <key>` 或 `X-Api-Key: <key>`
两种传参（并存，OpenAI 系与 Anthropic 系客户端各取所惯，同一把 key 皆可）；浏览器没有请求头注入点，
未认证访问会弹出原生登录框，用户名或密码任一位填 API key 即可。生成端点不接受 Basic 回退，认证面不放宽。
内网或反代层已自管访问控制时，可设 `stats_public: true` 将统计面（页面与 `/v1/stats/summary`、`/v1/zcode/usage`、
`/v1/usage` 三个数据端点）整体豁免鉴权、匿名可看——注意用量端点会匿名触发网关外呼智谱或 Mistral 并暴露账户级数据，
生成端点仍要求 key。
重置卡端点不受 `stats_public` 影响，需要单独设置 `zcode_reset.public: true`（见下文）。
`tools_count`/`tool_names`/`client_ip`/`client_agent` 四列来自请求侧元数据（旧库自动迁移补列）：工具名取请求
`tools` 数组（兼容 OpenAI 与 Anthropic 两种形状），不含响应侧 tool_calls 次数；调用方 IP 直连部署记录 TCP 对端
地址，前面有可信反代时开启 `trust_forwarded_for: true` 改取 `X-Forwarded-For` 首值。这些列不含 prompt 与回复内容。

统计页下半区还有 **ZCode Coding Plan 用量看板**（数据端点 `GET /v1/zcode/usage?days=7`，支持 1/7/30 天切换）：
配额卡（5 小时窗口/周配额用量与重置倒计时）、积分统计卡、每日积分柱状图、模型积分占比表、Lite/Pro&Max 解码速度，
以及**套餐与账户卡**（套餐状态/有效期/价格/计费周期、自动续费状态、额度重置记录、账户资金）。
数据来自智谱 bigmodel.cn 的八个只读端点（不含任何核销操作；getCustomerInfo 与 getTokenMagnitude 实测被上游
拒绝，已移除），凭据复用 `login zcode` 的登录链
（数据库 → 凭据文件），无需额外配置；未登录时该区块提示先运行 `nanorouter login zcode`。配额缓存 60 秒、
历史区块 5 分钟、套餐与账户区块 1 小时；上游故障时 10 分钟内降级返回旧值并标注 failures，凭据失效（401/1001）
如实报错不降级。认证与统计页相同（Bearer、X-Api-Key 或浏览器 Basic 回退；stats_public 开启时匿名可看）。

### 账号额度聚合（`GET /v1/usage`）

把网关手上所有账号级额度归一成一张卡，给下游插件（如 `dsh-nanorouter`）直接画计量条，不必自己解析各家信封：

```sh
curl "http://127.0.0.1:8080/v1/usage?days=7&include=reset" \
  -H "Authorization: Bearer $NANOROUTER_API_KEY"
```

```json
{
  "generated_at": "2026-11-24T04:31:18Z",
  "range": {"start_time": "2026-11-17 12:00:00", "end_time": "2026-11-24 12:00:00", "days": 7, "timezone": "Asia/Shanghai"},
  "providers": [
    {
      "provider": "zcode", "available": true, "credential": "bigmodel", "key_preview": "****6789",
      "plan": {"name": "GLM Coding Lite", "status": "VALID", "billing_cycle": "annually", "auto_renew": false},
      "windows": [
        {"kind": "five_hour", "type": "TOKENS_LIMIT", "unit": 3, "number": 5,
         "limit": 100, "used": 20, "remaining": 80, "used_percent": 20, "reset_at": 1762300000000}
      ],
      "sections": {"usage": {...}, "activity": {...}},
      "reset": {"channel": "bigmodel", "five_hour_resets": 3, "week_resets": 1, "has_unread_history": true},
      "failures": []
    },
    {
      "provider": "mistral-vibe", "available": true, "key_preview": "****6789",
      "plan": {"name": "INDIVIDUAL", "kind": "chat", "title": "Pro", "access_scope": "read"},
      "windows": [
        {"kind": "monthly_quota", "limit": 100, "used": 42.5, "remaining": 57.5,
         "used_percent": 42.5, "reset_at": 1796083200000, "payg_enabled": false}
      ],
      "failures": []
    }
  ]
}
```

| 参数 | 含义 |
| --- | --- |
| `days` | 1–366，缺省 7。只影响 zcode 的 windowed 段（`sections` 里带时间窗的聚合），不影响窗口计量条 |
| `providers` | 逗号分隔，缺省为「当前真的能解析出凭据的 provider」——按数据库/环境变量/凭据文件判定，与有没有路由引用它无关；显式点名未配置的会以 `available: false` 出现 |
| `include` | `reset` 时附带重置卡库存（额外读 `/api/v1/coding-plan/reset/status`，需双 token 凭据） |

- `kind` 归一化：`five_hour`（unit 3 & number 5）、`weekly`（unit 6）、`monthly_tools`（unit 5 & number 1）、
  `monthly_quota`（Mistral 一期 Vibe Code 额度）、`other`。
- `used_percent` 允许 >100：超支必须看得见，网关不截断。
- `available` 只表示「有凭据」，不表示上游健康；某个 provider 的失败进它自己的 `failures`，不影响另一个。
- 状态码按「全部失败」的形态选：全缺凭据 503（`usage_credential_missing`）、全被上游拒绝 401
  （`usage_credentials_rejected`）、其余全失败 502（`usage_unavailable`）；任一 provider 有数据（含 10 分钟内的
  降级旧值）即 200。
- Mistral 段读 `{api_base}/billing/subscription`、`{api_base}/billing/budget` 与 console 的 `/api/vibe/whoami`
  （与 `dsh-mistral-vibe` 的 `account.ts` 同一套解析）；403/404 视为「该账号没有这一项」，401 才记凭据被拒；
  whoami 广告的租户域与请求域不一致时进 `failures` 并提示设置 `usage.mistral_api_base`。
- 缓存：zcode 按段沿用 `/v1/zcode/usage` 的 TTL；Mistral billing 5 分钟、whoami 1 小时，缓存键含凭据指纹
  （重新 `login mistral` 换 key 后不会读到上一个账号的数字）。

```yaml
usage:
  mistral_api_base: ""          # 缺省取 Mistral 候选的 base_url
  mistral_console_api_base: ""  # 缺省 https://console.mistral.ai/api
  timeout: 3s                   # 单端点超时
  disabled: []                  # 可填 zcode / mistral-vibe
```

### 额度重置卡（查询 + 手动核销）

重置卡接口不属于用量监控面：它用平台凭据对鉴权（`Authorization: Bearer <ZCode JWT>` +
`X-Bigmodel-Authorization: <MaaS OAuth token>`），两个 token 在 `login zcode` 时已随
api_key 一起落库/落盘，无需额外登录。网关提供两个端点：

| 端点 | 行为 |
| --- | --- |
| `GET /v1/zcode/reset/status?channel=&refresh=1` | **只读**。返回 5 小时/周重置卡余量、最早到期时间、最近使用历史；30 秒缓存 |
| `POST /v1/zcode/reset/use` | **核销**一张卡。默认关闭，需配置 `zcode_reset.allow_use: true` |

```sh
curl "http://127.0.0.1:8080/v1/zcode/reset/status" \
  -H "Authorization: Bearer $NANOROUTER_API_KEY"

curl -X POST "http://127.0.0.1:8080/v1/zcode/reset/use" \
  -H "Authorization: Bearer $NANOROUTER_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"reset_type":"FIVE_HOUR","idempotency_key":"<uuid>"}'
```

- `reset_type` 只能是 `FIVE_HOUR` 或 `WEEK`；`channel` 可选 `bigmodel` / `zai`，缺省自动选择持有完整凭据的渠道，显式指定时不跨渠道回退。
- `idempotency_key` 可选但**建议调用方自带**：网络错误后重试必须复用同一个键，否则一次重试可能消耗两张卡。未提供时由网关生成并在响应中返回。
- 核销成功后 status 缓存立即失效；请求主链路（生成、故障切换、探活、登录）不会自动核销。
- 认证同统计页（Bearer、X-Api-Key 或浏览器 Basic 回退）。设置 `zcode_reset.public: true` 时这两个端点跳过网关鉴权，交给反代（如 Traefik + Authelia）；必须强制这些路径经过边缘鉴权，防止伪造认证头绕过。`stats_public` **不会**顺带放开 reset。核销还要求 `Content-Type: application/json`，阻断跨站表单。

### API Key 管理

`api_keys.enabled: true` 后，生成端点必须携带页面创建的 API Key（或可选的根
`auth_env` Key）。业务 Key 只保存 SHA-256 哈希，完整 Key 只在创建响应中出现一次。

| 端点 | 行为 |
| --- | --- |
| `GET /v1/api-keys` | 列出 Key（名称、前缀、创建时间、状态），不含完整 Key |
| `POST /v1/api-keys` | 创建，body `{"name":"laptop"}`；**仅此一次**返回完整 Key |
| `DELETE /v1/api-keys/{id}` | 吊销；记录保留并显示为“已吊销” |

```yaml
api_keys:
  enabled: true
  manage_public: false      # 管理端点交给反代 SSO 时设为 true
  root_admin_only: false    # 根 Key 只用于管理、禁止调生成端点时设为 true
```

- 业务 Key 只放行 `/v1/chat/completions`、`/v1/responses`、`/v1/messages`、对应无 `/v1` 别名、`/zhipu-aicoding/*`、`/zhipuaicoding/*` 与 `/v1/models`；统计、用量、重置卡、`/metrics`、Key 管理一律 403。
- `manage_public: false`（默认）：管理端点要求根 `auth_env` Key（Bearer/X-Api-Key/Basic）；业务 Key 不能管理 Key。
- `manage_public: true`：管理端点在网关层跳过鉴权，交给反代（如 Traefik + Authelia）。必须把 `/v1/api-keys` 加入强制 Authelia 的高优先级规则，否则伪造认证头即可匿名创建/吊销 Key。推荐把 nanorouter 放在只和反代共享的 Docker 网络里。
- `root_admin_only: true`：根 `auth_env` Key 只能访问管理端点，调用生成/统计等业务面返回 403（`root_key_admin_only`）。管理凭据与调用凭据分离，root Key 不随生成流量出现在 access log 里；客户端一律使用业务 Key。
- `auth_env` 可留空。留空且 `manage_public: false` 时没有管理凭据，管理端点不可用；`api_keys.enabled: false` 且 `auth_env` 为空时保持旧的开放行为。
- `auth_env` 留空且 `api_keys.enabled: true` 时，管理页面本身还需要 `stats_public: true`（并由反代保护），否则 `/stats` 会 401，无法创建第一把 Key。
- `stats_public` 开启时统计面本来就是公开的；业务 Key 的 scope 限制只对需要鉴权的路径生效。
- 吊销在本实例立即生效；多副本部署最多 5 秒后感知。

```sh
curl -X POST "http://127.0.0.1:8080/v1/api-keys" \
  -H "Authorization: Bearer $NANOROUTER_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"name":"laptop"}'

curl "http://127.0.0.1:8080/v1/models" \
  -H "Authorization: Bearer nr_your-key-here"
```

## 测试

- 单元测试：`go test ./...`。使用 SQLite 内存库，覆盖 API Key 存储、鉴权矩阵、路径 scope、吊销、缓存传播和迁移幂等。
- 真实二进制冒烟：`make smoke-api-keys`。脚本构建二进制并启动三个临时网关（根+业务、无根+SSO、仅根），验证创建/认证/吊销/scope，以及数据库只存哈希。需要 `go` 与 `python3`；失败时临时目录和日志会保留。
- PostgreSQL：`TestAPIKeyPostgresStore` 默认跳过，设置 `NANOROUTER_TEST_POSTGRES_DSN` 后执行：

  ```sh
  docker run --rm -d --name nr-pg \
    -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=nanorouter_test \
    -p 5432:5432 postgres:16

  NANOROUTER_TEST_POSTGRES_DSN='postgres://postgres:postgres@127.0.0.1:5432/nanorouter_test?sslmode=disable' \
    go test ./internal/router -run APIKeyPostgres -count=1 -v
  ```

- CI：`.gitea/workflows/image-on-tags.yaml` 的 `test` job 使用 `services: postgres`，运行 `go test ./...`、race 测试和 `make smoke-api-keys`；镜像构建依赖测试通过。`services` 只在容器 job 中启动，当前 `ubuntu-latest` 标签映射到 Docker 镜像；旧 runner 不等待 service healthcheck，Postgres 测试内部会重试连接。

## 查看用量

```sh
sqlite3 nanorouter.db '
SELECT upstream_id, upstream_model,
       COUNT(*) AS requests,
       SUM(prompt_tokens) AS prompt_tokens,
       SUM(completion_tokens) AS completion_tokens,
       SUM(total_tokens) AS total_tokens
FROM llm_requests
WHERE status_code BETWEEN 200 AND 299
GROUP BY upstream_id, upstream_model
ORDER BY total_tokens DESC;'
```

Prometheus 抓取 `GET /metrics`。除请求数、故障切换和 token 外，还提供：

- `nanorouter_upstream_ttfb_seconds`：上游首字节/响应头延迟；
- `nanorouter_upstream_queue_seconds`：候选并发槽排队时间；
- `nanorouter_retry_delay_seconds`：实际安排的内部退避时间；
- `nanorouter_upstream_inflight`：各路由和上游当前在途量。
- `nanorouter_upstream_concurrency_limit`：当前固定或自适应并发窗口；
- `nanorouter_backpressure_inflight` / `nanorouter_backpressure_queued`：全局准入在途量和排队量；
- `nanorouter_backpressure_rejected_total`：按队列满、等待超时等原因统计的拒绝数；
- `nanorouter_retry_budget_tokens` / `nanorouter_retry_budget_denied_total`：路由重试令牌和拒绝数；
- `nanorouter_ledger_dropped_total` / `nanorouter_ledger_write_errors_total`：异步队列丢弃和数据库写入失败。

仅记录供应商实际返回的 `usage`；缺失时标为 `unavailable`，不会伪造估算 token。

日志默认写到标准错误输出，格式由 `logging.format` 控制；只包含路由、上游、模型、状态、耗时和用量，绝不输出 prompt、模型回复或 API Key。

实现思路与关键权衡见[设计文档](docs/design.md)。

## 异步账本与性能分析

SQLite 高 QPS 部署可选择批量写入。关闭服务时 `nanorouter` 会先停止 HTTP 接流量，再最多等待 5 秒排空账本。异步队列满时不会阻塞生成请求，而是丢弃账本记录并增加 Prometheus 指标：

```yaml
database:
  driver: sqlite
  dsn: ./nanorouter.db
  async_write: true
  batch_size: 100
  flush_interval: 100ms
  queue_size: 4096
```

运行四种完整协议基准：

```sh
./scripts/bench.sh
BENCHTIME=15s PROFILE_DIR=/tmp/nanorouter-profile ./scripts/profile.sh
```

在当前基准环境中，按 pprof 结果延迟构造关闭级别的日志字段、复用 SSE reader，并避免在未配置候选超时时创建额外 context 后，四类基准的分配空间下降约 26%–43%，分配次数下降 5%–11%。具体数值依 Go 版本、CPU 和上游响应大小变化，应以部署机器的 profile 为准。

需要在线 pprof 时显式设置 `profiling.enabled: true`，然后访问 `/debug/pprof/`。该端点包含运行时信息，不应在未配置 `auth_env` 的公网实例开启。

## 流式限制

一旦任何 SSE 字节已经发送给下游，网关不能再安全地改用另一模型，否则会产生重复内容或破坏工具调用。因此流式故障切换只覆盖上游尚未开始返回 SSE 前可识别的网络/HTTP 错误；已开始的流会保持透明转发。
