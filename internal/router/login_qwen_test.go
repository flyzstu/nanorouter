package router

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	json "github.com/goccy/go-json"
)

func resetQwenCaches() {
	qwenOAuthCache.Lock()
	qwenOAuthCache.at, qwenOAuthCache.creds, qwenOAuthCache.own, qwenOAuthCache.loaded = time.Time{}, nil, false, false
	qwenOAuthCache.Unlock()
	qwenSubCache.Lock()
	qwenSubCache.at, qwenSubCache.creds, qwenSubCache.own, qwenSubCache.loaded = time.Time{}, nil, false, false
	qwenSubCache.Unlock()
}

func qwenTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	return home
}

func qwenWriteJSON(t *testing.T, path string, v any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func qwenJSONResponse(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

/* -------------------------------------------------------------------------- */
/* 纯函数                                                                      */
/* -------------------------------------------------------------------------- */

func TestQwenOAuthBaseURLNormalization(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", qwenOAuthDefaultBaseURL},
		{"portal.example.com", "https://portal.example.com/v1"},
		{"https://x.example/v1", "https://x.example/v1"},
		{"http://x.example/", "http://x.example/v1"},
		{"https://x.example/v1/", "https://x.example/v1"},
		{"  https://x.example/compatible-mode/v1  ", "https://x.example/compatible-mode/v1"},
	}
	for _, tc := range cases {
		if got := qwenOAuthBaseURL(tc.in); got != tc.want {
			t.Errorf("qwenOAuthBaseURL(%q)=%q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestQwenOAuthSlowDownInterval(t *testing.T) {
	if got := qwenOAuthSlowDownInterval(2 * time.Second); got != 3*time.Second {
		t.Errorf("2s→%v, want 3s", got)
	}
	if got := qwenOAuthSlowDownInterval(8 * time.Second); got != qwenOAuthPollMax {
		t.Errorf("8s→%v, want cap 10s", got)
	}
	if got := qwenOAuthSlowDownInterval(qwenOAuthPollMax); got != qwenOAuthPollMax {
		t.Errorf("10s→%v, want cap 10s", got)
	}
}

func TestQwenSubBackoffDelay(t *testing.T) {
	if got := qwenSubBackoffDelay(5*time.Second, time.Second, 0); got != 5*time.Second {
		t.Errorf("interval floor: %v", got)
	}
	if got := qwenSubBackoffDelay(time.Second, 4*time.Second, 0); got != 8*time.Second {
		t.Errorf("double: %v", got)
	}
	if got := qwenSubBackoffDelay(time.Second, time.Second, 30*time.Second); got != 30*time.Second {
		t.Errorf("retry-after floor: %v", got)
	}
}

func TestQwenRetryAfterDuration(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	if got := qwenRetryAfterDuration("12", now); got != 12*time.Second {
		t.Errorf("seconds: %v", got)
	}
	if got := qwenRetryAfterDuration(now.Add(30*time.Second).Format(http.TimeFormat), now); got != 30*time.Second {
		t.Errorf("http-date: %v", got)
	}
	if got := qwenRetryAfterDuration("garbage", now); got != 0 {
		t.Errorf("garbage: %v", got)
	}
	if got := qwenRetryAfterDuration("", now); got != 0 {
		t.Errorf("empty: %v", got)
	}
}

func TestQwenWithChatTracking(t *testing.T) {
	got := qwenWithChatTracking("https://chat.qwen.ai/verify?user_code=ABC")
	if !strings.Contains(got, "entry=qwen_code") || !strings.Contains(got, "paywallScene=cli") {
		t.Errorf("tracking params missing: %s", got)
	}
	thirdParty := "https://evil.example/verify?user_code=ABC"
	if qwenWithChatTracking(thirdParty) != thirdParty {
		t.Errorf("third-party origin must not be touched")
	}
}

func TestQwenUserAgentShape(t *testing.T) {
	ua := qwenUserAgent()
	if !strings.HasPrefix(ua, "QwenCode/"+QwenClientVersion+" (") || !strings.HasSuffix(ua, ")") {
		t.Errorf("ua shape: %s", ua)
	}
}

/* -------------------------------------------------------------------------- */
/* 免费线设备码流程                                                             */
/* -------------------------------------------------------------------------- */

func TestQwenOAuthLoginDeviceFlow(t *testing.T) {
	resetQwenCaches()
	var mu sync.Mutex
	var challenge, requestID string
	var tokenCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case qwenOAuthDeviceCodePath:
			if got := r.Header.Get("Content-Type"); got != "application/x-www-form-urlencoded" {
				t.Errorf("device code content-type: %s", got)
			}
			if got := r.Header.Get("User-Agent"); got != qwenUserAgent() {
				t.Errorf("device code UA: %s (WAF requires first-party UA)", got)
			}
			if got := r.PostFormValue("client_id"); got != qwenOAuthClientID {
				t.Errorf("client_id: %s", got)
			}
			if got := r.PostFormValue("scope"); got != qwenOAuthScope {
				t.Errorf("scope: %s", got)
			}
			if got := r.PostFormValue("code_challenge_method"); got != "S256" {
				t.Errorf("challenge method: %s", got)
			}
			mu.Lock()
			challenge = r.PostFormValue("code_challenge")
			requestID = r.Header.Get("x-request-id")
			mu.Unlock()
			qwenJSONResponse(w, 200, map[string]any{
				"device_code":               "dev-1",
				"user_code":                 "USER-CODE",
				"verification_uri_complete": "https://chat.qwen.ai/verify?user_code=USER-CODE",
				"expires_in":                300,
			})
		case qwenOAuthTokenPath:
			n := atomic.AddInt32(&tokenCalls, 1)
			if n == 1 {
				qwenJSONResponse(w, 400, map[string]string{"error": "authorization_pending"})
				return
			}
			if got := r.PostFormValue("grant_type"); got != qwenDeviceGrantType {
				t.Errorf("grant_type: %s", got)
			}
			if got := r.PostFormValue("device_code"); got != "dev-1" {
				t.Errorf("device_code: %s", got)
			}
			verifier := r.PostFormValue("code_verifier")
			mu.Lock()
			wantChallenge := challenge
			mu.Unlock()
			if mistralCodeChallenge(verifier) != wantChallenge {
				t.Errorf("verifier does not match S256 challenge")
			}
			if r.Header.Get("x-request-id") != "" {
				t.Errorf("token poll must not carry x-request-id")
			}
			qwenJSONResponse(w, 200, map[string]any{
				"access_token": "at-1", "refresh_token": "rt-1",
				"token_type": "Bearer", "expires_in": 3600,
				"resource_url": "portal.example.com",
			})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	var out bytes.Buffer
	storePath := filepath.Join(t.TempDir(), "creds.json")
	path, err := RunQwenLogin(context.Background(), QwenLoginOptions{
		AuthBaseURL: srv.URL, Client: srv.Client(), Output: &out,
		TokenStorePath: storePath, PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if path != storePath {
		t.Fatalf("store path %s", path)
	}
	mu.Lock()
	if len(challenge) != 43 {
		t.Errorf("challenge length %d, want 43 (base64url sha256)", len(challenge))
	}
	if requestID == "" {
		t.Errorf("device code request missing x-request-id")
	}
	mu.Unlock()
	if !strings.Contains(out.String(), "entry=qwen_code") || !strings.Contains(out.String(), "paywallScene=cli") {
		t.Errorf("tracking params missing in output: %s", out.String())
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("file mode %v, want 0600", info.Mode().Perm())
	}
	creds, err := readQwenOAuthCredsFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if creds.AccessToken != "at-1" || creds.RefreshToken != "rt-1" || creds.ResourceURL != "portal.example.com" {
		t.Fatalf("creds=%+v", creds)
	}
	if creds.ExpiryDate <= time.Now().UnixMilli() {
		t.Errorf("expiry_date not in the future: %d", creds.ExpiryDate)
	}
}

func TestQwenOAuthPollTerminalStates(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    map[string]string
		wantErr string
	}{
		{"expired 401", 401, map[string]string{"error": "expired_token"}, "expired"},
		{"rate limited 429", 429, map[string]string{"error": "rate_limit"}, "rate limited"},
		{"access denied", 400, map[string]string{"error": "access_denied"}, "access_denied"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				qwenJSONResponse(w, tc.status, tc.body)
			}))
			defer srv.Close()
			_, err := qwenOAuthPoll(context.Background(), QwenLoginOptions{
				Client: srv.Client(), Output: &bytes.Buffer{}, PollInterval: time.Millisecond, PollTimeout: time.Minute,
			}, srv.URL, "dev", "verifier", time.Now().Add(time.Minute))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err=%v, want contains %q", err, tc.wantErr)
			}
		})
	}
}

