# Qwen 集成（免费 OAuth 线 + 订阅线）

nanorouter 支持 Qwen 作为上游，移植自 QwenLM/qwen-code CLI 主线 **0.29.1**
的两条鉴权线。两条线都是 OpenAI 兼容的 Chat Completions 协议，无请求侧
转换层；差异在鉴权端点、凭据形状与指纹头。

## 特性

- **设备码登录**：`login qwen` 一条命令覆盖两条线（`--line oauth|subscription`），
  自动打开浏览器，headless 机器可复制 URL 授权
- **官方凭据只读回退**：未 login 时读官方 qwen CLI 的凭据文件（`~/.qwen/`），
  本机已登录官方 CLI 即可直接用；官方文件永不写、永不删
- **自动刷新**：自有凭据提前 30s 刷新，单飞锁防并发双刷；订阅线
  refresh_token 每次刷新必轮换
- **访问指纹**：免费线逐字复刻 DashScope 指纹头；订阅线 Bearer + QwenCode UA（core 主线形状）
- **动态端点**：免费线 base 由凭据 `resource_url` 决定，显式 `base_url` 可覆盖

## 快速开始

### 1. 登录

```bash
# 免费 OAuth 线（默认）：chat.qwen.ai 设备码 + PKCE
./nanorouter login qwen

# 订阅线（付费会员）：auth.qwen.ai 设备码
./nanorouter login qwen --line subscription
```

headless/远程服务器加 `--no-browser`，把打印的 URL 复制到本地浏览器授权。
凭据分别保存在：

| 线 | 自有文件（login qwen 写） | 官方只读回退 |
| --- | --- | --- |
| oauth | `~/.nanorouter/qwen_oauth_creds.json` | `~/.qwen/oauth_creds.json` |
| subscription | `~/.nanorouter/qwen_subscription_credentials.json` | `~/.qwen/subscription_credentials.json` |

### 2. 配置路由

见 `config.example.qwen.yaml`。核心开关：

```yaml
routes:
  qwen-free:
    candidates:
      - id: qwen-oauth-coder
        qwen_oauth: true
        model: coder-model        # OAuth 模式硬编码模型
        expose_as: qwen-coder
  qwen-subscription:
    candidates:
      - id: qwen-sub-qwen4-max
        qwen_subscription: true
        model: qwen4-max
        expose_as: qwen4-max
        context_length: 1000000
```

`base_url` 两条线都可省略（见下文「端点」）。`qwen_oauth` 与
`qwen_subscription` 互斥，且与 `anthropic` /
`responses: true` / `vibe_catalog` / `llama_server` / `simulate_opencode` /
`mistral_compat` 冲突。

### 3. 验证

```bash
curl http://127.0.0.1:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{"model":"qwen4-max","messages":[{"role":"user","content":"hi"}]}'
```

## 端点与语义

### 免费 OAuth 线（移植源 `packages/core/src/qwen/qwenOAuth2.ts`）

| 端点 | 用途 |
| --- | --- |
| `POST https://chat.qwen.ai/api/v1/oauth2/device/code` | 设备授权：form 携带 client_id=`f0304373b74a44d2b584a3fb70ca9e56`、scope=`openid profile email model.completion`、S256 code_challenge；头带 `x-request-id: <uuid>`（仅此步） |
| `POST https://chat.qwen.ai/api/v1/oauth2/token` | 轮询（grant_type=`urn:ietf:params:oauth:grant-type:device_code` + code_verifier）与刷新（grant_type=`refresh_token`）共用 |

- PKCE verifier = 32 随机字节 base64url；challenge = SHA-256(verifier) base64url
- 轮询**首次立即问**，初始 2s；400 `authorization_pending` 继续（间隔重置 2s）；
  429 `slow_down` → 间隔 ×1.5 封顶 10s；401 → 设备码过期终止；
  非 slow_down 的 429 → rate_limit 终止
- 展示 URL 仅 chat.qwen.ai origin 追加 `entry=qwen_code&paywallScene=cli`
- 推理 base：`resource_url`（无协议补 `https://`，不以 `/v1` 结尾追加 `/v1`）
  否则 `https://dashscope.aliyuncs.com/compatible-mode/v1`；路径 `/chat/completions`
- OAuth 模式模型硬编码 `coder-model`（上游 `models/constants.ts`）

