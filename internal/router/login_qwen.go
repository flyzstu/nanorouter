// Qwen 设备码登录流程，两条线语义逐字对齐 qwen-code 主线 0.29.1：
//   - 免费 OAuth 线：core/src/qwen/qwenOAuth2.ts（chat.qwen.ai，PKCE S256，
//     首次立即轮询，2s 起步，slow_down ×1.5 封顶 10s）
//   - 订阅线：core/src/qwen/subscription-oauth-client.ts 与
//     harness/core/src/qwen/subscription/oauth-client.ts（auth.qwen.ai，
//     无 PKCE，先等后问，interval 服务端下发，slow_down +5s）
//
// 凭据文件与官方同形，便于只读回退官方 CLI 的登录产物；官方文件永不写。

package router

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	json "github.com/goccy/go-json"
)

// QwenLoginOptions 配置 login qwen。
type QwenLoginOptions struct {
	// Line 选择鉴权线：QwenLineOAuth（默认）或 QwenLineSubscription。
	Line string
	// AuthBaseURL 覆盖 OAuth API origin（默认随线：chat.qwen.ai / auth.qwen.ai）。
	AuthBaseURL string
	// WebBaseURL 覆盖授权页 origin（默认 https://chat.qwen.ai）。
	WebBaseURL string
	// PollTimeout 等待授权的总时长（默认 5 分钟）。
	PollTimeout time.Duration
	// PollInterval 覆盖免费线初始轮询间隔（默认 2s，测试用）。
	PollInterval time.Duration
	// Client 覆盖 HTTP 客户端（测试注入 httptest 服务）。
	Client *http.Client
	// Output 进度输出（默认 os.Stderr）。
	Output io.Writer
	// TokenStorePath 覆盖自有凭据路径（测试用）。
	TokenStorePath string
	// OpenBrowser 打开浏览器；nil 表示不自动打开。
	OpenBrowser func(string) error
	// OnProgress 预留运行中 HTTP 登录的进度回调，CLI 不设。
	OnProgress func(phase, link string, expiresAt time.Time)
}

// RunQwenLogin 按线分发设备码登录，返回凭据文件路径。
func RunQwenLogin(ctx context.Context, opts QwenLoginOptions) (string, error) {
	if opts.Line == "" {
		opts.Line = QwenLineOAuth
	}
	if opts.PollTimeout == 0 {
		opts.PollTimeout = QwenLoginTimeout
	}
	if opts.WebBaseURL == "" {
		opts.WebBaseURL = qwenWebOrigin
	}
	if opts.Output == nil {
		opts.Output = os.Stderr
	}
	if opts.Client == nil {
		opts.Client = &http.Client{Timeout: qwenRequestTimeout}
	}
	switch opts.Line {
	case QwenLineOAuth:
		if opts.AuthBaseURL == "" {
			opts.AuthBaseURL = qwenOAuthAuthBaseURL
		}
		if opts.PollInterval == 0 {
			opts.PollInterval = qwenOAuthPollInitial
		}
		return runQwenOAuthLogin(ctx, opts)
	case QwenLineSubscription:
		if opts.AuthBaseURL == "" {
			opts.AuthBaseURL = qwenSubAuthBaseURL
		}
		return runQwenSubscriptionLogin(ctx, opts)
	default:
		return "", fmt.Errorf("unknown qwen login line %q (want %q or %q)", opts.Line, QwenLineOAuth, QwenLineSubscription)
	}
}

func qwenSay(output io.Writer, format string, args ...any) {
	fmt.Fprintf(output, "login qwen: "+format+"\n", args...)
}

// qwenUUID 生成 UUIDv4（设备授权 x-request-id 与订阅 revision 用）。
func qwenUUID() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	buf[6] = (buf[6] & 0x0f) | 0x40
	buf[8] = (buf[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", buf[0:4], buf[4:6], buf[6:8], buf[8:10], buf[10:16])
}

// qwenWithChatTracking 复刻 withQwenChatTracking：仅 chat.qwen.ai origin
// 追加 CLI 归因参数，第三方 origin 不动。
func qwenWithChatTracking(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return rawURL
	}
	if parsed.Scheme+"://"+parsed.Host != qwenWebOrigin {
		return rawURL
	}
	q := parsed.Query()
	q.Set("entry", "qwen_code")
	q.Set("paywallScene", "cli")
	parsed.RawQuery = q.Encode()
	return parsed.String()
}

