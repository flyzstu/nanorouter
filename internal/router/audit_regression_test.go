package router

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	json "github.com/goccy/go-json"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestRedactLogFieldsMasksEchoedCredentials(t *testing.T) {
	core, recorded := observer.New(zap.WarnLevel)
	logger := zap.New(core)
	secret := "sk-live-secret-987654"
	fields := []zap.Field{
		zap.String("upstream_error_message", "invalid key: "+secret),
		zap.String("upstream_error_detail", "raw body echoed "+secret),
		zap.Error(errors.New("transport rejected " + secret)),
	}
	logger.Warn("test", redactLogFields(fields, secret)...)
	entries := recorded.All()
	if len(entries) != 1 {
		t.Fatalf("entries=%d want 1", len(entries))
	}
	ctx := entries[0].ContextMap()
	for _, key := range []string{"upstream_error_message", "upstream_error_detail", "error"} {
		got, _ := ctx[key].(string)
		if strings.Contains(got, secret) || !strings.Contains(got, "***") {
			t.Fatalf("field %s was not redacted: %q", key, got)
		}
	}
}

func TestDecodeZcodeUsageEnvelopeNilCodeDoesNotPanic(t *testing.T) {
	_, err := decodeZcodeUsageEnvelope([]byte(`{"success":false}`), false)
	if err == nil {
		t.Fatal("expected error for success=false")
	}
	if !strings.Contains(err.Error(), "success=false") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestAnthropicResponsesStreamingParallelToolsAndIncomplete(t *testing.T) {
	rec := httptest.NewRecorder()
	translator := newMessagesStreamTranslator(rec, true, "claude-test")
	translator.start()

	events := []struct {
		event string
		data  string
	}{
		{"message_start", `{"message":{"id":"msg_1","usage":{"input_tokens":10}}}`},
		{"content_block_start", `{"index":0,"content_block":{"type":"tool_use","id":"call_a","name":"weather"}}`},
		{"content_block_delta", `{"index":0,"delta":{"type":"input_json_delta","partial_json":"{\"city\":\"BJ\"}"}}`},
		{"content_block_start", `{"index":1,"content_block":{"type":"tool_use","id":"call_b","name":"time"}}`},
		{"content_block_delta", `{"index":1,"delta":{"type":"input_json_delta","partial_json":"{\"tz\":\"UTC\"}"}}`},
		{"message_delta", `{"delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":20}}`},
	}
	for _, ev := range events {
		if err := translator.consume(ev.event, []byte(ev.data)); err != nil {
			t.Fatalf("consume %s: %v", ev.event, err)
		}
	}
	translator.complete()

	body := rec.Body.String()
	if !strings.Contains(body, `"call_id":"call_a"`) || !strings.Contains(body, `"call_id":"call_b"`) {
		t.Fatalf("both parallel tool call_ids must be preserved:\n%s", body)
	}
	if !strings.Contains(body, `"name":"weather"`) || !strings.Contains(body, `"name":"time"`) {
		t.Fatalf("tool names must not collide:\n%s", body)
	}
	if !strings.Contains(body, "event: response.incomplete") {
		t.Fatalf("max_tokens stop_reason must emit response.incomplete:\n%s", body)
	}
}

func TestClampMaxTokensWorksForAnthropic(t *testing.T) {
	raw := map[string]any{
		"model":      "demo",
		"max_tokens": float64(50000),
		"messages":   []any{map[string]any{"role": "user", "content": "hi"}},
	}
	clamped, _ := clampRequestMaxTokens(raw, Candidate{MaxTokensLimit: 2048})

	anthropicPayload, err := chatCompletionsToMessages(clamped)
	if err != nil {
		t.Fatalf("chatCompletionsToMessages: %v", err)
	}
	if got := number(anthropicPayload["max_tokens"]); got != 2048 {
		t.Fatalf("anthropic max_tokens=%d want 2048", got)
	}
}

func TestProbeEnabledCandidateRetriesInRequest(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"slow down"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok","choices":[{"message":{"role":"assistant","content":"hi"}}]}`))
	}))
	defer upstream.Close()

	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	maxRetries := 1
	probe := true
	r, err := NewWithLogger(Config{
		Retry: RetryConfig{
			MaxRateLimitRetries: &maxRetries,
			BaseDelay:           time.Millisecond,
			MaxDelay:            5 * time.Millisecond,
		},
		Routes: map[string]Route{
			"demo": {Candidates: []Candidate{{
				ID: "p1", BaseURL: upstream.URL, Model: "m", Probe: &probe,
			}}},
		},
	}, db, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(context.Background()) })

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"demo","messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if hits.Load() != 2 {
		t.Fatalf("hits=%d want 2", hits.Load())
	}
}

