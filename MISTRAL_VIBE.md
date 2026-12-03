# Mistral Vibe 集成

nanorouter 支持 Mistral Vibe 作为上游：通过浏览器登录换取 Mistral 平台
API key，之后请求标准 OpenAI 兼容的 chat completions 协议；响应由可选的
`mistral_compat` 规整层收敛到 OpenAI 形状。

## 特性

- **浏览器登录（PKCE）**：对齐 mistral-vibe 客户端的 sign-in / poll /
  exchange 三步流程，自动打开浏览器，headless 机器可复制 URL 授权
- **协议规整**：`mistral_compat: true` 把 content parts 折成字符串、
  thinking 移入 `reasoning_content`、剥离私有 chunk 字段 `p`，并按
  `include_usage` 补发 `choices:[]` usage 尾帧
- **凭据文件**：API key 存 `~/.nanorouter/mistral_token.json`（0600），
  原子写入；请求路径带 5 秒进程内缓存
- **Origin 校验**：登录服务返回的 sign_in_url / poll_url 必须落在 console /
  api origin 下，防止授权过程被引到第三方页面
- **第一方身份**：sign-in / poll / exchange 请求携带
  `User-Agent: Mistral-Vibe/3.2.0`；配置了 `mistral_compat`、
  `mistral_token_file` 或 `vibe_catalog` 的候选在推理与模型目录请求中自动携带
  `User-Agent: mistral-client-python/Mistral-Vibe/3.2.0`（不再继承全局
  `user_agent`，显式候选 `user_agent` 仍优先）、`x-affinity` 会话头及
  请求体 `metadata` 归因（含 `call_source: "vibe_code"`、`host_kind: "local"`、
  `call_type`、`session_id`、`message_id` 等），与官方客户端一致
- **模型自动发现**：`vibe_catalog: true` 拉取 `/model-catalog`，把模型、上下文
  窗口与推理档位直接发布到 `/v1/models`

## 快速开始

### 1. 登录 Mistral

```bash
./nanorouter login mistral
```

浏览器会自动打开 console 登录页；授权完成后命令轮询到批准状态，用
exchange_token + code_verifier 换取 API key 并保存。

headless/远程服务器：

```bash
./nanorouter login mistral --no-browser
```

把终端打印的 sign-in URL 复制到本地浏览器打开并授权，命令会自动轮询
完成后续交换。

登录成功后，key 保存在 `~/.nanorouter/mistral_token.json`。

### 2. 配置路由

复制示例配置或手动添加：

```yaml
routes:
  mistral-vibe:
    candidates:
      - id: mistral-catalog
        base_url: https://api.mistral.ai/v1
        mistral_token_file: true
        model: mistral-large-4-0   # 占位，目录里的 id 会覆盖它
        vibe_catalog: true         # 自动发布整个模型目录
        mistral_compat: true
        drop_request_fields: ["store"]
        drop_message_fields: ["reasoning_content"]
```

`base_url` 必须带 `/v1`；漏掉会命中上游 404
（`no Route matched with those values`）。`mistral_compat` 只改写响应：
非流式 `content` parts 折成字符串、thinking 移入 `reasoning_content`、
剥掉 choice 级 `response_error` 与非流式 `tool_calls[].index`；流式剥离
私有字段 `p` 与内联 usage，并在下游请求了 `stream_options.include_usage`
时补发标准 `choices:[]` usage 尾帧。错误体同时被包成 `{"error": {...}}`
信封。未开启时响应原样透传。

请求方向的清洗有两处：

- `store`：OpenAI 客户端（omp、部分 SDK）会发送 `store: false`，Mistral 以
  422 `invalid_request_error` 拒绝。在候选上配 `drop_request_fields: ["store"]`。
- `reasoning_content`：下游若曾接入 DeepSeek 兼容上游，assistant 历史会带
  `reasoning_content`（包括空串），Mistral 的请求校验是 `extra_forbidden`，
  同样 422。配 `drop_message_fields: ["reasoning_content"]` 后由网关剥掉，
  只影响选中该候选的请求，不影响其他上游读取同一段历史。