// qwenDeviceCodeResponse 两线设备码响应的公共字段。
type qwenDeviceCodeResponse struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int64  `json:"expires_in"`
	Interval                int64  `json:"interval"` // 订阅线下发，单位秒
}

// qwenPostForm 发一条 form-urlencoded POST，返回状态码、响应体与 Retry-After。
func qwenPostForm(ctx context.Context, client *http.Client, endpoint string, form url.Values, extraHeaders map[string]string) (int, []byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	// 实测上游合同：阿里 WAF 按 UA 放行，无第一方 UA 的 OAuth 请求一律
	// 405 拦截页（curl/Go 默认 UA 均被挡），故两条线的设备码/轮询/刷新
	// 都声明 QwenCode 身份。
	req.Header.Set("User-Agent", qwenUserAgent())
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, "", err
	}
	return resp.StatusCode, data, resp.Header.Get("Retry-After"), nil
}

// qwenErrorBody 压缩上游错误体：阿里 WAF 的 405 拦截页是数 KB HTML，
// 原样 dump 会淹没真正的错误；HTML 只报拦截事实，其他 body 截断 200 字符。
func qwenErrorBody(data []byte) string {
	trimmed := strings.TrimSpace(string(data))
	if strings.HasPrefix(trimmed, "<") {
		return "HTML block page (upstream WAF rejected the request)"
	}
	if len(trimmed) > 200 {
		return trimmed[:200] + "..."
	}
	return trimmed
}

// qwenOAuthError 解析 OAuth 错误响应的 error 字段。
func qwenOAuthError(data []byte) string {
	var payload struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(data, &payload)
	return payload.Error
}

func qwenOpenBrowser(opts QwenLoginOptions, say func(string, ...any), link string) {
	if opts.OpenBrowser != nil {
		if err := opts.OpenBrowser(link); err != nil {
			say("Failed to open browser automatically: %v", err)
		}
	}
	say("Open this URL in a browser to authorize:")
	say("")
	say("  %s", link)
	say("")
}

/* -------------------------------------------------------------------------- */
/* 免费 OAuth 线                                                               */
/* -------------------------------------------------------------------------- */

