package router

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	json "github.com/goccy/go-json"
	_ "github.com/ncruces/go-sqlite3/driver"
)

func newQwenTestRouter(t *testing.T, routeName string, candidates ...Candidate) *Router {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	r, err := New(Config{
		RequestTimeout: 2 * time.Second,
		Routes:         map[string]Route{routeName: {Candidates: candidates}},
	}, db)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func qwenChatUpstream(t *testing.T, inspect func(*http.Request)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if inspect != nil {
			inspect(r)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "chatcmpl-test", "object": "chat.completion",
			"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": "hi"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		})
	}))
}

func qwenChatRequest(model string) *http.Request {
	return httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
}

func TestQwenCandidateConfiguration(t *testing.T) {
	path := t.TempDir() + "/config.yaml"
	config := `routes:
  qwen-free:
    candidates:
      - id: qwen-oauth-coder
        qwen_oauth: true
        model: coder-model
        expose_as: qwen-coder
        vision: true
        responses_via_chat_completions: true
  qwen-subscription:
    candidates:
      - id: qwen-sub-qwen4-max
        qwen_subscription: true
        model: qwen4-max
        expose_as: qwen4-max
        context_length: 1000000
        vision: true
`
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	free := c.Routes["qwen-free"].Candidates[0]
	if !free.QwenOAuth || free.QwenSubscription || free.BaseURL != "" || free.Model != "coder-model" {
		t.Fatalf("free candidate=%+v", free)
	}
	sub := c.Routes["qwen-subscription"].Candidates[0]
	if !sub.QwenSubscription || sub.QwenOAuth || sub.BaseURL != "" || sub.ContextLength != 1000000 {
		t.Fatalf("subscription candidate=%+v", sub)
	}
}

func TestQwenCandidateValidateRules(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*Candidate)
		wantErr bool
	}{
		{"oauth alone", func(u *Candidate) { u.QwenOAuth = true }, false},
		{"subscription alone", func(u *Candidate) { u.QwenSubscription = true }, false},
		{"both lines", func(u *Candidate) { u.QwenOAuth = true; u.QwenSubscription = true }, true},
		{"anthropic conflict", func(u *Candidate) { u.QwenOAuth = true; u.Anthropic = true }, true},
		{"responses conflict", func(u *Candidate) { u.QwenOAuth = true; u.Responses = true }, true},
		{"vibe catalog conflict", func(u *Candidate) { u.QwenOAuth = true; u.VibeCatalog = true }, true},
		{"llama server conflict", func(u *Candidate) { u.QwenOAuth = true; u.LlamaServer = true }, true},
		{"simulate opencode conflict", func(u *Candidate) { u.QwenSubscription = true; u.SimulateOpenCode = true }, true},
		{"mistral compat conflict", func(u *Candidate) { u.QwenSubscription = true; u.MistralCompat = true }, true},
		{"responses via chat ok", func(u *Candidate) { u.QwenOAuth = true; u.ResponsesViaChatCompletions = true }, false},
	}
	var globalRetry RetryConfig
	if err := globalRetry.normalize(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := Candidate{ID: "qwen-test", Model: "coder-model"}
			tc.mutate(&u)
			err := u.validate(globalRetry)
			if tc.wantErr != (err != nil) {
				t.Fatalf("validate() err=%v, wantErr=%v", err, tc.wantErr)
			}
		})
	}
}

func TestQwenEmptyBaseURLOnlyAllowedForQwen(t *testing.T) {
	path := t.TempDir() + "/config.yaml"
	config := `routes:
  plain:
    candidates:
      - id: no-base
        model: some-model
`
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("non-qwen candidate without base_url must be rejected")
	}
}

/* -------------------------------------------------------------------------- */
/* 路由集成                                                                    */
/* -------------------------------------------------------------------------- */