func TestQwenOAuthPollSlowDownThenSuccess(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n <= 2 {
			qwenJSONResponse(w, 429, map[string]string{"error": "slow_down"})
			return
		}
		qwenJSONResponse(w, 200, map[string]any{"access_token": "at", "expires_in": 60})
	}))
	defer srv.Close()
	tokens, err := qwenOAuthPoll(context.Background(), QwenLoginOptions{
		Client: srv.Client(), Output: &bytes.Buffer{}, PollInterval: time.Millisecond, PollTimeout: time.Minute,
	}, srv.URL, "dev", "verifier", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if tokens.AccessToken != "at" || atomic.LoadInt32(&calls) != 3 {
		t.Fatalf("tokens=%+v calls=%d", tokens, calls)
	}
}

/* -------------------------------------------------------------------------- */
/* 订阅线设备码流程                                                             */
/* -------------------------------------------------------------------------- */

func TestQwenSubscriptionLoginDeviceFlow(t *testing.T) {
	resetQwenCaches()
	var tokenCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case qwenSubDeviceCodePath:
			if got := r.Header.Get("User-Agent"); got != qwenUserAgent() {
				t.Errorf("device code UA: %s (WAF requires first-party UA)", got)
			}
			if got := r.PostFormValue("client_id"); got != qwenSubClientID {
				t.Errorf("client_id: %s", got)
			}
			if got := r.PostFormValue("scope"); got != qwenSubScope {
				t.Errorf("scope: %s", got)
			}
			if r.PostFormValue("code_challenge") != "" {
				t.Errorf("subscription line must not send PKCE fields")
			}
			qwenJSONResponse(w, 200, map[string]any{
				"device_code": "dev-sub", "user_code": "SUB-CODE",
				"expires_in": 300, "interval": 1,
			})
		case qwenSubTokenPath:
			n := atomic.AddInt32(&tokenCalls, 1)
			if n == 1 {
				qwenJSONResponse(w, 400, map[string]string{"error": "authorization_pending"})
				return
			}
			if got := r.PostFormValue("grant_type"); got != qwenDeviceGrantType {
				t.Errorf("grant_type: %s", got)
			}
			if r.PostFormValue("code_verifier") != "" {
				t.Errorf("subscription poll must not send code_verifier")
			}
			qwenJSONResponse(w, 200, map[string]any{
				"access_token": "sat-1", "refresh_token": "srt-1",
				"token_type": "Bearer", "expires_in": 900,
				"scope": qwenSubScope,
			})
		case qwenSubUserInfoPath:
			if got := r.Header.Get("Authorization"); got != "Bearer sat-1" {
				t.Errorf("userinfo authorization: %s", got)
			}
			qwenJSONResponse(w, 200, map[string]string{"email": "user@example.com"})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	var out bytes.Buffer
	storePath := filepath.Join(t.TempDir(), "sub.json")
	path, err := RunQwenLogin(context.Background(), QwenLoginOptions{
		Line: QwenLineSubscription, AuthBaseURL: srv.URL, Client: srv.Client(),
		Output: &out, TokenStorePath: storePath, PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if path != storePath {
		t.Fatalf("store path %s", path)
	}
	printed := out.String()
	for _, want := range []string{"/authorize?user_code=SUB-CODE", "client=cli", "entry=qwen_code", "paywallScene=cli", "user@example.com"} {
		if !strings.Contains(printed, want) {
			t.Errorf("output missing %q: %s", want, printed)
		}
	}
	creds, err := readQwenSubscriptionCredsFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if creds.Revision == "" || creds.BaseURL != qwenSubAuthBaseURL || creds.ClientID != qwenSubClientID {
		t.Fatalf("canonical fields wrong: %+v", creds)
	}
	if creds.Tokens.AccessToken != "sat-1" || creds.Tokens.RefreshToken != "srt-1" {
		t.Fatalf("tokens=%+v", creds.Tokens)
	}
	if creds.Tokens.ExpiresAt <= time.Now().UnixMilli() {
		t.Errorf("expiresAt not in the future")
	}
}

func TestQwenSubPollExpired(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		qwenJSONResponse(w, 400, map[string]string{"error": "authorization_pending"})
	}))
	defer srv.Close()
	_, err := qwenSubPoll(context.Background(), QwenLoginOptions{
		Client: srv.Client(), Output: &bytes.Buffer{}, PollTimeout: time.Minute,
	}, srv.URL, "dev", time.Millisecond, time.Now().Add(5*time.Millisecond))
	if err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("err=%v, want expired", err)
	}
}