func runQwenOAuthLogin(ctx context.Context, opts QwenLoginOptions) (string, error) {
	say := func(format string, args ...any) { qwenSay(opts.Output, format, args...) }
	auth := strings.TrimRight(opts.AuthBaseURL, "/")

	verifierBuf := make([]byte, 32)
	if _, err := rand.Read(verifierBuf); err != nil {
		return "", fmt.Errorf("generate pkce verifier: %w", err)
	}
	verifier := base64.RawURLEncoding.EncodeToString(verifierBuf)
	challenge := mistralCodeChallenge(verifier) // 同式 S256 纯函数，直接复用

	say("Starting device authorization at %s ...", auth)
	form := url.Values{
		"client_id":             {qwenOAuthClientID},
		"scope":                 {qwenOAuthScope},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	status, data, _, err := qwenPostForm(ctx, opts.Client, auth+qwenOAuthDeviceCodePath, form, map[string]string{
		"x-request-id": qwenUUID(),
	})
	if err != nil {
		return "", fmt.Errorf("request device code: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("device code request failed: %d %s", status, qwenErrorBody(data))
	}
	var device qwenDeviceCodeResponse
	if err := json.Unmarshal(data, &device); err != nil {
		return "", fmt.Errorf("parse device code response: %w", err)
	}
	if device.DeviceCode == "" {
		return "", fmt.Errorf("device code response missing device_code")
	}
	link := device.VerificationURIComplete
	if link == "" {
		link = device.VerificationURI
	}
	if link == "" {
		return "", fmt.Errorf("device code response missing verification URI")
	}
	link = qwenWithChatTracking(link)
	if device.UserCode != "" {
		say("User code: %s", device.UserCode)
	}
	expiresAt := time.Now().Add(time.Duration(device.ExpiresIn) * time.Second)
	if opts.OnProgress != nil {
		opts.OnProgress("awaiting_authorization", link, expiresAt)
	}
	qwenOpenBrowser(opts, say, link)

	tokens, err := qwenOAuthPoll(ctx, opts, auth, device.DeviceCode, verifier, expiresAt)
	if err != nil {
		return "", err
	}
	creds := &qwenOAuthCreds{
		AccessToken:  tokens.AccessToken,
		RefreshToken: tokens.RefreshToken,
		IDToken:      tokens.IDToken,
		TokenType:    tokens.TokenType,
		ExpiryDate:   time.Now().Add(time.Duration(tokens.ExpiresIn) * time.Second).UnixMilli(),
		ResourceURL:  tokens.ResourceURL,
	}
	path, err := storeQwenOAuthCreds(opts.TokenStorePath, creds)
	if err != nil {
		return "", fmt.Errorf("store credential: %w", err)
	}
	say("Login complete. Credential stored at %s", path)
	say("Configure the candidate with qwen_oauth: true (model coder-model)")
	return path, nil
}

type qwenOAuthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	ResourceURL  string `json:"resource_url"`
}

// qwenOAuthPoll 免费线轮询：首次立即问；pending 重置 2s；429 slow_down
// ×1.5 封顶 10s；401 过期终止；非 slow_down 429 终止。
func qwenOAuthPoll(ctx context.Context, opts QwenLoginOptions, auth, deviceCode, verifier string, expiresAt time.Time) (*qwenOAuthTokenResponse, error) {
	say := func(format string, args ...any) { qwenSay(opts.Output, format, args...) }
	deadline := time.Now().Add(opts.PollTimeout)
	if expiresAt.Before(deadline) {
		deadline = expiresAt
	}
	interval := opts.PollInterval
	initial := opts.PollInterval
	form := url.Values{
		"grant_type":    {qwenDeviceGrantType},
		"client_id":     {qwenOAuthClientID},
		"device_code":   {deviceCode},
		"code_verifier": {verifier},
	}
	first := true
	lastProgress := time.Now()
	for {
		if !first {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(interval):
			}
		}
		first = false
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timeout waiting for qwen device authorization")
		}
		// 静默轮询看起来像卡死：每 30s 报一次等待进度。
		if time.Since(lastProgress) >= 30*time.Second {
			say("Waiting for authorization... (%s left)", time.Until(deadline).Round(time.Second))
			lastProgress = time.Now()
		}
		status, data, _, err := qwenPostForm(ctx, opts.Client, auth+qwenOAuthTokenPath, form, nil)
		if err != nil {
			// 单次网络失败不判决（照 zcode 轮询语义），退避继续。
			say("Poll failed: %v", err)
			interval = qwenOAuthSlowDownInterval(interval)
			continue
		}
		switch {
		case status == http.StatusOK:
			var tokens qwenOAuthTokenResponse
			if err := json.Unmarshal(data, &tokens); err != nil {
				return nil, fmt.Errorf("parse token response: %w", err)
			}
			if tokens.AccessToken == "" {
				return nil, fmt.Errorf("token response missing access_token")
			}
			say("Authorized.")
			return &tokens, nil
		case status == http.StatusBadRequest && qwenOAuthError(data) == "authorization_pending":
			interval = initial
		case status == http.StatusTooManyRequests && qwenOAuthError(data) == "slow_down":
			interval = qwenOAuthSlowDownInterval(interval)
		case status == http.StatusUnauthorized:
			return nil, fmt.Errorf("qwen device code expired, run login qwen again")
		case status == http.StatusTooManyRequests:
			return nil, fmt.Errorf("qwen device authorization rate limited")
		default:
			// 上游对其他 400 错误会傻等到 attempt 上限；这里刻意提前终止，
			// access_denied/expired_token 等终态没有等待价值。
			if status == http.StatusMethodNotAllowed {
				return nil, fmt.Errorf("qwen token endpoint returned 405 (upstream WAF block): the free-line token endpoint is blocked on this network; try `login qwen --line subscription` or another network")
			}
			if oauthErr := qwenOAuthError(data); oauthErr != "" {
				return nil, fmt.Errorf("qwen device authorization failed: %s", oauthErr)
			}
			return nil, fmt.Errorf("qwen token endpoint returned %d: %s", status, qwenErrorBody(data))
		}
	}
}

