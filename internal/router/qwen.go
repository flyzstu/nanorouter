// Qwen 上游合同常量与凭据层。移植源：QwenLM/qwen-code 主线 0.29.1
// （packages/core/src/qwen/qwenOAuth2.ts、sharedTokenManager.ts、
// subscription-oauth-client.ts、core/openaiContentGenerator/provider/dashscope.ts）。
// 端点、client_id、scope、指纹头是上游合同，勿本地改名；升级所对齐的
// 上游版本时同步修改 QwenClientVersion。

package router

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	json "github.com/goccy/go-json"
)

const (
	// QwenClientVersion 钉移植源主线版本（package.json 0.29.1）。
	QwenClientVersion = "0.29.1"

	// 免费 OAuth 线（chat.qwen.ai 设备码 + PKCE，DashScope 兼容推理）。
	qwenOAuthClientID       = "f0304373b74a44d2b584a3fb70ca9e56"
	qwenOAuthScope          = "openid profile email model.completion"
	qwenOAuthAuthBaseURL    = "https://chat.qwen.ai"
	qwenOAuthDeviceCodePath = "/api/v1/oauth2/device/code"
	qwenOAuthTokenPath      = "/api/v1/oauth2/token"
	qwenOAuthDefaultBaseURL = "https://dashscope.aliyuncs.com/compatible-mode/v1"
	qwenOAuthStoreName      = "qwen_oauth_creds.json"
	qwenOfficialOAuthName   = "oauth_creds.json"

	// 订阅线（auth.qwen.ai 设备码，无 PKCE，api.qwen.ai 兼容推理）。
	qwenSubAuthBaseURL    = "https://auth.qwen.ai"
	qwenSubClientID       = "qwen-code-cli"
	qwenSubScope          = "model:invoke profile:read"
	qwenSubDeviceCodePath = "/api/oauth/device/code"
	qwenSubTokenPath      = "/api/oauth/token"
	qwenSubUserInfoPath   = "/api/oauth/userinfo"
	qwenSubBaseURL        = "https://api.qwen.ai/compatible-mode/v1"
	qwenSubStoreName      = "qwen_subscription_credentials.json"
	qwenOfficialSubName   = "subscription_credentials.json"

	// 两线共用的设备码 grant_type（RFC 8628）。
	qwenDeviceGrantType = "urn:ietf:params:oauth:grant-type:device_code"

	// 授权页 origin 与 tracking 参数（withQwenChatTracking / core 版
	// getQwenSubscriptionAuthorizationUrl，client=cli）。
	qwenWebOrigin = "https://chat.qwen.ai"

	// 上游两线的刷新提前量都是 30s（TOKEN_REFRESH_BUFFER_MS / REFRESH_LEEWAY_MS）。
	qwenRefreshLeeway = 30 * time.Second
	// 免费线轮询：初始 2s，slow_down ×1.5 封顶 10s。
	qwenOAuthPollInitial = 2 * time.Second
	qwenOAuthPollMax     = 10 * time.Second
	// 订阅线 slow_down 步长（interval += 5s）。
	qwenSubSlowDownStep = 5 * time.Second
	qwenRequestTimeout  = 30 * time.Second

	// QwenLoginTimeout 等待设备码授权的默认时长。
	QwenLoginTimeout = 5 * time.Minute

	// QwenLineOAuth / QwenLineSubscription 是 login qwen --line 的取值。
	QwenLineOAuth        = "oauth"
	QwenLineSubscription = "subscription"
)

// errQwenCredentialRejected 标记刷新被上游证伪（免费线 400/401、订阅线
// invalid_grant）：只删自有凭据文件，官方文件永不触碰。
var errQwenCredentialRejected = errors.New("qwen credential rejected by upstream")

// 刷新 origin 的测试注入点（照 zcodeGatewayOriginOverride 先例）；
// 空串取线默认常量。
var (
	qwenOAuthRefreshBaseOverride string
	qwenSubRefreshBaseOverride   string
)

// qwenUserAgent 复刻 dashscope.ts buildHeaders 的 UA 形状：
// QwenCode/<ver> (<process.platform>; <process.arch>)。平台/架构映射
// 复用 zcode 的 Node 语义函数。
func qwenUserAgent() string {
	return "QwenCode/" + QwenClientVersion + " (" + zcodePlatformName() + "; " + zcodeArchName() + ")"
}

// qwenOAuthCreds 与官方 QwenCredentials 同形（expiry_date 毫秒时间戳）。
type qwenOAuthCreds struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	IDToken      string `json:"id_token,omitempty"`
	ExpiryDate   int64  `json:"expiry_date,omitempty"`
	TokenType    string `json:"token_type,omitempty"`
	ResourceURL  string `json:"resource_url,omitempty"`
}