另有一处无需配置的自动补齐：`temperature: 0` 表示贪心采样，Mistral 要求
同时给出 `top_p: 1`，否则以 `3054 top_p must be 1 when using greedy
sampling` 拒绝。`mistral_compat` 候选收到 `temperature: 0` 且未显式指定
`top_p` 时会补上 `top_p: 1`；显式 `top_p` 与非 0 温度一律原样透传。

### 3. 验证

```bash
curl http://127.0.0.1:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{"model":"mistral-large-4-0","messages":[{"role":"user","content":"hi"}]}'
```

## 模型目录自动发现（`vibe_catalog`）

候选设 `vibe_catalog: true` 后，网关按官方客户端的路径拉目录：

```
GET {base_url}/model-catalog?surface=vibe-code
```

- **何时拉**：启动即拉一次；成功每 15 分钟刷新，失败 1 分钟后重试。
  单个候选失败时保留它上一次成功的条目，全部失败只记日志，不影响启动与
  已有路由（fail-open）。
- **发布哪些**：只保留 `requires` 为 `null`（未声明套餐门槛）、
  `capabilities.function_calling` 不为 false 的条目——与官方客户端的过滤、`_hide_reasons` 一致，需要更高套餐的模型
  不会出现在列表里。`publisher` 只是模型作者（`mistral` / `zai` / `deepseek`），
  这些模型都由 Mistral 第一方转发，因此不按它过滤。
- **路由**：目录里的 `id` 与 `aliases` 都可直接作为 `model` 使用，网关照常
  把线上 `model` 换成目录规范 id；配置里显式声明的路由名与 `expose_as`
  永远优先，目录只做兜底。
- **上下文与档位**：`/v1/models` 的 `metadata` 带 `context_length`
  （目录 `max_context_length`）与 `supported_reasoning_levels`
  （目录 `parameters.reasoning`）。手写候选也可用 `context_length: <tokens>`
  声明窗口；聚合路由取所有候选声明值里的最小值，显式路由或 `expose_as` 与目录
  同名且自身未声明 `context_length` / `reasoning_levels` 时，由目录补齐这两项
  metadata。

```json
{"id": "mistral-large-4-0", "object": "model", "owned_by": "nanorouter",
 "metadata": {"context_length": 1048576,
              "supported_reasoning_levels": ["low", "medium", "high"]}}
```

## 凭据解析顺序

1. `MISTRAL_API_KEY` 环境变量（`api_key_env: MISTRAL_API_KEY`）
2. `~/.nanorouter/mistral_token.json`（`mistral_token_file: true`）

## 端点与语义

| 端点 | 用途 |
| --- | --- |
| `POST https://console.mistral.ai/api/vibe/sign-in` | 发起登录，携带 S256 code_challenge，返回 process_id / sign_in_url / poll_url / expires_at |
| `GET poll_url` | 轮询授权状态：pending / completed（带 exchange_token）/ expired / denied / error；HTTP 410 等价 expired |
| `POST .../vibe/sign-in/{process_id}/exchange` | 用 exchange_token + code_verifier 换取 API key；HTTP 403 表示 workspace 不符合 Vibe 条件 |

轮询间隔 3 秒，连续失败 3 次终止，等待授权总时长默认 5 分钟
（`--timeout` 可调）。

## 凭据与协议特性

- 凭据是普通平台 API key，不是 OAuth refresh token：不自动刷新，失效后
  重新 `login mistral`
- 上游协议是 OpenAI 兼容的 Chat Completions（`anthropic` 等开关不适用）；
  启用 `mistral_compat` / `mistral_token_file` / `vibe_catalog` 的候选会在
  请求侧自动补齐第一方 `User-Agent`、`x-affinity` 与 `metadata` 归因，
  `mistral_compat` 额外在响应侧做形状规整并按需补 `top_p: 1`

## 安全说明

- 凭据文件权限 0600，写入是临时文件 + rename 的原子替换
- 网关日志不记录 prompt、completion 或 Authorization 头
- `mistral_token_file` 与容器部署：挂载 `$HOME/.nanorouter` 只读卷即可；
  key 不会由网关改写，无需可写卷