/* -------------------------------------------------------------------------- */
/* 订阅线                                                                      */
/* -------------------------------------------------------------------------- */

func runQwenSubscriptionLogin(ctx context.Context, opts QwenLoginOptions) (string, error) {
	say := func(format string, args ...any) { qwenSay(opts.Output, format, args...) }
	auth := strings.TrimRight(opts.AuthBaseURL, "/")
	web := strings.TrimRight(opts.WebBaseURL, "/")

	say("Starting device authorization at %s ...", auth)
	form := url.Values{
		"client_id": {qwenSubClientID},
		"scope":     {qwenSubScope},
	}
	status, data, _, err := qwenPostForm(ctx, opts.Client, auth+qwenSubDeviceCodePath, form, nil)
	if err != nil {
		return "", fmt.Errorf("request device code: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("device code request failed: %d %s", status, qwenErrorBody(data))
	}
	var device qwenDeviceCodeResponse
	if err := json.Unmarshal(data, &device); err != nil {
		return "", fmt.Errorf("parse device code response: %w", err)
	}
	if device.DeviceCode == "" || device.UserCode == "" {
		return "", fmt.Errorf("device code response missing device_code/user_code")
	}
	// expiresAt 从请求发起时刻起算（上游语义）。
	expiresAt := time.Now().Add(time.Duration(device.ExpiresIn) * time.Second)
	link := fmt.Sprintf("%s/authorize?user_code=%s&client=cli&entry=qwen_code&paywallScene=cli", web, url.QueryEscape(device.UserCode))
	say("User code: %s", device.UserCode)
	if opts.OnProgress != nil {
		opts.OnProgress("awaiting_authorization", link, expiresAt)
	}
	qwenOpenBrowser(opts, say, link)

	interval := time.Duration(device.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	// 测试缝隙：覆盖服务端下发的初始 interval，避免单测睡真实秒。
	if opts.PollInterval > 0 {
		interval = opts.PollInterval
	}
	tokens, err := qwenSubPoll(ctx, opts, auth, device.DeviceCode, interval, expiresAt)
	if err != nil {
		return "", err
	}
	creds := &qwenSubscriptionCreds{
		Revision: qwenUUID(),
		// baseUrl/clientId 写规范常量而非 --auth-url 覆盖值，
		// 否则读取侧 matcher 拒认。
		BaseURL:  qwenSubAuthBaseURL,
		ClientID: qwenSubClientID,
		Tokens:   tokens,
	}
	path, err := storeQwenSubscriptionCreds(opts.TokenStorePath, creds)
	if err != nil {
		return "", fmt.Errorf("store credential: %w", err)
	}
	say("Login complete. Credential stored at %s", path)
	qwenPrintUserInfo(ctx, opts, auth, tokens.AccessToken, say)
	say("Configure the candidate with qwen_subscription: true (model qwen4-max / qwen3.8-max / qwen3.8-flash)")
	return path, nil
}

// qwenSubPoll 订阅线轮询：先等后问；pending 用服务端 interval；
// slow_down +5s；429/5xx/网络错误取 max(interval, delay*2, Retry-After)。
func qwenSubPoll(ctx context.Context, opts QwenLoginOptions, auth, deviceCode string, interval time.Duration, expiresAt time.Time) (*qwenSubscriptionTokens, error) {
	say := func(format string, args ...any) { qwenSay(opts.Output, format, args...) }
	deadline := time.Now().Add(opts.PollTimeout)
	deadlineErr := errors.New("timeout waiting for qwen device authorization")
	if expiresAt.Before(deadline) {
		deadline = expiresAt
		deadlineErr = errors.New("qwen device code expired (expired_token), run login qwen again")
	}
	delay := interval
	form := url.Values{
		"grant_type":  {qwenDeviceGrantType},
		"client_id":   {qwenSubClientID},
		"device_code": {deviceCode},
	}
	lastProgress := time.Now()
	for {
		wait := delay
		if remaining := time.Until(deadline); remaining < wait {
			wait = remaining
		}
		if wait > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
		}
		if !time.Now().Before(deadline) {
			return nil, deadlineErr
		}
		// 静默轮询看起来像卡死：每 30s 报一次等待进度。
		if time.Since(lastProgress) >= 30*time.Second {
			say("Waiting for authorization... (%s left)", time.Until(deadline).Round(time.Second))
			lastProgress = time.Now()
		}
		status, data, retryAfter, err := qwenPostForm(ctx, opts.Client, auth+qwenSubTokenPath, form, nil)
		if err != nil || status == http.StatusTooManyRequests || status >= 500 {
			if err != nil {
				say("Poll failed: %v", err)
			}
			delay = qwenSubBackoffDelay(interval, delay, qwenRetryAfterDuration(retryAfter, time.Now()))
			continue
		}
		if status == http.StatusOK {
			tokens, err := qwenParseSubscriptionTokens(data)
			if err != nil {
				return nil, err
			}
			say("Authorized.")
			return tokens, nil
		}
		oauthErr := qwenOAuthError(data)
		switch {
		case status == http.StatusBadRequest && oauthErr == "authorization_pending":
			delay = interval
		case status == http.StatusBadRequest && oauthErr == "slow_down":
			interval += qwenSubSlowDownStep
			delay = interval
		default:
			if oauthErr != "" {
				return nil, fmt.Errorf("qwen device authorization failed: %s", oauthErr)
			}
			return nil, fmt.Errorf("qwen token endpoint returned %d: %s", status, qwenErrorBody(data))
		}
	}
}

// qwenParseSubscriptionTokens 解析并校验 token 响应：上游 schema 强制
// refresh_token 非空（轮换是常态）、token_type 为 Bearer。
func qwenParseSubscriptionTokens(data []byte) (*qwenSubscriptionTokens, error) {
	var tokens qwenSubscriptionTokens
	if err := json.Unmarshal(data, &tokens); err != nil {
		return nil, fmt.Errorf("parse token response: %w", err)
	}
	if tokens.AccessToken == "" || tokens.RefreshToken == "" {
		return nil, fmt.Errorf("token response missing access_token/refresh_token")
	}
	if tokens.TokenType == "" {
		tokens.TokenType = "Bearer"
	}
	if tokens.ExpiresAt == 0 && tokens.ExpiresIn > 0 {
		tokens.ExpiresAt = time.Now().Add(time.Duration(tokens.ExpiresIn) * time.Second).UnixMilli()
	}
	return &tokens, nil
}

// qwenPrintUserInfo 尽力而为打印账号信息，失败不阻塞登录。
func qwenPrintUserInfo(ctx context.Context, opts QwenLoginOptions, auth, accessToken string, say func(string, ...any)) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, auth+qwenSubUserInfoPath, nil)
	if err != nil {
		return
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", qwenUserAgent())
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := opts.Client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return
	}
	var info struct {
		Name  string `json:"name"`
		Email string `json:"email"`
	}
	if json.Unmarshal(data, &info) == nil && (info.Name != "" || info.Email != "") {
		say("Signed in as %s %s", info.Name, info.Email)
	}
}