// qwenSubscriptionCreds 与官方 subscription credentialSchema 同形（嵌套 tokens）。
type qwenSubscriptionCreds struct {
	Revision      string                      `json:"revision"`
	BaseURL       string                      `json:"baseUrl"`
	ClientID      string                      `json:"clientId"`
	Models        []string                    `json:"models,omitempty"`
	ModelMetadata []qwenSubscriptionModelMeta `json:"modelMetadata,omitempty"`
	Tokens        *qwenSubscriptionTokens     `json:"tokens,omitempty"`
}

type qwenSubscriptionTokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope,omitempty"`
	ExpiresIn    int64  `json:"expires_in,omitempty"`
	ExpiresAt    int64  `json:"expiresAt"` // 毫秒时间戳
}

type qwenSubscriptionModelMeta struct {
	ID                string          `json:"id"`
	Modalities        map[string]bool `json:"modalities,omitempty"`
	ContextWindowSize int             `json:"contextWindowSize,omitempty"`
}

/* -------------------------------------------------------------------------- */
/* 路径与读取                                                                   */
/* -------------------------------------------------------------------------- */

func qwenStorePath(home, name string) string {
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		home = h
	}
	return filepath.Join(home, ".nanorouter", name)
}

func qwenOfficialPath(name string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".qwen", name)
}

func readQwenOAuthCredsFile(path string) (*qwenOAuthCreds, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var creds qwenOAuthCreds
	if err := json.Unmarshal(data, &creds); err != nil {
		return nil, err
	}
	if strings.TrimSpace(creds.AccessToken) == "" {
		return nil, fmt.Errorf("qwen oauth credential missing access_token")
	}
	return &creds, nil
}

func readQwenSubscriptionCredsFile(path string) (*qwenSubscriptionCreds, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var creds qwenSubscriptionCreds
	if err := json.Unmarshal(data, &creds); err != nil {
		return nil, err
	}
	// 官方 matcher 语义：baseUrl/clientId 不符视作无凭据，防止把别的
	// 部署（或测试覆盖值）写出的文件误认成订阅凭据。
	if creds.BaseURL != qwenSubAuthBaseURL || creds.ClientID != qwenSubClientID {
		return nil, fmt.Errorf("qwen subscription credential baseUrl/clientId mismatch")
	}
	if creds.Tokens == nil || strings.TrimSpace(creds.Tokens.AccessToken) == "" {
		return nil, fmt.Errorf("qwen subscription credential missing tokens")
	}
	return &creds, nil
}

// loadQwenOAuthCreds 自有文件优先，官方文件只读回退。返回来源标记：
// 只有自有源才允许刷新（官方 refresh_token 一旦被我方轮换，官方 CLI
// 会遇 invalid_grant 自删凭据，等于静默登出）。
func loadQwenOAuthCreds() (*qwenOAuthCreds, bool, error) {
	if path := qwenStorePath("", qwenOAuthStoreName); path != "" {
		if creds, err := readQwenOAuthCredsFile(path); err == nil {
			return creds, true, nil
		}
	}
	if path := qwenOfficialPath(qwenOfficialOAuthName); path != "" {
		if creds, err := readQwenOAuthCredsFile(path); err == nil {
			return creds, false, nil
		}
	}
	return nil, false, fmt.Errorf("no qwen oauth credential found: run `nanorouter login qwen` (or sign in with the official qwen CLI)")
}

func loadQwenSubscriptionCreds() (*qwenSubscriptionCreds, bool, error) {
	if path := qwenStorePath("", qwenSubStoreName); path != "" {
		if creds, err := readQwenSubscriptionCredsFile(path); err == nil {
			return creds, true, nil
		}
	}
	if path := qwenOfficialPath(qwenOfficialSubName); path != "" {
		if creds, err := readQwenSubscriptionCredsFile(path); err == nil {
			return creds, false, nil
		}
	}
	return nil, false, fmt.Errorf("no qwen subscription credential found: run `nanorouter login qwen --line subscription` (or sign in with the official qwen CLI)")
}

/* -------------------------------------------------------------------------- */
/* base 规范化与轮询纯函数                                                       */
/* -------------------------------------------------------------------------- */

// qwenOAuthBaseURL 逐字对齐 getCurrentEndpoint：resource_url 优先，
// 无协议补 https://，不以 /v1 结尾追加 /v1，缺省 DashScope 兼容端点。
func qwenOAuthBaseURL(resourceURL string) string {
	base := strings.TrimSpace(resourceURL)
	if base == "" {
		return qwenOAuthDefaultBaseURL
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = "https://" + base
	}
	base = strings.TrimRight(base, "/")
	if !strings.HasSuffix(base, "/v1") {
		base += "/v1"
	}
	return base
}