/* -------------------------------------------------------------------------- */
/* 刷新                                                                        */
/* -------------------------------------------------------------------------- */

func TestQwenOAuthRefreshRotationAndDefaults(t *testing.T) {
	var mode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != qwenOAuthTokenPath {
			t.Errorf("path %s", r.URL.Path)
		}
		if got := r.PostFormValue("grant_type"); got != "refresh_token" {
			t.Errorf("grant_type: %s", got)
		}
		if got := r.PostFormValue("client_id"); got != qwenOAuthClientID {
			t.Errorf("client_id: %s", got)
		}
		switch mode {
		case "rotate":
			qwenJSONResponse(w, 200, map[string]any{
				"access_token": "at-new", "refresh_token": "rt-new",
				"expires_in": 3600, "resource_url": "new.example.com",
			})
		case "minimal":
			qwenJSONResponse(w, 200, map[string]any{"access_token": "at-new", "expires_in": 3600})
		case "rejected":
			qwenJSONResponse(w, 400, map[string]string{"error": "invalid_grant"})
		}
	}))
	defer srv.Close()
	old := &qwenOAuthCreds{AccessToken: "at-old", RefreshToken: "rt-old", IDToken: "id-old", TokenType: "Bearer", ResourceURL: "old.example.com", ExpiryDate: 1}

	mode = "rotate"
	got, err := refreshQwenOAuthCreds(context.Background(), srv.Client(), srv.URL, old)
	if err != nil {
		t.Fatal(err)
	}
	if got.RefreshToken != "rt-new" || got.ResourceURL != "new.example.com" || got.AccessToken != "at-new" {
		t.Fatalf("rotation: %+v", got)
	}

	mode = "minimal"
	got, err = refreshQwenOAuthCreds(context.Background(), srv.Client(), srv.URL, old)
	if err != nil {
		t.Fatal(err)
	}
	// 刻意偏离上游：缺省 refresh_token/resource_url 保留旧值。
	if got.RefreshToken != "rt-old" || got.ResourceURL != "old.example.com" || got.IDToken != "id-old" {
		t.Fatalf("defaults: %+v", got)
	}

	mode = "rejected"
	_, err = refreshQwenOAuthCreds(context.Background(), srv.Client(), srv.URL, old)
	if !errors.Is(err, errQwenCredentialRejected) {
		t.Fatalf("err=%v, want errQwenCredentialRejected", err)
	}
}