/* -------------------------------------------------------------------------- */
/* 刷新                                                                        */
/* -------------------------------------------------------------------------- */

// refreshQwenOAuthCreds 免费线刷新（grant_type=refresh_token）。
// 400/401 返回 errQwenCredentialRejected（调用方只删自有文件）。
func refreshQwenOAuthCreds(ctx context.Context, client *http.Client, authBase string, creds *qwenOAuthCreds) (*qwenOAuthCreds, error) {
	if client == nil {
		client = &http.Client{Timeout: qwenRequestTimeout}
	}
	if authBase == "" {
		authBase = qwenOAuthAuthBaseURL
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {creds.RefreshToken},
		"client_id":     {qwenOAuthClientID},
	}
	status, data, _, err := qwenPostForm(ctx, client, strings.TrimRight(authBase, "/")+qwenOAuthTokenPath, form, nil)
	if err != nil {
		return nil, err
	}
	if status == http.StatusBadRequest || status == http.StatusUnauthorized {
		return nil, fmt.Errorf("%w: %d %s", errQwenCredentialRejected, status, qwenOAuthError(data))
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("refresh failed: %d %s", status, qwenErrorBody(data))
	}
	var tokens qwenOAuthTokenResponse
	if err := json.Unmarshal(data, &tokens); err != nil {
		return nil, fmt.Errorf("parse refresh response: %w", err)
	}
	if tokens.AccessToken == "" {
		return nil, fmt.Errorf("refresh response missing access_token")
	}
	refreshed := *creds
	refreshed.AccessToken = tokens.AccessToken
	if tokens.RefreshToken != "" {
		refreshed.RefreshToken = tokens.RefreshToken
	}
	if tokens.IDToken != "" {
		refreshed.IDToken = tokens.IDToken
	}
	if tokens.TokenType != "" {
		refreshed.TokenType = tokens.TokenType
	}
	if tokens.ExpiresIn > 0 {
		refreshed.ExpiryDate = time.Now().Add(time.Duration(tokens.ExpiresIn) * time.Second).UnixMilli()
	}
	// 刻意偏离上游：刷新响应缺 resource_url 时保留旧值（上游会丢，
	// 导致端点跳回 dashscope 默认），防端点抖动。
	if tokens.ResourceURL != "" {
		refreshed.ResourceURL = tokens.ResourceURL
	}
	return &refreshed, nil
}