func TestQwenOAuthFingerprintHeaders(t *testing.T) {
	resetQwenCaches()
	home := qwenTestHome(t)
	var gotPath, gotAuth, gotUA, gotDSUA, gotCC, gotAT, gotModel string
	upstream := qwenChatUpstream(t, func(r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotUA = r.Header.Get("User-Agent")
		gotDSUA = r.Header.Get("X-DashScope-UserAgent")
		gotCC = r.Header.Get("X-DashScope-CacheControl")
		gotAT = r.Header.Get("X-DashScope-AuthType")
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		gotModel, _ = payload["model"].(string)
	})
	defer upstream.Close()

	// resource_url 无 /v1 → 规范化追加，实际命中 /v1/chat/completions。
	qwenWriteJSON(t, filepath.Join(home, ".nanorouter", qwenOAuthStoreName), &qwenOAuthCreds{
		AccessToken: "at-file", RefreshToken: "rt-file", TokenType: "Bearer",
		ExpiryDate: time.Now().Add(time.Hour).UnixMilli(), ResourceURL: upstream.URL,
	})
	r := newQwenTestRouter(t, "qwen-free", Candidate{
		ID: "q", QwenOAuth: true, Model: "coder-model", ExposeAs: "qwen-coder",
	})
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, qwenChatRequest("qwen-coder"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if gotPath != "/v1/chat/completions" {
		t.Errorf("path=%s", gotPath)
	}
	if gotAuth != "Bearer at-file" {
		t.Errorf("authorization=%s", gotAuth)
	}
	if gotUA != qwenUserAgent() || gotDSUA != qwenUserAgent() {
		t.Errorf("UA=%s X-DashScope-UserAgent=%s, want %s", gotUA, gotDSUA, qwenUserAgent())
	}
	if gotCC != "enable" || gotAT != "qwen-oauth" {
		t.Errorf("CacheControl=%s AuthType=%s", gotCC, gotAT)
	}
	if gotModel != "coder-model" {
		t.Errorf("model=%s", gotModel)
	}
}

func TestQwenSubscriptionUAAndModels(t *testing.T) {
	resetQwenCaches()
	home := qwenTestHome(t)
	var gotAuth, gotUA, gotDSUA, gotCC, gotAT string
	upstream := qwenChatUpstream(t, func(r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotUA = r.Header.Get("User-Agent")
		gotDSUA = r.Header.Get("X-DashScope-UserAgent")
		gotCC = r.Header.Get("X-DashScope-CacheControl")
		gotAT = r.Header.Get("X-DashScope-AuthType")
	})
	defer upstream.Close()

	qwenWriteJSON(t, filepath.Join(home, ".nanorouter", qwenSubStoreName), &qwenSubscriptionCreds{
		Revision: "rev", BaseURL: qwenSubAuthBaseURL, ClientID: qwenSubClientID,
		Tokens: &qwenSubscriptionTokens{
			AccessToken: "sat-file", RefreshToken: "srt-file", TokenType: "Bearer",
			ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		},
	})
	r := newQwenTestRouter(t, "qwen-subscription", Candidate{
		ID: "s", QwenSubscription: true, BaseURL: upstream.URL,
		Model: "qwen4-max", ExposeAs: "qwen4-max", ContextLength: 1000000, Vision: true,
	})
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, qwenChatRequest("qwen4-max"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if gotAuth != "Bearer sat-file" {
		t.Errorf("authorization=%s", gotAuth)
	}
	if gotDSUA != "" || gotCC != "" || gotAT != "" {
		t.Errorf("subscription line must not carry DashScope fingerprint: %s %s %s", gotDSUA, gotCC, gotAT)
	}
	if gotUA != qwenUserAgent() {
		t.Errorf("subscription UA=%s, want %s (core mainline shape)", gotUA, qwenUserAgent())
	}

	rec = httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("models status=%d", rec.Code)
	}
	var list struct {
		Data []struct {
			ID       string         `json:"id"`
			Metadata map[string]any `json:"metadata"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range list.Data {
		if entry.ID == "qwen4-max" {
			found = true
			if entry.Metadata["context_length"] != float64(1000000) {
				t.Errorf("metadata=%v", entry.Metadata)
			}
		}
	}
	if !found {
		t.Fatalf("qwen4-max not published: %s", rec.Body.String())
	}
}

func TestQwenOAuthEnvKeySkipsCredentialFiles(t *testing.T) {
	resetQwenCaches()
	qwenTestHome(t) // 空 HOME：任何读文件尝试都会失败
	t.Setenv("QWEN_TEST_KEY", "env-key")
	var gotAuth string
	upstream := qwenChatUpstream(t, func(r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
	})
	defer upstream.Close()
	r := newQwenTestRouter(t, "qwen-free", Candidate{
		ID: "q", QwenOAuth: true, APIKeyEnv: "QWEN_TEST_KEY", BaseURL: upstream.URL,
		Model: "coder-model", ExposeAs: "qwen-coder",
	})
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, qwenChatRequest("qwen-coder"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if gotAuth != "Bearer env-key" {
		t.Errorf("authorization=%s", gotAuth)
	}
}

func TestQwenOAuthExplicitBaseURLOverridesResourceURL(t *testing.T) {
	resetQwenCaches()
	home := qwenTestHome(t)
	upstream := qwenChatUpstream(t, nil)
	defer upstream.Close()
	qwenWriteJSON(t, filepath.Join(home, ".nanorouter", qwenOAuthStoreName), &qwenOAuthCreds{
		AccessToken: "at-file", RefreshToken: "rt-file", TokenType: "Bearer",
		ExpiryDate: time.Now().Add(time.Hour).UnixMilli(), ResourceURL: "https://dead.example.invalid",
	})
	r := newQwenTestRouter(t, "qwen-free", Candidate{
		ID: "q", QwenOAuth: true, BaseURL: upstream.URL, Model: "coder-model", ExposeAs: "qwen-coder",
	})
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, qwenChatRequest("qwen-coder"))
	if rec.Code != http.StatusOK {
		t.Fatalf("explicit base_url must win over resource_url: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestQwenOAuthPreRequestRefresh(t *testing.T) {
	resetQwenCaches()
	home := qwenTestHome(t)
	refreshSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.PostFormValue("grant_type"); got != "refresh_token" {
			t.Errorf("grant_type=%s", got)
		}
		qwenJSONResponse(w, 200, map[string]any{
			"access_token": "at-new", "refresh_token": "rt-new", "expires_in": 3600,
		})
	}))
	defer refreshSrv.Close()
	qwenOAuthRefreshBaseOverride = refreshSrv.URL
	t.Cleanup(func() { qwenOAuthRefreshBaseOverride = "" })

	var gotAuth string
	upstream := qwenChatUpstream(t, func(r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
	})
	defer upstream.Close()
	ownPath := filepath.Join(home, ".nanorouter", qwenOAuthStoreName)
	qwenWriteJSON(t, ownPath, &qwenOAuthCreds{
		AccessToken: "at-old", RefreshToken: "rt-old", TokenType: "Bearer",
		ExpiryDate: time.Now().Add(10 * time.Second).UnixMilli(), ResourceURL: upstream.URL,
	})
	r := newQwenTestRouter(t, "qwen-free", Candidate{
		ID: "q", QwenOAuth: true, Model: "coder-model", ExposeAs: "qwen-coder",
	})
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, qwenChatRequest("qwen-coder"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if gotAuth != "Bearer at-new" {
		t.Errorf("authorization=%s, want refreshed token", gotAuth)
	}
	creds, err := readQwenOAuthCredsFile(ownPath)
	if err != nil {
		t.Fatal(err)
	}
	if creds.AccessToken != "at-new" || creds.RefreshToken != "rt-new" {
		t.Errorf("refreshed creds not written back: %+v", creds)
	}
}

func TestQwenOAuth401PassthroughInvalidatesCache(t *testing.T) {
	resetQwenCaches()
	home := qwenTestHome(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		qwenJSONResponse(w, 401, map[string]any{"error": map[string]string{"message": "bad token"}})
	}))
	defer upstream.Close()
	ownPath := filepath.Join(home, ".nanorouter", qwenOAuthStoreName)
	qwenWriteJSON(t, ownPath, &qwenOAuthCreds{
		AccessToken: "at-file", RefreshToken: "rt-file", TokenType: "Bearer",
		ExpiryDate: time.Now().Add(time.Hour).UnixMilli(), ResourceURL: upstream.URL,
	})
	r := newQwenTestRouter(t, "qwen-free", Candidate{
		ID: "q", QwenOAuth: true, Model: "coder-model", ExposeAs: "qwen-coder",
	})
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, qwenChatRequest("qwen-coder"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d, want 401 passthrough", rec.Code)
	}
	if qwenOAuthCache.loaded {
		t.Fatal("401 must invalidate the credential cache")
	}
	// 缓存失效后编排重读文件：官方 CLI 轮换过的场景由此自愈
	// （候选冷却沿用全局既有 401 行为，不在 qwen 分支特判）。
	qwenWriteJSON(t, ownPath, &qwenOAuthCreds{
		AccessToken: "at-rotated", RefreshToken: "rt-file", TokenType: "Bearer",
		ExpiryDate: time.Now().Add(time.Hour).UnixMilli(), ResourceURL: upstream.URL,
	})
	creds, err := r.qwenOAuthCredentials(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if creds.AccessToken != "at-rotated" {
		t.Fatalf("orchestration must re-read file after invalidation: %+v", creds)
	}
}