func TestQwenSubscriptionRefresh(t *testing.T) {
	var mode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != qwenSubTokenPath {
			t.Errorf("path %s", r.URL.Path)
		}
		switch mode {
		case "rotate":
			qwenJSONResponse(w, 200, map[string]any{
				"access_token": "sat-new", "refresh_token": "srt-new",
				"token_type": "Bearer", "expires_in": 900,
			})
		case "no-refresh":
			qwenJSONResponse(w, 200, map[string]any{"access_token": "sat-new", "expires_in": 900})
		case "invalid-grant":
			qwenJSONResponse(w, 400, map[string]string{"error": "invalid_grant"})
		}
	}))
	defer srv.Close()
	old := &qwenSubscriptionTokens{AccessToken: "sat-old", RefreshToken: "srt-old", TokenType: "Bearer", Scope: qwenSubScope}

	mode = "rotate"
	got, err := refreshQwenSubscriptionTokens(context.Background(), srv.Client(), srv.URL, old)
	if err != nil {
		t.Fatal(err)
	}
	if got.RefreshToken != "srt-new" || got.Scope != qwenSubScope {
		t.Fatalf("rotation: %+v", got)
	}

	mode = "no-refresh"
	if _, err = refreshQwenSubscriptionTokens(context.Background(), srv.Client(), srv.URL, old); err == nil {
		t.Fatal("missing refresh_token in response must fail (upstream schema forces rotation)")
	}

	mode = "invalid-grant"
	_, err = refreshQwenSubscriptionTokens(context.Background(), srv.Client(), srv.URL, old)
	if !errors.Is(err, errQwenCredentialRejected) {
		t.Fatalf("err=%v, want errQwenCredentialRejected", err)
	}
}