// refreshQwenSubscriptionTokens 订阅线刷新。响应必须携带新 refresh_token
// （上游 schema 强制轮换）；body error=invalid_grant 返回
// errQwenCredentialRejected（调用方只删自有文件）。
func refreshQwenSubscriptionTokens(ctx context.Context, client *http.Client, authBase string, tokens *qwenSubscriptionTokens) (*qwenSubscriptionTokens, error) {
	if client == nil {
		client = &http.Client{Timeout: qwenRequestTimeout}
	}
	if authBase == "" {
		authBase = qwenSubAuthBaseURL
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tokens.RefreshToken},
		"client_id":     {qwenSubClientID},
	}
	status, data, _, err := qwenPostForm(ctx, client, strings.TrimRight(authBase, "/")+qwenSubTokenPath, form, nil)
	if err != nil {
		return nil, err
	}
	if qwenOAuthError(data) == "invalid_grant" {
		return nil, fmt.Errorf("%w: invalid_grant", errQwenCredentialRejected)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("refresh failed: %d %s", status, qwenErrorBody(data))
	}
	refreshed, err := qwenParseSubscriptionTokens(data)
	if err != nil {
		return nil, err
	}
	if refreshed.Scope == "" {
		refreshed.Scope = tokens.Scope
	}
	return refreshed, nil
}

/* -------------------------------------------------------------------------- */
/* 落盘（0700 目录 / 0600 tmp+rename，照 storeMistralToken）                     */
/* -------------------------------------------------------------------------- */

func storeQwenOAuthCreds(path string, creds *qwenOAuthCreds) (string, error) {
	if path == "" {
		path = qwenStorePath("", qwenOAuthStoreName)
		if path == "" {
			return "", fmt.Errorf("resolve home directory failed")
		}
	}
	return writeQwenCredsFile(path, creds)
}

func storeQwenSubscriptionCreds(path string, creds *qwenSubscriptionCreds) (string, error) {
	if path == "" {
		path = qwenStorePath("", qwenSubStoreName)
		if path == "" {
			return "", fmt.Errorf("resolve home directory failed")
		}
	}
	return writeQwenCredsFile(path, creds)
}

func writeQwenCredsFile(path string, v any) (string, error) {
	encoded, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode credential failed: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("create directory failed: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, encoded, 0o600); err != nil {
		return "", fmt.Errorf("write credential file failed: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("set permissions failed: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("replace credential file failed: %w", err)
	}
	return path, nil
}