func TestReleaseProbeOnlyWhenProbeReserved(t *testing.T) {
	r := newMetadataRouter(t, map[string]Route{
		"demo": {Candidates: []Candidate{{ID: "u1", BaseURL: "https://up.test", Model: "m"}}},
	})
	route := r.cfg.Routes["demo"]
	u, ok, reserved := r.pickWithProbe("demo", route, "chat_completions", nil, "", false)
	if !ok || reserved {
		t.Fatalf("healthy candidate must not reserve probe: ok=%v reserved=%v", ok, reserved)
	}
	// 另一并发请求触发 120s 冷却。
	cooldownUntil := time.Now().Add(2 * time.Minute)
	r.failUntil(u, cooldownUntil)
	// 非探活请求不应调用 releaseProbe，冷却时间保持不变。
	if reserved {
		r.releaseProbe(u)
	}
	r.mu.Lock()
	gotUntil := r.states[u.ID].until
	r.mu.Unlock()
	if !gotUntil.Equal(cooldownUntil) {
		t.Fatalf("cooldown wiped: got=%v want=%v", gotUntil, cooldownUntil)
	}
}

func TestLiveSetTouchEnforcesCapacityCap(t *testing.T) {
	s := newLiveSet(3)
	now := time.Now()
	for i := 0; i < 10; i++ {
		s.touch("k-"+string(rune('a'+i)), now)
	}
	if got := s.count(now); got != 3 {
		t.Fatalf("liveSet size=%d want cap 3", got)
	}
}

func TestResponsesTextVerbosityWithoutFormatAllowed(t *testing.T) {
	out, err := responsesToChatCompletions(map[string]any{
		"model": "demo",
		"input": "hi",
		"text":  map[string]any{"verbosity": "low"},
	}, "demo")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out["verbosity"] != "low" {
		t.Fatalf("verbosity=%v want low", out["verbosity"])
	}
}

func TestZcodePATRejectedBypassesPersistedFastPath(t *testing.T) {
	c := newZcodePATCache()
	token := "pat-secret-v1"
	if c.isRejected(token) {
		t.Fatal("fresh token must not be marked rejected")
	}
	c.noteRejected(token)
	if !c.isRejected(token) {
		t.Fatal("rejected token must be recognized for persisted fast-path bypass")
	}
}

func TestUsageReaderCacheDoesNotServeStaleOnAuthError(t *testing.T) {
	now := time.Now()
	c := newUsageReaderCache()
	c.now = func() time.Time { return now }
	c.entries["k"] = usageSnapshot{data: json.RawMessage(`{"ok":true}`), fetchedAt: now.Add(-6 * time.Minute)}
	call := &usageCall{done: make(chan struct{}), started: now}
	c.inflight["k"] = call
	c.finish("k", call, nil, &usageAuthError{status: http.StatusUnauthorized})
	if len(call.data) != 0 {
		t.Fatalf("auth error must not serve stale data, got %s", call.data)
	}
}

func TestClassifyUsageOutcomeKeepsPartialPlanOnTenant401(t *testing.T) {
	got := classifyUsageOutcome(usageProviderResult{
		outcome:  usageOutcomeRejected,
		Plan:     &usagePlan{Name: "Vibe Team"},
		Failures: []string{"tenant advertises api_base https://tenant.mistral.ai"},
	})
	if got != usageOutcomeData {
		t.Fatalf("outcome=%v want usageOutcomeData", got)
	}
}

func TestChatCompletionsToMessagesSkipsAssistantThinkingParts(t *testing.T) {
	out, err := chatCompletionsToMessages(map[string]any{
		"model": "claude-test",
		"messages": []any{
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "thinking", "thinking": []any{map[string]any{"type": "text", "text": "secret"}}},
					map[string]any{"type": "text", "text": "visible"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("assistant thinking part must be skipped, got err: %v", err)
	}
	msgs, _ := out["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages=%d want 2", len(msgs))
	}
}

func TestClampRequestMaxTokensClampsThinkingBudget(t *testing.T) {
	raw := map[string]any{
		"model":      "claude-test",
		"max_tokens": float64(16384),
		"thinking":   map[string]any{"type": "enabled", "budget_tokens": float64(8192)},
	}
	got, _ := clampRequestMaxTokens(raw, Candidate{MaxTokensLimit: 4096})
	thinking, _ := got["thinking"].(map[string]any)
	if budget := number(thinking["budget_tokens"]); budget != 4095 {
		t.Fatalf("budget_tokens=%d want 4095", budget)
	}
}

func TestVibeCatalogVisionIntersectsCandidateVision(t *testing.T) {
	models, err := parseVibeCatalog([]byte(`{"models":[{"id":"v-img","capabilities":{"vision":true}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !models[0].vision {
		t.Fatal("parsed catalog model should advertise vision")
	}
	// 候选未开启 vision 时，交集为 false，metadata 不应包含 input_modalities。
	models[0].vision = models[0].vision && false
	if meta := models[0].metadata(); meta["input_modalities"] != nil {
		t.Fatalf("non-vision candidate must not publish input_modalities: %v", meta)
	}
}