/* -------------------------------------------------------------------------- */
/* 凭据编排：官方回退、单飞、证伪删除                                             */
/* -------------------------------------------------------------------------- */

func TestQwenOfficialFallbackNeverRefreshes(t *testing.T) {
	resetQwenCaches()
	home := qwenTestHome(t)
	var refreshCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&refreshCalls, 1)
		qwenJSONResponse(w, 200, map[string]any{"access_token": "should-not-happen", "expires_in": 3600})
	}))
	defer srv.Close()
	qwenOAuthRefreshBaseOverride = srv.URL
	qwenSubRefreshBaseOverride = srv.URL
	t.Cleanup(func() { qwenOAuthRefreshBaseOverride, qwenSubRefreshBaseOverride = "", "" })

	r := &Router{}
	officialOAuth := filepath.Join(home, ".qwen", qwenOfficialOAuthName)
	officialSub := filepath.Join(home, ".qwen", qwenOfficialSubName)

	// 有效官方免费凭据：直接返回，不刷新、不落自有文件。
	qwenWriteJSON(t, officialOAuth, &qwenOAuthCreds{
		AccessToken: "official-at", RefreshToken: "official-rt", TokenType: "Bearer",
		ExpiryDate: time.Now().Add(time.Hour).UnixMilli(),
	})
	creds, err := r.qwenOAuthCredentials(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if creds.AccessToken != "official-at" {
		t.Fatalf("creds=%+v", creds)
	}
	if _, err := os.Stat(filepath.Join(home, ".nanorouter", qwenOAuthStoreName)); !os.IsNotExist(err) {
		t.Errorf("own store must not be created for official source")
	}

	// 过期官方免费凭据：报错且不刷新。
	resetQwenCaches()
	qwenWriteJSON(t, officialOAuth, &qwenOAuthCreds{
		AccessToken: "official-at", RefreshToken: "official-rt", TokenType: "Bearer",
		ExpiryDate: time.Now().Add(-time.Hour).UnixMilli(),
	})
	before, _ := os.ReadFile(officialOAuth)
	if _, err := r.qwenOAuthCredentials(context.Background()); err == nil || !strings.Contains(err.Error(), "official") {
		t.Fatalf("err=%v, want official-expired error", err)
	}
	after, _ := os.ReadFile(officialOAuth)
	if !bytes.Equal(before, after) {
		t.Errorf("official file must stay byte-identical")
	}

	// 有效官方订阅凭据（嵌套 tokens）。
	resetQwenCaches()
	qwenWriteJSON(t, officialSub, &qwenSubscriptionCreds{
		Revision: "rev", BaseURL: qwenSubAuthBaseURL, ClientID: qwenSubClientID,
		Tokens: &qwenSubscriptionTokens{
			AccessToken: "official-sat", RefreshToken: "official-srt", TokenType: "Bearer",
			ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		},
	})
	token, err := r.qwenSubscriptionToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if token != "official-sat" {
		t.Fatalf("token=%s", token)
	}

	// baseUrl/clientId 不匹配的官方订阅文件视作无凭据。
	resetQwenCaches()
	qwenWriteJSON(t, officialSub, &qwenSubscriptionCreds{
		Revision: "rev", BaseURL: "https://elsewhere.example", ClientID: qwenSubClientID,
		Tokens: &qwenSubscriptionTokens{AccessToken: "x", RefreshToken: "y", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()},
	})
	if _, err := r.qwenSubscriptionToken(context.Background()); err == nil {
		t.Fatal("mismatched official subscription file must be ignored")
	}

	if n := atomic.LoadInt32(&refreshCalls); n != 0 {
		t.Fatalf("official source triggered %d refresh calls, want 0", n)
	}
}