### 订阅线（移植源 `packages/core/src/qwen/subscription-oauth-client.ts`、`packages/harness/core/src/qwen/subscription/`）

| 端点 | 用途 |
| --- | --- |
| `POST https://auth.qwen.ai/api/oauth/device/code` | 设备授权：client_id=`qwen-code-cli`、scope=`model:invoke profile:read`，**无 PKCE** |
| `POST https://auth.qwen.ai/api/oauth/token` | 轮询（同 URN grant_type，无 code_verifier）与刷新共用 |
| `GET https://auth.qwen.ai/api/oauth/userinfo` | 登录后尽力而为打印账号，失败不阻塞 |

- 轮询**先等后问**；interval 服务端下发（秒）；400 `authorization_pending` 用
  interval；400 `slow_down` → interval +5s；429/5xx/网络错误 →
  `max(interval, delay*2, Retry-After)`（Retry-After 支持秒数与 HTTP-date）
- 授权页 `https://chat.qwen.ai/authorize?user_code=...&client=cli&entry=qwen_code&paywallScene=cli`（core 版形状）
- 推理 base：`https://api.qwen.ai/compatible-mode/v1`（固定合同）
- 凭据文件嵌套 `tokens` 结构，读取校验 `baseUrl==https://auth.qwen.ai &&
  clientId==qwen-code-cli`（官方 matcher 语义）；自有文件的 baseUrl/clientId
  写规范常量而非 `--auth-url` 覆盖值
- access token 约 15 分钟短命；刷新响应**必须**携带新 refresh_token（上游
  schema 强制轮换），body `error=invalid_grant` → 删自有凭据提示重新登录

### 订阅线 reasoning_effort（2026-12-04 实测）

上游原生接受 OpenAI 形状顶层 `reasoning_effort`：`none`/`minimal`/`low`/
`medium`/`high`/`xhigh`/`max` 全档位 200（qwen4-max、qwen3.8-max、
qwen3.8-flash 三模型验证），`none` 关思考（reasoning_content 空、
reasoning_tokens=0），非法档位（如 `turbo`）400
`'reasoning_effort' must be one of: ...`。`thinking_budget` 与
`reasoning_effort` 同传 400（上游合同互斥，两参数自动互相映射）。网关
不注入、不映射，逐字透传；`/v1/responses` 的 `reasoning.effort` 经
responses_via_chat_completions 折成 `reasoning_effort` 后同样生效
（reasoning summary 不产出发行、仅 usage.reasoning_tokens 可见）。档位
声明走路由级 `reasoning_levels`（见 config.example.qwen.yaml），经
`/v1/models` 的 `metadata.supported_reasoning_levels` 发布。

## 凭据解析顺序

1. `api_key_env` 环境变量（测试/代理逃生门，命中后不读任何文件）
2. 自有文件（`login qwen` 写入，0600 原子写）
3. 官方 CLI 文件（**只读**回退）

### 官方源永不刷新（关键权衡）

只有自有文件源的 token 会被刷新，刷新只写自有文件。原因：订阅线
refresh_token 每次刷新必轮换（免费线也可能轮换），拿官方文件里的
refresh_token 去刷，无论结果写哪，都会让官方 CLI 手里的旧 refresh_token
作废——官方 CLI 下次刷新遇 invalid_grant 会**删掉自己的凭据文件**，
等于把官方 CLI 静默登出。zcode 先例同样是官方文件纯只读。

官方 token 将过期时：绕过缓存强制重读官方文件一次（官方 CLI 可能刚刷新），
仍过期则报错提示 `login qwen`（或先让官方 CLI 完成刷新），绝不发刷新请求。
headless 且官方 CLI 不跑的机器必须 `login qwen` 一次。

### 单飞刷新

每线一把锁持锁跨「读-判-刷-写」全程 + 5s 进程内缓存。并发双刷在订阅
轮换下会让第二个请求拿旧 refresh_token 收 invalid_grant 并误删凭据，
单飞是正确性前提。上游 401/403 时只清缓存（不删文件、不发刷新），
下一请求重读文件自愈——覆盖官方 CLI 刚轮换过的场景；候选冷却沿用
全局既有 401 行为，不在 qwen 分支特判。

## 访问指纹（上游合同，勿本地改名）

免费线推理请求（`provider/dashscope.ts buildHeaders` 逐字）：