// qwenOAuthSlowDownInterval 免费线 429 slow_down 的间隔退避（×1.5 封顶 10s）。
func qwenOAuthSlowDownInterval(cur time.Duration) time.Duration {
	next := time.Duration(float64(cur) * 1.5)
	if next > qwenOAuthPollMax {
		return qwenOAuthPollMax
	}
	return next
}

// qwenSubBackoffDelay 订阅线 429/5xx/网络错误的退避：
// max(interval, delay*2, Retry-After)。
func qwenSubBackoffDelay(interval, delay, retryAfter time.Duration) time.Duration {
	next := delay * 2
	if interval > next {
		next = interval
	}
	if retryAfter > next {
		next = retryAfter
	}
	return next
}

// qwenRetryAfterDuration 解析 Retry-After 头（秒数或 HTTP-date 两种形状）。
func qwenRetryAfterDuration(header string, now time.Time) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0
	}
	if secs, err := strconv.Atoi(header); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if at, err := http.ParseTime(header); err == nil {
		if d := at.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

/* -------------------------------------------------------------------------- */
/* 缓存与刷新编排（单飞）                                                        */
/* -------------------------------------------------------------------------- */

// 每线一把锁持锁跨「读-判-刷-写」全程：订阅线 refresh_token 每次刷新
// 必轮换，并发双刷会让第二个请求拿旧 refresh_token 收 invalid_grant
// 并误删凭据，单飞是正确性前提。缓存 TTL 复用 zcodeTokenStoreTTL（5s）。
var qwenOAuthCache struct {
	sync.Mutex
	at     time.Time
	creds  *qwenOAuthCreds
	own    bool
	loaded bool
}

var qwenSubCache struct {
	sync.Mutex
	at     time.Time
	creds  *qwenSubscriptionCreds
	own    bool
	loaded bool
}

func qwenOAuthTokenValid(creds *qwenOAuthCreds, now time.Time) bool {
	// expiry 缺失时不刷新直接用，避免畸形响应引发刷新风暴。
	return creds.ExpiryDate == 0 || now.Add(qwenRefreshLeeway).UnixMilli() < creds.ExpiryDate
}

func qwenSubTokenValid(tokens *qwenSubscriptionTokens, now time.Time) bool {
	return tokens.ExpiresAt == 0 || now.Add(qwenRefreshLeeway).UnixMilli() < tokens.ExpiresAt
}

// qwenOAuthCredentials 返回免费线可用凭据（含按需刷新，仅自有源）。
func (r *Router) qwenOAuthCredentials(ctx context.Context) (*qwenOAuthCreds, error) {
	qwenOAuthCache.Lock()
	defer qwenOAuthCache.Unlock()
	now := time.Now()
	if qwenOAuthCache.loaded && now.Sub(qwenOAuthCache.at) < zcodeTokenStoreTTL && qwenOAuthTokenValid(qwenOAuthCache.creds, now) {
		return qwenOAuthCache.creds, nil
	}
	creds, own, err := loadQwenOAuthCreds()
	if err != nil {
		return nil, err
	}
	if qwenOAuthTokenValid(creds, now) {
		qwenOAuthCache.at, qwenOAuthCache.creds, qwenOAuthCache.own, qwenOAuthCache.loaded = now, creds, own, true
		return creds, nil
	}
	if !own {
		// 官方源不刷新：上面已绕过缓存重读过一次（官方 CLI 可能刚刷新），
		// 仍过期只能提示登录，绝不拿官方 refresh_token 发刷新请求。
		return nil, fmt.Errorf("official qwen oauth credential expired: run `nanorouter login qwen` or let the official qwen CLI refresh it")
	}
	if creds.RefreshToken == "" {
		return nil, fmt.Errorf("qwen oauth credential expired and has no refresh_token: run `nanorouter login qwen`")
	}
	refreshed, err := refreshQwenOAuthCreds(ctx, nil, qwenOAuthRefreshBaseOverride, creds)
	if err != nil {
		if errors.Is(err, errQwenCredentialRejected) {
			qwenRemoveOwnStore(qwenOAuthStoreName)
			qwenOAuthCache.loaded = false
			qwenOAuthCache.creds = nil
			return nil, fmt.Errorf("qwen oauth credential rejected: run `nanorouter login qwen` to sign in again")
		}
		return nil, fmt.Errorf("refresh qwen oauth token: %w", err)
	}
	if _, err := storeQwenOAuthCreds("", refreshed); err != nil {
		return nil, fmt.Errorf("store refreshed qwen oauth credential: %w", err)
	}
	qwenOAuthCache.at, qwenOAuthCache.creds, qwenOAuthCache.own, qwenOAuthCache.loaded = time.Now(), refreshed, true, true
	return refreshed, nil
}

// qwenSubscriptionToken 返回订阅线可用 access token（含按需刷新，仅自有源）。
func (r *Router) qwenSubscriptionToken(ctx context.Context) (string, error) {
	qwenSubCache.Lock()
	defer qwenSubCache.Unlock()
	now := time.Now()
	if qwenSubCache.loaded && now.Sub(qwenSubCache.at) < zcodeTokenStoreTTL && qwenSubTokenValid(qwenSubCache.creds.Tokens, now) {
		return qwenSubCache.creds.Tokens.AccessToken, nil
	}
	creds, own, err := loadQwenSubscriptionCreds()
	if err != nil {
		return "", err
	}
	if qwenSubTokenValid(creds.Tokens, now) {
		qwenSubCache.at, qwenSubCache.creds, qwenSubCache.own, qwenSubCache.loaded = now, creds, own, true
		return creds.Tokens.AccessToken, nil
	}
	if !own {
		return "", fmt.Errorf("official qwen subscription credential expired: run `nanorouter login qwen --line subscription` or let the official qwen CLI refresh it")
	}
	if creds.Tokens.RefreshToken == "" {
		return "", fmt.Errorf("qwen subscription credential expired and has no refresh_token: run `nanorouter login qwen --line subscription`")
	}
	tokens, err := refreshQwenSubscriptionTokens(ctx, nil, qwenSubRefreshBaseOverride, creds.Tokens)
	if err != nil {
		if errors.Is(err, errQwenCredentialRejected) {
			qwenRemoveOwnStore(qwenSubStoreName)
			qwenSubCache.loaded = false
			qwenSubCache.creds = nil
			return "", fmt.Errorf("qwen subscription credential rejected: run `nanorouter login qwen --line subscription` to sign in again")
		}
		return "", fmt.Errorf("refresh qwen subscription token: %w", err)
	}
	creds.Tokens = tokens
	if _, err := storeQwenSubscriptionCreds("", creds); err != nil {
		return "", fmt.Errorf("store refreshed qwen subscription credential: %w", err)
	}
	qwenSubCache.at, qwenSubCache.creds, qwenSubCache.own, qwenSubCache.loaded = time.Now(), creds, true, true
	return tokens.AccessToken, nil
}

// peekQwenAccessToken 只读窥视当前 token，供日志脱敏链使用；不触发刷新。
func (r *Router) peekQwenAccessToken(u Candidate) string {
	if u.QwenOAuth {
		qwenOAuthCache.Lock()
		defer qwenOAuthCache.Unlock()
		if qwenOAuthCache.loaded && time.Since(qwenOAuthCache.at) < zcodeTokenStoreTTL {
			return qwenOAuthCache.creds.AccessToken
		}
		creds, own, err := loadQwenOAuthCreds()
		if err != nil {
			return ""
		}
		qwenOAuthCache.at, qwenOAuthCache.creds, qwenOAuthCache.own, qwenOAuthCache.loaded = time.Now(), creds, own, true
		return creds.AccessToken
	}
	if u.QwenSubscription {
		qwenSubCache.Lock()
		defer qwenSubCache.Unlock()
		if qwenSubCache.loaded && time.Since(qwenSubCache.at) < zcodeTokenStoreTTL {
			return qwenSubCache.creds.Tokens.AccessToken
		}
		creds, own, err := loadQwenSubscriptionCreds()
		if err != nil {
			return ""
		}
		qwenSubCache.at, qwenSubCache.creds, qwenSubCache.own, qwenSubCache.loaded = time.Now(), creds, own, true
		return creds.Tokens.AccessToken
	}
	return ""
}

// noteQwenCredentialRejected 上游 401/403 时只废弃指纹命中的那一代缓存：
// 官方 CLI 可能刚轮换过文件，下一请求重读即自愈；不发刷新、不删文件。
func (r *Router) noteQwenCredentialRejected(u Candidate, credential string) {
	if u.QwenOAuth {
		qwenOAuthCache.Lock()
		defer qwenOAuthCache.Unlock()
		if qwenOAuthCache.loaded && credential != "" && qwenOAuthCache.creds.AccessToken != credential {
			return
		}
		qwenOAuthCache.loaded = false
		qwenOAuthCache.creds = nil
	} else if u.QwenSubscription {
		qwenSubCache.Lock()
		defer qwenSubCache.Unlock()
		if qwenSubCache.loaded && credential != "" && qwenSubCache.creds.Tokens.AccessToken != credential {
			return
		}
		qwenSubCache.loaded = false
		qwenSubCache.creds = nil
	}
}

func qwenRemoveOwnStore(name string) {
	if path := qwenStorePath("", name); path != "" {
		_ = os.Remove(path)
	}
}