func TestQwenOwnRefreshSingleFlight(t *testing.T) {
	resetQwenCaches()
	home := qwenTestHome(t)
	var refreshCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&refreshCalls, 1)
		if got := r.PostFormValue("refresh_token"); got != "rt-old" {
			t.Errorf("refresh_token: %s", got)
		}
		qwenJSONResponse(w, 200, map[string]any{
			"access_token": "at-new", "refresh_token": "rt-new", "expires_in": 3600,
		})
	}))
	defer srv.Close()
	qwenOAuthRefreshBaseOverride = srv.URL
	t.Cleanup(func() { qwenOAuthRefreshBaseOverride = "" })

	ownPath := filepath.Join(home, ".nanorouter", qwenOAuthStoreName)
	qwenWriteJSON(t, ownPath, &qwenOAuthCreds{
		AccessToken: "at-old", RefreshToken: "rt-old", TokenType: "Bearer",
		ExpiryDate: time.Now().Add(10 * time.Second).UnixMilli(), // 30s leeway 内 → 触发刷新
	})

	r := &Router{}
	var wg sync.WaitGroup
	results := make([]string, 8)
	errs := make([]error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			creds, err := r.qwenOAuthCredentials(context.Background())
			if creds != nil {
				results[i] = creds.AccessToken
			}
			errs[i] = err
		}(i)
	}
	wg.Wait()
	for i := range results {
		if errs[i] != nil || results[i] != "at-new" {
			t.Fatalf("goroutine %d: token=%s err=%v", i, results[i], errs[i])
		}
	}
	if n := atomic.LoadInt32(&refreshCalls); n != 1 {
		t.Fatalf("refresh calls=%d, want 1 (single flight)", n)
	}
	creds, err := readQwenOAuthCredsFile(ownPath)
	if err != nil {
		t.Fatal(err)
	}
	if creds.RefreshToken != "rt-new" {
		t.Fatalf("rotated refresh_token not written back: %+v", creds)
	}
	info, _ := os.Stat(ownPath)
	if info.Mode().Perm() != 0o600 {
		t.Errorf("rewritten file mode %v", info.Mode().Perm())
	}
}