```
Authorization: Bearer <access_token>
User-Agent: QwenCode/0.29.1 (<platform>; <arch>)
X-DashScope-UserAgent: QwenCode/0.29.1 (<platform>; <arch>)
X-DashScope-CacheControl: enable
X-DashScope-AuthType: qwen-oauth
```

平台/架构映射 Node 语义（linux/win32/darwin、amd64→x64），复用 zcode 的
映射函数。候选 `user_agent` 可覆盖 `User-Agent`，`X-DashScope-UserAgent`
保持合同值；候选 `headers` 最后覆盖一切（运营逃生门）。

**OAuth 请求也必须带第一方 UA（实测合同）**：阿里 WAF 按 UA 放行，
无 `QwenCode/...` UA 的设备码/轮询/刷新请求一律返回 405 拦截页
（curl 与 Go 默认 UA 均被挡，2026-11-30 实测）。因此 `login qwen` 与
自动刷新的所有 OAuth 请求都声明 QwenCode 身份——上游源码只在推理侧
显式设 UA，OAuth 侧靠 Node 运行时默认 UA 过 WAF，Go 移植必须显式补上。

**免费线 token 端点的网络级限制（2026-11-30 实测）**：
`chat.qwen.ai/api/v1/oauth2/token` 在本机网络被 WAF 路径级拦截——
任何 UA（QwenCode/浏览器/node）、任何 body、GET/POST 一律 405，而
同 host 的 device/code 带 UA 可过。订阅线 `auth.qwen.ai/api/oauth/token`
带 UA 正常返回 OAuth 错误（链路可用）。这是上游安全策略而非代码问题；
免费线登录在此网络下无法完成，命令会给出明确提示（改用
`--line subscription` 或换网络）。

订阅线推理带 **Bearer + QwenCode UA**（`User-Agent` 单头，core 主线
`provider/default.ts buildHeaders` 形状，无 X-DashScope-*）。
**core/harness 分歧**：harness 线（本机官方 ELF v1.0.0-preview.2 所属线）
推理仅 Bearer 不带 UA；本移植按 core 主线形状带 UA。core 的 401 刷新
重试不移植（只做请求前 leeway 刷新）。带 QwenCode UA 的 `GET /models`
是 core 独有，v1 不拉目录，此分歧不影响实现。

**不移植**：`X-DashScope-Source-Config`（仅 maas.qianwenaiapi.com /
maas.qwencloudapi.com 主机归因，我们的端点不触发）、
`X-DashScope-OssResourceResolve`（omni 实验）、请求体特征
（`metadata.sessionId/promptId`、`preserve_thinking`、`cache_control`
断点）——网关无 CLI 会话上下文，这些是改语义/计费的载荷旋钮，
头合同已满足指纹要求。

**UA 版本钉 0.29.1**（审计过的移植源主线版本，照 ZcodeClientVersion /
mistralUserAgent 钉版本先例）。本机官方 ELF 是 harness 1.0.0-preview.2，
但订阅推理不发 UA、免费线本机未登录，无一致性冲突。升级对齐的上游
版本时同步修改 `QwenClientVersion`。

## 刻意偏离上游的两处语义

1. **expiry 缺失不刷新**：上游对 NaN/缺失 expiry 的比较语义会触发刷新，
   这里按「expiry==0 直接用」处理，避免畸形响应引发刷新风暴。
2. **刷新缺 resource_url 保留旧值**：上游会丢导致端点跳回 dashscope 默认，
   这里保留旧值防端点抖动。

另有一处登录侧偏离：免费线轮询遇到 `access_denied`/`expired_token` 等
终态 400 错误立即终止（上游会傻等到 attempt 上限），没有等待价值。

## 安全说明

- 凭据文件权限 0600，目录 0700，写入是临时文件 + rename 的原子替换
- 网关日志不记录 prompt、completion、Authorization 头或 token；
  login 输出只打印 URL/user_code，device_code/refresh_token 不进任何输出流
- 官方 `~/.qwen/` 文件只读：容器部署挂载只读卷即可；只有使用自有凭据
  （login qwen）且需要自动刷新时才需要可写的 `$HOME/.nanorouter`
- 官方路径固定 `~/.qwen`（上游有 `QWEN_HOME` env 覆盖，nanorouter 不复刻）