func TestQwenRejectedRefreshDeletesOwnOnly(t *testing.T) {
	resetQwenCaches()
	home := qwenTestHome(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		qwenJSONResponse(w, 401, map[string]string{"error": "invalid_grant"})
	}))
	defer srv.Close()
	qwenOAuthRefreshBaseOverride = srv.URL
	t.Cleanup(func() { qwenOAuthRefreshBaseOverride = "" })

	ownPath := filepath.Join(home, ".nanorouter", qwenOAuthStoreName)
	qwenWriteJSON(t, ownPath, &qwenOAuthCreds{
		AccessToken: "at-old", RefreshToken: "rt-old", TokenType: "Bearer",
		ExpiryDate: time.Now().Add(10 * time.Second).UnixMilli(),
	})
	officialPath := filepath.Join(home, ".qwen", qwenOfficialOAuthName)
	qwenWriteJSON(t, officialPath, &qwenOAuthCreds{
		AccessToken: "official-at", RefreshToken: "official-rt", TokenType: "Bearer",
		ExpiryDate: time.Now().Add(time.Hour).UnixMilli(),
	})
	before, _ := os.ReadFile(officialPath)

	r := &Router{}
	_, err := r.qwenOAuthCredentials(context.Background())
	if err == nil || !strings.Contains(err.Error(), "login qwen") {
		t.Fatalf("err=%v, want actionable login hint", err)
	}
	if _, statErr := os.Stat(ownPath); !os.IsNotExist(statErr) {
		t.Errorf("own store must be deleted after rejection")
	}
	after, _ := os.ReadFile(officialPath)
	if !bytes.Equal(before, after) {
		t.Errorf("official file must stay byte-identical")
	}
}

func TestQwenSubscriptionRejectedRefreshDeletesOwnOnly(t *testing.T) {
	resetQwenCaches()
	home := qwenTestHome(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		qwenJSONResponse(w, 400, map[string]string{"error": "invalid_grant"})
	}))
	defer srv.Close()
	qwenSubRefreshBaseOverride = srv.URL
	t.Cleanup(func() { qwenSubRefreshBaseOverride = "" })

	ownPath := filepath.Join(home, ".nanorouter", qwenSubStoreName)
	qwenWriteJSON(t, ownPath, &qwenSubscriptionCreds{
		Revision: "rev", BaseURL: qwenSubAuthBaseURL, ClientID: qwenSubClientID,
		Tokens: &qwenSubscriptionTokens{
			AccessToken: "sat-old", RefreshToken: "srt-old", TokenType: "Bearer",
			ExpiresAt: time.Now().Add(10 * time.Second).UnixMilli(),
		},
	})
	r := &Router{}
	_, err := r.qwenSubscriptionToken(context.Background())
	if err == nil || !strings.Contains(err.Error(), "login qwen") {
		t.Fatalf("err=%v, want actionable login hint", err)
	}
	if _, statErr := os.Stat(ownPath); !os.IsNotExist(statErr) {
		t.Errorf("own store must be deleted after invalid_grant")
	}
}

func TestQwenNoteCredentialRejectedClearsCache(t *testing.T) {
	resetQwenCaches()
	qwenTestHome(t)
	qwenOAuthCache.Lock()
	qwenOAuthCache.creds = &qwenOAuthCreds{AccessToken: "cached-at"}
	qwenOAuthCache.at = time.Now()
	qwenOAuthCache.loaded = true
	qwenOAuthCache.Unlock()

	r := &Router{}
	// 非命中代际不清缓存。
	r.noteQwenCredentialRejected(Candidate{QwenOAuth: true}, "other-at")
	if !qwenOAuthCache.loaded {
		t.Fatal("cache must survive non-matching credential")
	}
	r.noteQwenCredentialRejected(Candidate{QwenOAuth: true}, "cached-at")
	if qwenOAuthCache.loaded {
		t.Fatal("cache must be cleared for matching credential")
	}
}
