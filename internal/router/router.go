package router

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	json "github.com/goccy/go-json"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const maxRequestBody = 16 << 20
const maxUpstreamResponseBody int64 = 64 << 20
const maxUpstreamErrorBody = 8 << 10
const maxUpstreamErrorMessage = 512

var errUpstreamResponseTooLarge = errors.New("upstream response exceeds size limit")

// ledgerWriteTimeout 限制单次同步账本写入的时长。客户端取消请求时请求 context 会被取消，
// 账本写入必须使用独立 context，否则取消会导致记录丢失并刷出无谓的 ledger_write_failed。
const ledgerWriteTimeout = 5 * time.Second
const maxRateLimitRetries = 5
const sessionAffinityHeader = "X-Session-Affinity"
const upstreamMaxIdleConns = 256
const upstreamMaxIdleConnsPerHost = 64
const defaultOpenCodeUserAgent = "opencode/1.18.30"

type Router struct {
	cfg               Config
	db                *Store
	client            *http.Client
	userAgent         string
	states            map[string]*state
	limiters          map[string]*candidateLimiter
	admission         *admissionController
	retryBudgets      map[string]*retryBudget
	mu                sync.Mutex
	next              map[string]int
	requests          *prometheus.CounterVec
	tokens            *prometheus.CounterVec
	failovers         *prometheus.CounterVec
	ttfb              *prometheus.HistogramVec
	queueWait         *prometheus.HistogramVec
	retryWaits        *prometheus.HistogramVec
	inflight          *prometheus.GaugeVec
	concurrency       *prometheus.GaugeVec
	admissionRejected *prometheus.CounterVec
	retryBudgetDenied *prometheus.CounterVec
	retryBudgetTokens *prometheus.GaugeVec
	probes            *prometheus.CounterVec
	usageFailures     *prometheus.CounterVec
	candidates        map[string]Candidate
	allCandidates     []Candidate
	proberCancel      context.CancelFunc
	proberDone        chan struct{}
	// credentialCheckCancel/credentialCheckDone 管理启动凭据体检的 goroutine。
	// 它同样要能在 Close 时停下：体检会读库、读凭据文件并可能触发登录，
	// 关停后继续跑会污染全局 token 缓存。
	credentialCheckCancel context.CancelFunc
	credentialCheckDone   chan struct{}
	// vibeMu 保护目录自动发现的结果；与 mu 分开，避免每请求路由解析与熔断状态抢同一把锁。
	vibeMu       sync.RWMutex
	vibeModels   []vibeModel
	vibeRoutes   map[string]vibeRouteEntry
	vibeCancel   context.CancelFunc
	vibeDone     chan struct{}
	registry     *prometheus.Registry
	logger       *zap.Logger
	retryBackoff func(int) time.Duration
	retryWait    func(context.Context, time.Duration) bool
	// zcodeLogin 是 ZCode 登录的后台任务快照，由 r.mu 保护；nil 表示从未触发。
	// 与 states（熔断）分开：后者按候选 id 存，这是一次性人工动作。
	zcodeLogin *zcodeLoginTask
	// zcodeCredentials 是凭据的数据库存储。登录完成后写库、后续请求读库，
	// 不再依赖只读的文件或 Secret 挂载。测试里可为 nil（退回文件源）。
	zcodeCredentials *zcodeCredentialStore
	// apiKeys 是页面创建的 API Key 存储与认证缓存。
	apiKeys *apiKeyStore
	// zcodeUsage 是 ZCode 用量查询的进程内缓存，懒初始化（见 zcode_usage.go），
	// 让测试可以直接构造 Router{}。
	zcodeUsage     *zcodeUsageCache
	zcodeUsageOnce sync.Once
	// zcodePAT 是 PAT 签发的进程内缓存，懒初始化（见 zcode_project_token.go）。
	zcodePAT     *zcodePATCache
	zcodePATOnce sync.Once
	// zcodeReset 是重置卡 status 的进程内缓存，懒初始化（见 zcode_reset.go）。
	zcodeReset     *zcodeResetStatusCache
	zcodeResetOnce sync.Once
	// live 是实时会话统计（进行中/存活会话/活跃调用方），懒初始化同上。
	live     *liveTracker
	liveOnce sync.Once
	// usageReader 是 /v1/usage 里 Mistral 账号段的进程内缓存，懒初始化同上。
	usageReader     *usageReaderCache
	usageReaderOnce sync.Once
}

// state 是单个上游的熔断状态。冷却期内不再向它发送新请求，
// 让 429 配额或短暂的服务故障有机会恢复。
type state struct {
	until         time.Time
	failures      int
	probeInflight bool
	lastProbeAt   time.Time
	lastProbeErr  string
}

// NewWithLogger 让命令入口注入生产日志器，而单元测试保持安静。
func NewWithLogger(cfg Config, db *sql.DB, logger *zap.Logger) (*Router, error) {
	if cfg.RequestTimeout == 0 {
		cfg.RequestTimeout = 90 * time.Second
	}
	if err := cfg.Retry.normalize(); err != nil {
		return nil, err
	}
	if err := cfg.Database.normalize(); err != nil {
		return nil, err
	}
	if err := cfg.Backpressure.normalize(); err != nil {
		return nil, err
	}
	if err := cfg.HealthCheck.normalize(); err != nil {
		return nil, err
	}
	if err := cfg.Usage.normalize(); err != nil {
		return nil, err
	}
	for routeName, route := range cfg.Routes {
		if err := route.RetryBudget.normalize(routeName); err != nil {
			return nil, err
		}
		cfg.Routes[routeName] = route
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	r := &Router{cfg: cfg, db: NewStoreWithConfig(db, cfg.Database), client: newUpstreamHTTPClient(), userAgent: cfg.UserAgent, states: map[string]*state{}, limiters: map[string]*candidateLimiter{}, admission: newAdmissionController(cfg.Backpressure), retryBudgets: map[string]*retryBudget{}, next: map[string]int{}, registry: prometheus.NewRegistry(), logger: logger, retryWait: waitForRetry, candidates: map[string]Candidate{}, zcodeCredentials: newZcodeCredentialStore(db), apiKeys: newAPIKeyStore(db)}
	r.db.logger = logger
	r.retryBackoff = func(retry int) time.Duration {
		return jitteredExponentialBackoff(retry, cfg.Retry.BaseDelay, cfg.Retry.MaxDelay)
	}
	configuredLimits := make(map[string]Candidate)
	for routeName, route := range cfg.Routes {
		if budget := newRetryBudget(route.RetryBudget); budget != nil {
			r.retryBudgets[routeName] = budget
			for _, candidate := range route.Candidates {
				if candidate.ExposeAs != "" {
					r.retryBudgets[candidate.ExposeAs] = newRetryBudget(route.RetryBudget)
				}
			}
		}
		for _, candidate := range route.Candidates {
			if err := candidate.validate(cfg.Retry); err != nil {
				return nil, fmt.Errorf("route %q candidate %q: %w", routeName, candidate.ID, err)
			}
			if configured, exists := configuredLimits[candidate.ID]; exists && (configured.MaxConcurrency != candidate.MaxConcurrency || configured.AdaptiveConcurrency != candidate.AdaptiveConcurrency || configured.MinConcurrency != candidate.MinConcurrency || configured.TargetTTFB != candidate.TargetTTFB) {
				return nil, fmt.Errorf("candidate %q has conflicting concurrency settings", candidate.ID)
			}
			configuredLimits[candidate.ID] = candidate
			r.candidates[candidate.ID] = candidate
			if candidate.MaxConcurrency == 0 {
				continue
			}
			if _, exists := r.limiters[candidate.ID]; exists {
				continue
			}
			r.limiters[candidate.ID] = newCandidateLimiter(candidate)
		}
	}
	r.allCandidates = make([]Candidate, 0, len(r.candidates))
	for _, c := range r.candidates {
		r.allCandidates = append(r.allCandidates, c)
	}
	r.probes = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "nanorouter_probes_total", Help: "Background health probe attempts"}, []string{"upstream", "outcome"})
	r.usageFailures = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "nanorouter_usage_upstream_errors_total", Help: "Account usage reads that failed upstream, by provider"}, []string{"provider"})
	r.requests = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "nanorouter_requests_total", Help: "Upstream attempts"}, []string{"route", "upstream", "endpoint", "status"})
	r.tokens = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "nanorouter_tokens_total", Help: "Reported tokens"}, []string{"route", "upstream", "type"})
	r.failovers = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "nanorouter_failovers_total", Help: "Retries sent to another upstream"}, []string{"route", "reason"})
	r.ttfb = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "nanorouter_upstream_ttfb_seconds", Help: "Time from upstream attempt start until response headers or transport error", Buckets: prometheus.DefBuckets}, []string{"route", "upstream", "endpoint"})
	r.queueWait = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "nanorouter_upstream_queue_seconds", Help: "Time waiting for a candidate concurrency slot", Buckets: []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}}, []string{"route", "upstream", "endpoint", "outcome"})
	r.retryWaits = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "nanorouter_retry_delay_seconds", Help: "Actual delay scheduled before an internal retry", Buckets: []float64{0, 0.1, 0.25, 0.5, 1, 2, 4, 8, 16, 30, 60}}, []string{"route", "endpoint", "reason"})
	r.inflight = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "nanorouter_upstream_inflight", Help: "Requests currently occupying an upstream concurrency slot"}, []string{"route", "upstream", "endpoint"})
	r.concurrency = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "nanorouter_upstream_concurrency_limit", Help: "Current fixed or adaptive concurrency limit"}, []string{"upstream"})
	r.admissionRejected = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "nanorouter_backpressure_rejected_total", Help: "Requests rejected by global admission control"}, []string{"reason"})
	r.retryBudgetDenied = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "nanorouter_retry_budget_denied_total", Help: "Additional upstream attempts denied by the route retry budget"}, []string{"route"})
	r.retryBudgetTokens = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "nanorouter_retry_budget_tokens", Help: "Currently available route retry tokens"}, []string{"route"})
	ledgerDropped := prometheus.NewCounterFunc(prometheus.CounterOpts{Name: "nanorouter_ledger_dropped_total", Help: "Ledger records dropped because the async queue was full or closed"}, func() float64 { return float64(r.db.Dropped()) })
	ledgerErrors := prometheus.NewCounterFunc(prometheus.CounterOpts{Name: "nanorouter_ledger_write_errors_total", Help: "Ledger records affected by database write failures"}, func() float64 { return float64(r.db.WriteErrors()) })
	for id, limiter := range r.limiters {
		r.concurrency.WithLabelValues(id).Set(float64(limiter.currentLimit()))
	}
	for routeName, budget := range r.retryBudgets {
		r.retryBudgetTokens.WithLabelValues(routeName).Set(budget.available())
	}
	collectors := []prometheus.Collector{r.requests, r.tokens, r.failovers, r.ttfb, r.queueWait, r.retryWaits, r.inflight, r.concurrency, r.admissionRejected, r.retryBudgetDenied, r.retryBudgetTokens, r.probes, r.usageFailures, ledgerDropped, ledgerErrors}
	if r.admission != nil {
		collectors = append(collectors,
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "nanorouter_backpressure_inflight", Help: "Requests admitted by global backpressure control"}, func() float64 { return float64(r.admission.inflight.Load()) }),
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "nanorouter_backpressure_queued", Help: "Requests waiting for global admission"}, func() float64 { return float64(r.admission.queued.Load()) }),
		)
	}
	r.registry.MustRegister(collectors...)
	if r.hasProbeCandidates() {
		ctx, cancel := context.WithCancel(context.Background())
		r.proberCancel = cancel
		r.proberDone = make(chan struct{})
		go r.runProber(ctx)
	}
	if r.hasVibeCatalogCandidates() {
		ctx, cancel := context.WithCancel(context.Background())
		r.vibeCancel = cancel
		r.vibeDone = make(chan struct{})
		go r.runVibeCatalog(ctx)
	}
	if r.hasZcodeTokenFileCandidate() {
		ctx, cancel := context.WithCancel(context.Background())
		r.credentialCheckCancel = cancel
		r.credentialCheckDone = make(chan struct{})
		go r.runZcodeCredentialCheck(ctx)
	}
	return r, nil
}
func (r *Router) Handler() http.Handler {
	mux := chi.NewRouter()
	mux.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.Handle("/metrics", promhttp.HandlerFor(r.registry, promhttp.HandlerOpts{}))
	if r.cfg.Profiling.Enabled {
		mountPprof(mux)
	}
	mux.Get("/v1/models", r.models)
	mux.Post("/v1/chat/completions", r.proxy("chat_completions"))
	mux.Post("/v1/responses", r.proxy("responses"))
	// Anthropic Messages 形状的生成端点：服务 anthropic 候选（透传），
	// 也让 Anthropic 协议客户端（Claude Code、dsh 等）直接接入网关。
	mux.Post("/v1/messages", r.proxy("messages"))
	mux.Post("/messages", r.proxy("messages"))

	// 兼容端点路径：允许无 /v1 前缀调用
	mux.Get("/models", r.models)
	mux.Post("/chat/completions", r.proxy("chat_completions"))
	mux.Post("/responses", r.proxy("responses"))

	// 内置统计页与其数据端点：同一 auth 中间件，浏览器经 Basic 回退登录。
	mux.Get("/stats", r.statsPage)
	mux.Get("/v1/stats/summary", r.statsSummary)
	// ZCode Coding Plan 用量（glm-usage 内嵌）：数据面在 statsAuthPaths 里，
	// 浏览器同样走 Basic 回退。
	mux.Get("/v1/zcode/usage", r.zcodeUsageHandler)
	// 重置卡：status 只读；use 是破坏性核销，默认关闭（zcode_reset.allow_use），
	// 且只由显式 POST 触发，请求主链路不会自动调用。
	mux.Get("/v1/zcode/reset/status", r.zcodeResetStatusHandler)
	mux.Post("/v1/zcode/reset/use", r.zcodeResetUseHandler)

	// API Key 管理：列表/创建/吊销。启用 api_keys.enabled 后，业务 Key
	// 只放行生成端点；管理端点只认根 auth_env Key 或 manage_public 的
	// 反代 SSO。
	mux.Get("/v1/api-keys", r.listAPIKeys)
	mux.Post("/v1/api-keys", r.createAPIKey)
	mux.Delete("/v1/api-keys/{id}", r.revokeAPIKey)

	// zhipu-aicoding 专属端点路径：允许将客户端 Base URL 直接配置为 /zhipu-aicoding 或 /zhipuaicoding
	mountZhipu := func(sub chi.Router) {
		sub.Get("/models", r.models)
		sub.Get("/v1/models", r.models)
		sub.Post("/chat/completions", r.proxy("chat_completions", "zhipu-aicoding", "zhipuaicoding"))
		sub.Post("/v1/chat/completions", r.proxy("chat_completions", "zhipu-aicoding", "zhipuaicoding"))
		sub.Post("/responses", r.proxy("responses", "zhipu-aicoding", "zhipuaicoding"))
		sub.Post("/v1/responses", r.proxy("responses", "zhipu-aicoding", "zhipuaicoding"))
	}
	mux.Route("/zhipu-aicoding", mountZhipu)
	mux.Route("/zhipuaicoding", mountZhipu)

	// ZCode 登录：POST 发起并返回授权链接，GET 查进度。二者都在 auth
	// 之内（不加进 statsAuthPaths），故只有 Bearer 能过——这是能让网关
	// 以自身身份登录第三方账号的特权端点，不接受浏览器的 Basic 回退。
	mux.Post("/zcode/login", r.startZcodeLogin)
	mux.Get("/zcode/login", r.zcodeLoginStatus)
	// 账号额度聚合：把 zcode 用量与 Mistral 账号面归一成一张卡，供下游
	// 插件直接画计量条。与 /v1/zcode/usage 并存（后者保留上游原样形状）。
	mux.Get("/v1/usage", r.usageHandler)
	return r.auth(mux)
}

func mountPprof(mux *chi.Mux) {
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	for _, name := range []string{"allocs", "block", "goroutine", "heap", "mutex", "threadcreate"} {
		mux.Handle("/debug/pprof/"+name, pprof.Handler(name))
	}
}

func (r *Router) Close(ctx context.Context) error {
	if r.proberCancel != nil {
		r.proberCancel()
		select {
		case <-r.proberDone:
		case <-ctx.Done():
		}
	}
	if r.vibeCancel != nil {
		r.vibeCancel()
		select {
		case <-r.vibeDone:
		case <-ctx.Done():
		}
	}
	if r.credentialCheckCancel != nil {
		r.credentialCheckCancel()
		select {
		case <-r.credentialCheckDone:
		case <-ctx.Done():
		}
	}
	return r.db.Close(ctx)
}

type authRole int

const (
	authRoleNone authRole = iota
	authRoleRoot
	authRoleManaged
	// authRoleEdge 表示边缘反代已认证（proxy_auth.header 命中）。它只
	// 放行浏览器面（isBrowserPath），权限低于业务 Key：生成、核销、metrics
	// 与 API Key 管理写操作均不适用。
	authRoleEdge
)

type authRoleContextKey struct{}

func authRoleFromContext(ctx context.Context) authRole {
	role, _ := ctx.Value(authRoleContextKey{}).(authRole)
	return role
}

// isAPIKeyAdminPath 匹配 API Key 管理端点（列表/创建/吊销）。
func isAPIKeyAdminPath(path string) bool {
	return path == "/v1/api-keys" || strings.HasPrefix(path, "/v1/api-keys/")
}

// isBrowserPath 是统计页会触达的浏览器面路径：SSO 用户经由边缘身份头放行
// 的范围。与 Basic 回退白名单一致（两者都只为同一个页面服务），生成端点
// 与核销 POST 始终不在其中。
func isBrowserPath(path string) bool {
	if path == "/stats" || path == "/v1/stats/summary" || path == "/v1/zcode/usage" || path == "/v1/usage" {
		return true
	}
	if path == "/v1/zcode/reset/status" {
		return true
	}
	return isAPIKeyAdminPath(path)
}

// isGenerationPath 是业务 Key 的唯一放行面。models 是客户端常用的只读
// 发现端点，和生成端点一起放行；统计、用量、重置卡、管理端点都在拒绝面。
func isGenerationPath(path string) bool {
	switch path {
	case "/v1/chat/completions", "/chat/completions",
		"/v1/responses", "/responses",
		"/v1/messages", "/messages",
		"/v1/models", "/models":
		return true
	}
	return strings.HasPrefix(path, "/zhipu-aicoding/") || strings.HasPrefix(path, "/zhipuaicoding/")
}

// isBasicAuthPath 是浏览器可以走 Basic 回退的路径。生成端点不接受 Basic，
// 保持原有认证面。
func isBasicAuthPath(path string) bool {
	switch path {
	case "/stats", "/v1/stats/summary", "/v1/zcode/usage", "/v1/usage",
		"/v1/zcode/reset/status", "/v1/zcode/reset/use":
		return true
	}
	return isAPIKeyAdminPath(path)
}

func (r *Router) auth(next http.Handler) http.Handler {
	envKey := os.Getenv(r.cfg.AuthEnv)
	// 既没有根 Key 也没有启用业务 Key：保持旧行为（完全开放）。启用
	// api_keys.enabled 后即使没有 auth_env，也必须检查数据库里的业务 Key。
	if envKey == "" && !r.cfg.APIKeys.Enabled {
		return next
	}
	// statsAuthPaths 同时是 stats_public 的豁免名单；重置卡端点不在此列——
	// 统计面公开不等于允许匿名花卡，两者由独立开关控制。
	statsAuthPaths := map[string]bool{"/stats": true, "/v1/stats/summary": true, "/v1/zcode/usage": true, "/v1/usage": true}
	// resetAuthPaths 只由 zcode_reset.public 豁免。开启时访问控制完全交给
	// 反代（如 Traefik + Authelia）；部署方必须强制这些路径经过边缘鉴权，
	// 且不能让「携带认证头即绕过反代」的规则覆盖它们，否则等于公开核销。
	resetAuthPaths := map[string]bool{"/v1/zcode/reset/status": true, "/v1/zcode/reset/use": true}
	// keyMatches 常量时间比较：逐字节短路的不等比较存在计时侧信道，
	// 网关又是长期暴露的服务，不值得省这个包。
	keyMatches := func(presented string) bool {
		if envKey == "" {
			return false
		}
		return subtle.ConstantTimeCompare([]byte(presented), []byte(envKey)) == 1
	}
	authenticate := func(ctx context.Context, presented string) (authRole, bool) {
		presented = strings.TrimSpace(presented)
		if presented == "" {
			return authRoleNone, false
		}
		if keyMatches(presented) {
			return authRoleRoot, true
		}
		if r.cfg.APIKeys.Enabled && r.apiKeys != nil {
			ok, err := r.apiKeys.authenticate(ctx, presented)
			if err != nil {
				r.logger.Warn(r.logMessage("api_key_auth_failed"),
					eventFields("api_key_auth_failed", zap.String("reason", err.Error()))...)
				return authRoleNone, false
			}
			if ok {
				return authRoleManaged, true
			}
		}
		return authRoleNone, false
	}
	return http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		// /healthz 恒为免鉴权：只回 200 无业务数据，k8s 存活/就绪探针无头可带，
		// auth_env 一配探针即 401 把自己杀死。/metrics 不豁免（含调用量）。
		path := q.URL.Path
		if path == "/healthz" {
			next.ServeHTTP(w, q)
			return
		}
		if r.cfg.StatsPublic && statsAuthPaths[path] {
			next.ServeHTTP(w, q)
			return
		}
		// proxy_auth.header 命中：边缘反代已认证的 SSO 用户，放行浏览器
		// 面其余路径（统计三路径之外的 reset 查询与 Key 管理页）。生成与
		// 核销端点不在放行面内。携带 Authorization/x-api-key 的请求不受此
		// 豁免：若反代存在「带认证头即绕过 SSO」的路径规则，伪造的身份头
		// 会随这类请求直达网关，此时一律按普通 key 认证，不信任身份头。
		if r.cfg.ProxyAuth.Header != "" && isBrowserPath(path) &&
			q.Header.Get("Authorization") == "" && q.Header.Get("X-Api-Key") == "" {
			if q.Header.Get(r.cfg.ProxyAuth.Header) != "" {
				q = q.WithContext(context.WithValue(q.Context(), authRoleContextKey{}, authRoleEdge))
				next.ServeHTTP(w, q)
				return
			}
		}
		if r.cfg.ZcodeReset.Public && resetAuthPaths[path] {
			next.ServeHTTP(w, q)
			return
		}
		// 管理端点只由 manage_public 豁免；业务 Key 不能管理 Key。
		if r.cfg.APIKeys.Enabled && r.cfg.APIKeys.ManagePublic && isAPIKeyAdminPath(path) {
			next.ServeHTTP(w, q)
			return
		}
		// 启用业务 Key 但没有根 Key、也没有 manage_public 时，管理端点
		// 没有任何可用的管理员凭据；直接给出配置级错误，而不是让浏览器
		// 反复收到 401。
		if isAPIKeyAdminPath(path) && r.cfg.APIKeys.Enabled && !r.cfg.APIKeys.ManagePublic && envKey == "" {
			writeJSONError(w, http.StatusServiceUnavailable,
				"管理 API Key 需要配置 auth_env，或设置 api_keys.manage_public 由反代鉴权",
				"api_keys_admin_unavailable")
			return
		}
		// 两种传参并存：OpenAI 系客户端惯用 Bearer，Anthropic 系惯用
		// x-api-key——同一把 key 两种头都认，客户端不用为网关改认证方式。
		var role authRole
		authorized := false
		if authHeader := q.Header.Get("Authorization"); strings.HasPrefix(authHeader, "Bearer ") {
			role, authorized = authenticate(q.Context(), strings.TrimPrefix(authHeader, "Bearer "))
		}
		if !authorized {
			role, authorized = authenticate(q.Context(), q.Header.Get("X-Api-Key"))
		}
		if !authorized && isBasicAuthPath(path) {
			// key 填在密码位或用户名位（浏览器登录框首格）都接受。
			if user, pass, ok := q.BasicAuth(); ok {
				if role, authorized = authenticate(q.Context(), pass); !authorized {
					role, authorized = authenticate(q.Context(), user)
				}
			}
		}
		if !authorized {
			if isBasicAuthPath(path) {
				w.Header().Set("WWW-Authenticate", `Basic realm="nanorouter", charset="UTF-8"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			// 按请求路径选错误方言：Messages 端点的客户端期望 Anthropic 信封。
			if strings.HasSuffix(path, "/messages") {
				writeAnthropicAPIError(w, 401, "unauthorized", "authentication_error")
			} else {
				http.Error(w, `{"error":{"message":"unauthorized"}}`, http.StatusUnauthorized)
			}
			return
		}
		// 管理端点先判：业务 Key 管理 Key 给出明确的管理错误码，而不是
		// 泛化的 scope 错误。
		if isAPIKeyAdminPath(path) && role != authRoleRoot {
			writeJSONError(w, http.StatusForbidden, "只有根 auth_env Key 可以管理 API Key", "api_keys_admin_required")
			return
		}
		// root_admin_only：根 Key 只用于管理端点，调生成/统计等业务面一律
		// 403，管理凭据与调用凭据彻底分开。
		if role == authRoleRoot && r.cfg.APIKeys.RootAdminOnly && !isAPIKeyAdminPath(path) {
			writeJSONError(w, http.StatusForbidden, "此 Key 仅用于管理，不能调用生成端点", "root_key_admin_only")
			return
		}
		// 业务 Key 只放行生成面；统计/用量/重置卡/metrics 一律 403。
		if role == authRoleManaged && !isGenerationPath(path) {
			writeJSONError(w, http.StatusForbidden, "该 API Key 仅允许调用生成端点", "api_key_scope_forbidden")
			return
		}
		next.ServeHTTP(w, q.WithContext(context.WithValue(q.Context(), authRoleContextKey{}, role)))
	})
}

// zcodeLoginStartTimeout 是 POST 等待授权链接的上限。链路要先打网关的
// init 端点才拿到链接，那一跳本身可能几百毫秒；给 15 秒是为了在网关慢
// 时不至于把一次成功的发起误报成失败，而 init 真失败时早该返回错误了。
const zcodeLoginStartTimeout = 15 * time.Second

// startZcodeLogin 发起一次设备码登录并返回授权链接。真正的轮询在后台
// 跑：浏览器里点确认可能过去几分钟，HTTP 请求不该吊在那里。
//
// 只发起不代劳：凭据由操作者自己在官方页面授权，网关只做发起与落盘。
func (r *Router) startZcodeLogin(w http.ResponseWriter, q *http.Request) {
	channel, ok := normalizeZcodeChannel(q.URL.Query().Get("channel"))
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]any{
				"message": fmt.Sprintf("channel must be %q or %q", ZcodeChannelBigmodel, ZcodeChannelZai),
				"type":    "invalid_request_error",
			},
		})
		return
	}
	if !r.beginZcodeLogin(channel, time.Now()) {
		// 已有任务在跑。回当前快照而不是新起一条：两次设备码登录会互相
		// 覆盖凭据文件，且操作者只会拿到后一个链接。
		writeJSON(w, http.StatusConflict, r.zcodeLoginSnapshot())
		return
	}

	// 登录链需要 ctx：请求返回后 ctx 会被取消，故用进程生命周期的 context，
	// 让后台轮询活到它自己结束（设备码过期或成功）。
	ctx, cancel := context.WithCancel(context.Background())
	linkReady := make(chan struct{})
	var once sync.Once
	notify := func(phase zcodeLoginPhase, link string, expiresAt time.Time) {
		r.updateZcodeLogin(func(t *zcodeLoginTask) {
			t.Phase = phase
			if link != "" {
				t.AuthURL = link
				t.ExpiresAt = expiresAt
			}
		})
		once.Do(func() { close(linkReady) })
	}

	go func() {
		defer cancel()
		// 登录链的全部输出接进日志：授权链接、各阶段提示、落盘路径都在
		// 这里，操作者既看响应也看日志。
		// 凭据写库而非文件：容器内文件与 Secret 挂载卷都是只读的，程序没有
		// 写权限。TokenStorePath 留空，storeZcodeToken 走 Store 分支。
		storePath, err := RunZcodeLogin(ctx, ZcodeLoginOptions{
			GatewayOrigin: zcodeGatewayOrigin(),
			Channel:       channel,
			Output:        zapWriter{router: r},
			OnProgress:    notify,
			Store:         r.zcodeCredentials,
		})
		// 链接始终要放行等待者：init 失败时 RunZcodeLogin 会直接返回，
		// 没人调 notify，不放行就会白等到超时。
		once.Do(func() { close(linkReady) })
		if err != nil {
			r.finishZcodeLogin(zcodeLoginFailed, err, "")
			r.logger.Warn(r.logMessage("zcode_login_failed"), eventFields("zcode_login_failed", zap.String("channel", channel), zap.String("reason", err.Error()))...)
			return
		}
		r.finishZcodeLogin(zcodeLoginSucceeded, nil, storePath)
		r.logger.Info(r.logMessage("zcode_login_succeeded"), eventFields("zcode_login_succeeded", zap.String("channel", channel), zap.String("store_path", storePath))...)
	}()

	select {
	case <-linkReady:
	case <-time.After(zcodeLoginStartTimeout):
		// 拿不到链接就让调用方去看状态端点，而不是在这里干等。
	case <-q.Context().Done():
		// 客户端先走了：登录链继续跑（凭据照样能落盘），只是没人接链接。
		return
	}

	snapshot := r.zcodeLoginSnapshot()
	status := http.StatusAccepted
	if snapshot.Phase == zcodeLoginFailed {
		// 链路在拿到链接前就断了（init 不通、设备码不可读），这次请求
		// 确实失败了，用 502 如实反映。
		status = http.StatusBadGateway
	}
	writeJSON(w, status, snapshot)
}

// zcodeLoginStatus 返回登录进度。操作者点完授权后轮询这个端点，
// 直到 phase 变成 succeeded 或 failed。
func (r *Router) zcodeLoginStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, r.zcodeLoginSnapshot())
}

// zapWriter 把登录链的行式输出逐行写进日志，并剥掉尾部换行。
type zapWriter struct {
	router *Router
}

func (z zapWriter) Write(p []byte) (int, error) {
	if line := strings.TrimSpace(string(p)); line != "" {
		z.router.logger.Info(z.router.logMessage("zcode_login_output"), zap.String("line", line))
	}
	return len(p), nil
}

// writeJSON 写一个 JSON 响应。登录端点的响应体都是我们自己构造的
// 小对象，不值得为它引入渲染错误方言。
func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (r *Router) models(w http.ResponseWriter, q *http.Request) {
	modelIDs := make([]string, 0, len(r.cfg.Routes))
	seen := make(map[string]bool, len(r.cfg.Routes))
	add := func(id string) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		modelIDs = append(modelIDs, id)
	}
	metadata := make(map[string]map[string]any)
	// 显示名按 id 收集：路由用 route.label，expose_as 用候选 label 再回退父路由
	// label，目录模型用目录自己的 label。下游选择器展示 name，model 字段仍传 id。
	names := make(map[string]string)
	setName := func(id, label string) {
		if label = strings.TrimSpace(label); label == "" {
			return
		}
		if _, ok := names[id]; !ok {
			names[id] = label
		}
	}
	for name, route := range r.cfg.Routes {
		if hasEnabledAggregateCandidate(route) {
			add(name)
			setName(name, route.Label)
			if meta := routeModelMetadata(route); len(meta) > 0 {
				metadata[name] = meta
			}
		}
		for _, candidate := range route.Candidates {
			if candidate.ExposeAs != "" && candidate.IsEnabled() {
				add(candidate.ExposeAs)
				// 候选标签优先，回退父路由标签：常见的 expose_as 配置是一条路由
				// 只放一个候选，此时 label 写在路由上最省事。
				if candidate.Label != "" {
					setName(candidate.ExposeAs, candidate.Label)
				} else {
					setName(candidate.ExposeAs, route.Label)
				}
				if _, ok := metadata[candidate.ExposeAs]; !ok {
					if meta := candidateModelMetadata(route, candidate); len(meta) > 0 {
						metadata[candidate.ExposeAs] = meta
					}
				}
			}
		}
	}
	// 目录模型只是补充：显式配置的同名条目已在上面占位，这里不覆盖其元数据。
	for _, model := range r.vibeModelsSnapshot() {
		add(model.id)
		setName(model.id, model.label)
		if _, ok := metadata[model.id]; !ok {
			if meta := model.metadata(); len(meta) > 0 {
				metadata[model.id] = meta
			}
		}
	}
	// 配置覆盖最后执行：目录与路由都只是默认值，model_labels 的键就是下游填进
	// model 的 id，因此它比任何来源都更清楚自己指的是哪一个。
	for id, label := range r.cfg.ModelLabels {
		if _, ok := seen[id]; !ok {
			continue
		}
		if label = strings.TrimSpace(label); label != "" {
			names[id] = label
		}
	}
	sort.Strings(modelIDs)
	data := make([]map[string]any, 0, len(modelIDs))
	created := time.Now().Unix()
	for _, id := range modelIDs {
		entry := map[string]any{"id": id, "object": "model", "created": created, "owned_by": "nanorouter"}
		if name, ok := names[id]; ok {
			entry["name"] = name
		}
		if meta, ok := metadata[id]; ok {
			entry["metadata"] = meta
		}
		data = append(data, entry)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}

// routeModelMetadata 汇总聚合路由可发布的参数：上下文窗口只承诺所有候选都能
// 满足的最小值，推理档位来自路由自身的 reasoning_levels，messages 声明原生
// Messages 协议是否覆盖整条路由，input_modalities 声明是否有候选能收图。
func routeModelMetadata(route Route) map[string]any {
	meta := make(map[string]any, 3)
	length := 0
	// messages 声明"该模型的 Messages 面与 Chat 面等价"：/v1/messages 的候选
	// 过滤会排除非 anthropic 上游，混合路由走原生协议就会丢掉 chat 候选的
	// 故障切换，所以只有全部聚合候选都是 anthropic 时才敢声明。下游只在声明
	// 为真时优先原生协议，否则留在 Chat 面保住完整切换能力。
	aggregate := 0
	allAnthropic := true
	anyVision := false
	for _, candidate := range route.Candidates {
		if !candidate.IsEnabled() || !candidate.IsAggregateEnabled() {
			continue
		}
		aggregate++
		if !candidate.Anthropic {
			allAnthropic = false
		}
		if candidate.Vision {
			anyVision = true
		}
		if candidate.ContextLength <= 0 {
			continue
		}
		if length == 0 || candidate.ContextLength < length {
			length = candidate.ContextLength
		}
	}
	if length > 0 {
		meta["context_length"] = length
	}
	if len(route.ReasoningLevels) > 0 {
		meta["supported_reasoning_levels"] = route.ReasoningLevels
	}
	if aggregate > 0 && allAnthropic {
		meta["messages"] = true
	}
	// input_modalities 只要路由里有一个能收图的候选就发布：发图请求在
	// candidateEligible 里被收缩到 vision 候选，所以不会落到收不了图的上游。
	// 与 messages 不同——Messages 面的收缩是协议本身决定的（非 anthropic
	// 候选无反向翻译层），这里由本网关自己保证。
	if aggregate > 0 && anyVision {
		meta["input_modalities"] = []string{"text", "image"}
	}
	return meta
}

func candidateModelMetadata(route Route, candidate Candidate) map[string]any {
	meta := make(map[string]any, 3)
	if candidate.ContextLength > 0 {
		meta["context_length"] = candidate.ContextLength
	}
	if len(route.ReasoningLevels) > 0 {
		meta["supported_reasoning_levels"] = route.ReasoningLevels
	}
	if candidate.Anthropic {
		meta["messages"] = true
	}
	if candidate.Vision {
		meta["input_modalities"] = []string{"text", "image"}
	}
	return meta
}
func (r *Router) proxy(endpoint string, defaultRoutes ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, q *http.Request) {
		startedAt := time.Now()
		requestID := requestID(q)
		w.Header().Set("X-Request-ID", requestID)
		// 实时统计：从进入代理到响应结束计为"进行中"（含准入排队）。
		live := r.liveTracker()
		live.enter()
		defer live.leave()
		ctx, cancelRequest := context.WithTimeout(q.Context(), r.cfg.RequestTimeout)
		defer cancelRequest()
		if r.admission != nil {
			releaseAdmission, outcome := r.admission.acquire(ctx)
			if outcome != admissionAcquired {
				if outcome == admissionCanceled && q.Context().Err() != nil {
					return
				}
				status := http.StatusTooManyRequests
				message := "gateway is at capacity"
				code := "gateway_overloaded"
				if outcome == admissionCanceled {
					status = http.StatusGatewayTimeout
					message = "request deadline exceeded while waiting for admission"
					code = "request_timeout"
				}
				if status == http.StatusTooManyRequests {
					w.Header().Set("Retry-After", "1")
				}
				r.admissionRejected.WithLabelValues(string(outcome)).Inc()
				writeAPIErrorDialect(w, status, message, code, endpoint)
				r.logRequestFailed(requestID, endpoint, "", false, status, 0, time.Since(startedAt), string(outcome))
				return
			}
			defer releaseAdmission()
		}
		if r.logger.Core().Enabled(zap.InfoLevel) {
			r.logger.Info(r.logMessage("request_started"), eventFields("request_started", requestStartLogFields(q, requestID, endpoint)...)...)
		}

		body, err := io.ReadAll(http.MaxBytesReader(w, q.Body, maxRequestBody))
		if err != nil {
			writeAPIErrorDialect(w, 400, "invalid request body", "invalid_request_body", endpoint)
			r.logRequestFailed(requestID, endpoint, "", false, http.StatusBadRequest, 0, time.Since(startedAt), "invalid_request_body")
			return
		}
		var payload map[string]any
		if json.Unmarshal(body, &payload) != nil {
			writeAPIErrorDialect(w, 400, "expected JSON body", "invalid_json", endpoint)
			r.logRequestFailed(requestID, endpoint, "", false, http.StatusBadRequest, 0, time.Since(startedAt), "invalid_json")
			return
		}
		meta := newRequestMeta(q, payload, r.cfg.TrustForwardedFor)
		routeName, _ := payload["model"].(string)
		route, ok := r.routeForModel(routeName)
		if !ok {
			for _, def := range defaultRoutes {
				if def == "" {
					continue
				}
				if defRoute, defOk := r.routeForModel(def); defOk {
					route = defRoute
					routeName = def
					ok = true
					break
				}
			}
		}
		if !ok {
			writeAPIErrorDialect(w, 400, "unknown model route", "unknown_model_route", endpoint)
			r.logRequestFailed(requestID, endpoint, routeName, false, http.StatusBadRequest, 0, time.Since(startedAt), "unknown_model_route")
			return
		}
		streamed, _ := payload["stream"].(bool)
		// 只判断一次：这个事实决定候选面，进循环后不再变化。
		// 只有路由里确实存在声明 vision 的候选时才按图收缩——没有任何声明
		// 时网关没有依据，必须保持原样转发，否则会静默改变既有部署的行为。
		requireVision := requestHasImages(payload) && routeHasVision(route)
		sessionAffinity := strings.TrimSpace(q.Header.Get(sessionAffinityHeader))
		if sessionAffinity == "" {
			sessionAffinity = strings.TrimSpace(q.Header.Get("X-Session-Id"))
		}
		// 会话键只参与去重计数，不落内存明文以外的任何地方。
		live.recordRequest(sessionAffinity, meta.ClientIP)
		budget := r.retryBudgets[routeName]
		if budget != nil {
			r.retryBudgetTokens.WithLabelValues(routeName).Set(budget.credit())
		}
		concurrencyLimited := false
		rateLimited := false
		retries := 0
		attempt := 0
		upstreamAttempts := 0
		attempted := make(map[string]bool, len(route.Candidates))
		var retryCounts map[string]int
		var pendingRetries map[string]pendingCandidateRetry
		// 只修改 model 字段，其他 OpenAI/Responses 字段透明保留，
		// 因而 tools、图片、response_format 等新字段不需要网关逐一适配。
		for {
			u, ok, reservedProbe := r.pickWithProbe(routeName, route, endpoint, attempted, sessionAffinity, requireVision)
			if !ok {
				if pending, retryable := earliestPendingRetry(pendingRetries); retryable {
					delay := time.Until(pending.At)
					if delay < 0 {
						delay = 0
					}
					retries++
					if r.logger.Core().Enabled(zap.WarnLevel) {
						retryFields := append(requestOutcomeLogFields(requestID, routeName, endpoint, streamed, attempt, time.Since(startedAt)),
							zap.Int("retry", retries),
							zap.Int("candidate_retry", pending.Number),
							zap.Int("max_retries", pending.Policy.MaxRetries),
							zap.Int("retry_delay_ms", int(delay.Milliseconds())),
							zap.String("retry_reason", http.StatusText(pending.Status)),
							zap.String("upstream", pending.Candidate.ID),
						)
						r.logger.Warn(r.logMessage("retry_scheduled"), eventFields("retry_scheduled", retryFields...)...)
					}
					r.retryWaits.WithLabelValues(routeName, endpoint, fmt.Sprint(pending.Status)).Observe(delay.Seconds())
					if !r.retryWait(ctx, delay) {
						if q.Context().Err() != nil {
							r.logRequestFailed(requestID, endpoint, routeName, streamed, 499, attempt, time.Since(startedAt), "client_canceled")
							return
						}
						writeAPIErrorDialect(w, http.StatusGatewayTimeout, "request deadline exceeded while waiting to retry", "upstream_retry_timeout", endpoint)
						r.logRequestFailed(requestID, endpoint, routeName, streamed, http.StatusGatewayTimeout, attempt, time.Since(startedAt), "retry_timeout")
						return
					}
					delete(attempted, pending.Candidate.ID)
					delete(pendingRetries, pending.Candidate.ID)
					if retryCounts == nil {
						retryCounts = make(map[string]int, 1)
					}
					retryCounts[pending.Candidate.ID] = pending.Number
					continue
				}
				if rateLimited {
					writeAPIErrorDialect(w, http.StatusTooManyRequests, "upstreams remained rate limited after retries", "upstream_rate_limited", endpoint)
					r.logRequestFailed(requestID, endpoint, routeName, streamed, http.StatusTooManyRequests, attempt, time.Since(startedAt), "upstream_rate_limited")
					return
				}
				if concurrencyLimited {
					writeAPIErrorDialect(w, http.StatusTooManyRequests, "all eligible upstreams are at their concurrency limit", "upstream_concurrency_limit", endpoint)
					r.logRequestFailed(requestID, endpoint, routeName, streamed, http.StatusTooManyRequests, attempt, time.Since(startedAt), "upstream_concurrency_limit")
					return
				}
				writeAPIErrorDialect(w, http.StatusServiceUnavailable, "all configured upstreams are unavailable", "upstream_error", endpoint)
				r.logRequestFailed(requestID, endpoint, routeName, streamed, http.StatusServiceUnavailable, attempt, time.Since(startedAt), "upstreams_unavailable")
				return
			}
			// 同一请求中失败或拥塞的候选不再重复尝试，避免权重导致的原地重试。
			attempted[u.ID] = true
			var prepared preparedAttempt
			prepErr := r.prepareAttempt(ctx, payload, u, endpoint, requestID, routeName, sessionAffinity, &prepared)
			if prepErr != nil {
				if reservedProbe {
					r.releaseProbe(u)
				}
				writeAPIErrorDialect(w, http.StatusBadRequest, prepErr.message, prepErr.code, endpoint)
				r.logRequestFailed(requestID, endpoint, routeName, streamed, http.StatusBadRequest, attempt, time.Since(startedAt), prepErr.code)
				return
			}
			p := prepared.payload
			encoded := prepared.encoded
			upstreamEndpoint := prepared.upstreamEndpoint
			adaptedResponses := prepared.adaptedResponses
			mistralCompat := prepared.mistralCompat
			streamUsage := prepared.streamUsage
			credential := prepared.credential
			queueStart := time.Now()
			release, acquired := r.acquire(ctx, u)
			if !acquired {
				if reservedProbe {
					r.releaseProbe(u)
				}
				concurrencyLimited = true
				queueLatency := int(time.Since(queueStart).Milliseconds())
				r.queueWait.WithLabelValues(routeName, u.ID, endpoint, "timeout").Observe(time.Since(queueStart).Seconds())
				r.record(requestID, routeName, u, endpoint, http.StatusTooManyRequests, queueLatency, streamed, attempt, Usage{Source: "unavailable"}, "concurrency", meta)
				r.failovers.WithLabelValues(routeName, "concurrency_limit").Inc()
				if r.logger.Core().Enabled(zap.WarnLevel) {
					r.logger.Warn(r.logMessage("upstream_attempt_finished"), eventFields("upstream_attempt_finished", append(failureLogFields(requestID, routeName, u, endpoint, attempt, queueLatency, streamed, http.StatusTooManyRequests, "concurrency_limit", true), zap.String("attempt_phase", "queue"))...)...)
				}
				attempt++
				continue
			}
			queueDuration := time.Since(queueStart)
			r.queueWait.WithLabelValues(routeName, u.ID, endpoint, "acquired").Observe(queueDuration.Seconds())
			inflight := r.inflight.WithLabelValues(routeName, u.ID, endpoint)
			inflight.Inc()
			releaseSlot := release
			release = func() {
				releaseSlot()
				inflight.Dec()
			}
			if upstreamAttempts > 0 && budget != nil {
				allowed, tokens := budget.consume()
				r.retryBudgetTokens.WithLabelValues(routeName).Set(tokens)
				if !allowed {
					release()
					if reservedProbe {
						r.releaseProbe(u)
					}
					r.retryBudgetDenied.WithLabelValues(routeName).Inc()
					writeAPIErrorDialect(w, http.StatusTooManyRequests, "route retry budget exhausted", "retry_budget_exhausted", endpoint)
					r.logRequestFailed(requestID, endpoint, routeName, streamed, http.StatusTooManyRequests, attempt, time.Since(startedAt), "retry_budget_exhausted")
					return
				}
			}
			start := time.Now()
			if r.logger.Core().Enabled(zap.InfoLevel) {
				r.logger.Info(r.logMessage("upstream_attempt_started"), eventFields("upstream_attempt_started", append(requestLogFields(requestID, routeName, u, endpoint, attempt, 0, streamed, 0), zap.Int("retry", retries))...)...)
			}
			attemptCtx, cancelAttempt := candidateAttemptContext(ctx, u.AttemptTimeout)
			upstreamAttempts++
			resp, err := r.do(attemptCtx, u, upstreamEndpoint, streamed, encoded, p, q, credential)
			ttfbDuration := time.Since(start)
			latency := int(ttfbDuration.Milliseconds())
			r.ttfb.WithLabelValues(routeName, u.ID, endpoint).Observe(ttfbDuration.Seconds())
			attemptState := proxyAttempt{
				request: q, ctx: ctx, attemptCtx: attemptCtx,
				cancelAttempt: cancelAttempt, release: release,
				requestID: requestID, routeName: routeName, endpoint: endpoint,
				u: u, attempt: attempt, streamed: streamed,
				adaptedResponses: adaptedResponses, upstreamEndpoint: upstreamEndpoint,
				mistralCompat: mistralCompat, streamUsage: streamUsage,
				reservedProbe: reservedProbe,
				credential:    credential, latency: latency,
				start: start, startedAt: startedAt, meta: meta,
			}
			if err != nil {
				if r.handleAttemptError(w, err, attemptState, ttfbDuration, queueDuration) {
					attempt++
					continue
				}
				return
			}
			r.observeConcurrency(u, resp.StatusCode, ttfbDuration, queueDuration > time.Millisecond)
			// 收到上游响应头后立即记录下游请求到上游返回的完整等待时间，
			// 包含请求解析、选路、排队及此前的回退耗时。
			if r.logger.Core().Enabled(zap.InfoLevel) {
				responseFields := requestLogFields(requestID, routeName, u, endpoint, attempt, latency, streamed, resp.StatusCode)
				responseFields = append(responseFields, zap.Int("request_to_upstream_response_ms", int(time.Since(startedAt).Milliseconds())))
				r.logger.Info(r.logMessage("upstream_response_received"), eventFields("upstream_response_received", responseFields...)...)
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				result := r.handleUpstreamFailure(w, resp, attemptState, retryCounts)
				rateLimited = rateLimited || result.rateLimited
				if result.pending != nil {
					if pendingRetries == nil {
						pendingRetries = make(map[string]pendingCandidateRetry, 1)
					}
					pendingRetries[u.ID] = *result.pending
					// 若本次持有半开探活租约（10~15s），先释放租约再写入更短的重试退避时间，
					// 避免探活租约把请求内重试卡死。
					if reservedProbe {
						r.releaseProbe(u)
					}
					// 请求内退避只延后下次选中时间，不递增 failures，避免开启探活的候选被直接锁死。
					r.retryUntil(u, result.pending.At)
				}
				if result.handled {
					return
				}
				attempt++
				continue
			}
			if streamed {
				w.Header().Set("X-Nanorouter-Route", routeName)
				w.Header().Set("X-Nanorouter-Upstream", u.ID)
				w.Header().Set("X-Nanorouter-Attempts", fmt.Sprint(attempt+1))
				r.handleStreamingResponse(w, resp, attemptState)
			} else if r.handleNonStreamingResponse(w, resp, attemptState) {
				attempt++
				continue
			}
			return
		}
	}
}

type preparedAttempt struct {
	payload          map[string]any
	encoded          []byte
	upstreamEndpoint string
	adaptedResponses bool
	// mistralCompat 表示本次上游响应需要 Mistral→OpenAI 规整；
	// 经 Anthropic 翻译的候选由其适配器负责，不叠加。
	mistralCompat bool
	// streamUsage 记录下游是否请求了 stream_options.include_usage，
	// 决定流式适配器是否补发 choices:[] usage 尾帧。
	streamUsage bool
	credential  string
}

type proxyRequestError struct {
	code    string
	message string
}

// prepareAttempt 按候选协议生成上游请求体；返回的错误由调用方统一写回。
func (r *Router) prepareAttempt(ctx context.Context, payload map[string]any, u Candidate, endpoint, requestID, routeName, sessionAffinity string, prepared *preparedAttempt) *proxyRequestError {
	prepared.payload = payload
	prepared.upstreamEndpoint = endpoint
	switch {
	case endpoint == "responses" && u.ResponsesViaChatCompletions:
		adapted, err := responsesToChatCompletions(payload, u.ChatMaxTokensField)
		if err != nil {
			return &proxyRequestError{code: "unsupported_response_feature", message: err.Error()}
		}
		prepared.payload, prepared.upstreamEndpoint, prepared.adaptedResponses = adapted, "chat_completions", true
	case endpoint == "responses" && u.Anthropic:
		// Responses → Chat → Messages 链式降级：请求侧两跳，
		// 响应侧按反向链路折返，复用两条各自已测的转换。
		adapted, err := responsesToChatCompletions(payload, "")
		if err != nil {
			return &proxyRequestError{code: "unsupported_response_feature", message: err.Error()}
		}
		prepared.payload, prepared.upstreamEndpoint, prepared.adaptedResponses = adapted, "chat_completions", true
	}
	var dropped []string
	prepared.payload, dropped = sanitizeRequest(prepared.payload, u)
	if len(dropped) > 0 && r.logger.Core().Enabled(zap.DebugLevel) {
		r.logger.Debug(r.logMessage("request_sanitized"), eventFields("request_sanitized", zap.String("request_id", requestID), zap.String("route", routeName), zap.String("upstream", u.ID), zap.Strings("removed_fields", dropped))...)
	}
	var clamped []string
	prepared.payload, clamped = clampRequestMaxTokens(prepared.payload, u)
	if len(clamped) > 0 && r.logger.Core().Enabled(zap.DebugLevel) {
		r.logger.Debug(r.logMessage("request_tokens_clamped"), eventFields("request_tokens_clamped", zap.String("request_id", requestID), zap.String("route", routeName), zap.String("upstream", u.ID), zap.Strings("fields", clamped), zap.Int("max_tokens_limit", u.MaxTokensLimit))...)
	}
	if u.Anthropic && prepared.upstreamEndpoint == "chat_completions" {
		adapted, err := chatCompletionsToMessages(prepared.payload)
		if err != nil {
			return &proxyRequestError{code: "unsupported_openai_feature", message: err.Error()}
		}
		prepared.payload, prepared.upstreamEndpoint = adapted, "messages"
	}
	// 解析一次凭据仅供日志脱敏：上游可能把 Authorization 回显进错误
	// 消息，key 不能随该字段进日志。真正的取用发生在 do() 内部。
	prepared.credential = r.resolveCandidateAPIKey(ctx, u)
	if u.SimulateZcode {
		// 官方 CLI 把设备身份写进请求体的 metadata.user_id。注入放在
		// 翻译之后：Responses→Chat 适配按白名单重建请求体，提前注入
		// 的 metadata 会被丢弃，此处才能覆盖原生透传、Chat→Messages
		// 与 Responses 链三条路径。
		if userID := r.zcodeMetadataUserID(ctx, zcodeSessionIDFor(prepared.payload)); userID != "" {
			prepared.payload["metadata"] = map[string]any{"user_id": userID}
		}
	}
	prepared.payload["model"] = u.Model
	// 只规整最终仍是 Chat Completions 的响应；Anthropic 候选即使
	// 误配 mistral_compat，也由协议适配器处理且配置校验已拒绝。
	prepared.mistralCompat = u.MistralCompat && prepared.upstreamEndpoint == "chat_completions"
	if (prepared.mistralCompat || u.isMistralVibe()) && prepared.upstreamEndpoint == "chat_completions" {
		// 克隆顶层 map，防止故障切换到非 Mistral 候选时把采样补齐或 Vibe 归因带过去。
		prepared.payload = maps.Clone(prepared.payload)
	}
	if prepared.mistralCompat {
		// temperature=0 的请求补 top_p=1，否则 Mistral 以 3054 拒绝。
		normalizeMistralSampling(prepared.payload)
	}
	if u.isMistralVibe() && prepared.upstreamEndpoint == "chat_completions" {
		// 对齐官方 mistral-vibe 客户端：在协议转换与字段清洗之后补发 metadata 归因，
		// 覆盖原生 Chat Completions 与 responses_via_chat_completions 两条路径。
		applyMistralVibeMetadata(prepared.payload, sessionAffinity)
	}
	prepared.streamUsage = streamWantsUsage(prepared.payload)
	prepared.encoded, _ = json.Marshal(prepared.payload)
	return nil
}

type proxyAttempt struct {
	request          *http.Request
	ctx              context.Context
	attemptCtx       context.Context
	cancelAttempt    context.CancelFunc
	release          func()
	requestID        string
	routeName        string
	endpoint         string
	u                Candidate
	attempt          int
	streamed         bool
	adaptedResponses bool
	mistralCompat    bool
	streamUsage      bool
	reservedProbe    bool
	credential       string
	upstreamEndpoint string
	latency          int
	start            time.Time
	startedAt        time.Time
	meta             requestMeta
}

func (r *Router) handleStreamingResponse(w http.ResponseWriter, resp *http.Response, a proxyAttempt) {
	var usage Usage
	var streamErr error
	var mistral *mistralSSEAdapter
	if a.mistralCompat {
		// Responses 链式降级也走这里：事件适配器需要内容帧是字符串，
		// 而 usage 只能在独立帧里看到，因此为它强制 include_usage。
		mistral = newMistralSSEAdapter(resp.Body, a.streamUsage || a.adaptedResponses)
		resp.Body = mistral
	}
	switch {
	case a.adaptedResponses && a.u.Anthropic:
		usage, streamErr = r.streamMessagesAsChat(w, resp, true, a.routeName)
	case a.u.Anthropic && a.endpoint == "chat_completions" && a.upstreamEndpoint == "messages":
		usage, streamErr = r.streamMessagesAsChat(w, resp, false, a.routeName)
	case a.adaptedResponses:
		usage, streamErr = r.streamChatAsResponses(w, resp, a.routeName)
	default:
		// messages 端点的同方言透传也在默认分支：SSE 原样转发，
		// usage 由 stream 内的合并逻辑采集。
		usage, streamErr = r.stream(w, resp)
	}
	// 默认 include_usage 时规整器已补发标准 usage 帧，r.stream 会采到；
	// 未请求 usage 时帧被移除，改用适配器旁路捕获的值记录用量。
	if mistral != nil {
		if captured := mistral.Usage(); captured.Source == "upstream" {
			usage = captured
		} else if captured.FinishReason != "" && usage.FinishReason == "" {
			// 未请求 usage 时旁路无用量，但收尾帧仍在：只补原因。
			usage.FinishReason = captured.FinishReason
		}
		if capturedErr := mistral.StreamError(); capturedErr != nil {
			var existing *streamInBandError
			if streamErr == nil || (errors.As(streamErr, &existing) && existing.status == 0 && capturedErr.status != 0) {
				streamErr = capturedErr
			}
		}
	}
	// cancelAttempt 会置空 attemptCtx 的 deadline，必须先判定再取消。
	attemptTimedOut := errors.Is(a.attemptCtx.Err(), context.DeadlineExceeded) && a.ctx.Err() == nil
	a.cancelAttempt()
	a.release()
	duration := int(time.Since(a.start).Milliseconds())
	if streamErr != nil {
		// 客户端取消或候选/全局超时都会中断对上游流的读取，但这些都不是
		// 上游故障；冷却它们会让同一路由陷入无谓的 503 窗口。
		// 只有真正的上游流错误或 5xx/未标状态码的流内错误才需要冷却。
		clientCanceled := a.request.Context().Err() != nil
		var inBandErr *streamInBandError
		isInBand := errors.As(streamErr, &inBandErr)
		kind, outcome, status := "stream", "stream_interrupted", 0
		upstreamFault := false
		switch {
		case clientCanceled:
			kind, outcome, status = "client_canceled", "client_canceled", 499
		case attemptTimedOut:
			kind, outcome, status = "attempt_timeout", "attempt_timeout", http.StatusGatewayTimeout
		case a.ctx.Err() != nil:
			kind, outcome, status = "request_timeout", "request_timeout", http.StatusGatewayTimeout
		case isInBand && inBandErr.isClientError():
			// 流内明确携带 4xx 客户端错误（非 408/429）：记账失败但不冷却候选。
			kind, outcome, status = "stream_client", "stream_error", inBandErr.status
		case isInBand:
			kind, outcome, status = "stream", "stream_error", inBandErr.status
			upstreamFault = true
			r.fail(a.routeName, a.u, 30*time.Second)
		default:
			upstreamFault = true
			r.fail(a.routeName, a.u, 30*time.Second)
		}
		if a.reservedProbe && !upstreamFault {
			r.releaseProbe(a.u)
		}
		r.record(a.requestID, a.routeName, a.u, a.endpoint, status, duration, true, a.attempt, usage, kind, a.meta)
		r.logRequestFailed(a.requestID, a.endpoint, a.routeName, true, status, a.attempt+1, time.Since(a.startedAt), outcome)
		return
	}
	r.success(a.u)
	r.record(a.requestID, a.routeName, a.u, a.endpoint, resp.StatusCode, duration, true, a.attempt, usage, "", a.meta)
	if r.logger.Core().Enabled(zap.InfoLevel) {
		r.logger.Info(r.logMessage("upstream_attempt_finished"), eventFields("upstream_attempt_finished", successLogFields(a.requestID, a.routeName, a.u, a.endpoint, a.attempt, a.latency, duration, true, resp.StatusCode, usage)...)...)
	}
	r.logRequestCompleted(a.requestID, a.endpoint, a.routeName, a.u, true, a.attempt+1, time.Since(a.startedAt), usage)
}

type upstreamFailureResult struct {
	handled     bool
	rateLimited bool
	pending     *pendingCandidateRetry
}

// handleAttemptError 处理网络/上下文错误，返回是否需要换候选继续。
func (r *Router) handleAttemptError(w http.ResponseWriter, err error, a proxyAttempt, ttfbDuration, queueDuration time.Duration) bool {
	attemptTimedOut := errors.Is(a.attemptCtx.Err(), context.DeadlineExceeded) && a.ctx.Err() == nil
	a.cancelAttempt()
	a.release()
	status := 0
	kind := "network"
	outcome := "network_error"
	if attemptTimedOut {
		status = http.StatusGatewayTimeout
		kind = "attempt_timeout"
		outcome = "attempt_timeout"
	}
	r.observeConcurrency(a.u, status, ttfbDuration, queueDuration > time.Millisecond)
	// 客户端断开会取消请求 context；请求根本没发完，不能把它当成上游故障冷却。
	clientCanceled := a.request.Context().Err() != nil
	if clientCanceled {
		status, kind, outcome = 499, "client_canceled", "client_canceled"
	}
	r.record(a.requestID, a.routeName, a.u, a.endpoint, status, a.latency, a.streamed, a.attempt, Usage{Source: "unavailable"}, kind, a.meta)
	if clientCanceled {
		if a.reservedProbe {
			r.releaseProbe(a.u)
		}
		if a.ctx.Err() != nil {
			r.logRequestFailed(a.requestID, a.endpoint, a.routeName, a.streamed, 499, a.attempt+1, time.Since(a.startedAt), "client_canceled")
			return false
		}
		return true
	}
	r.fail(a.routeName, a.u, 30*time.Second)
	r.failovers.WithLabelValues(a.routeName, kind).Inc()
	if r.logger.Core().Enabled(zap.WarnLevel) {
		fields := failureLogFields(a.requestID, a.routeName, a.u, a.endpoint, a.attempt, a.latency, a.streamed, status, outcome, true)
		fields = append(fields, zap.Error(err))
		fields = redactLogFields(fields, a.credential)
		r.logger.Warn(r.logMessage("upstream_attempt_finished"), eventFields("upstream_attempt_finished", fields...)...)
	}
	if a.ctx.Err() != nil {
		if a.request.Context().Err() != nil {
			r.logRequestFailed(a.requestID, a.endpoint, a.routeName, a.streamed, 499, a.attempt+1, time.Since(a.startedAt), "client_canceled")
			return false
		}
		writeAPIErrorDialect(w, http.StatusGatewayTimeout, "request deadline exceeded", "request_timeout", a.endpoint)
		r.logRequestFailed(a.requestID, a.endpoint, a.routeName, a.streamed, http.StatusGatewayTimeout, a.attempt+1, time.Since(a.startedAt), "request_timeout")
		return false
	}
	return true
}

// handleUpstreamFailure 处理非 2xx：要么直接回传错误，要么返回重试信息给主循环。
func (r *Router) handleUpstreamFailure(w http.ResponseWriter, resp *http.Response, a proxyAttempt, retryCounts map[string]int) upstreamFailureResult {
	// expose_as 代表明确指定某个上游；此时不能用通用 503 掩盖
	// 上游诊断；只有明确配置允许的临时状态才原地重试该候选。
	// 普通路由仍先切换其他候选，避免重试拖慢健康上游的接管。
	directUpstream := a.routeName == a.u.ExposeAs && a.u.ExposeAs != ""
	policy, _ := a.u.Retry.resolve(r.cfg.Retry)
	candidateRetry := internalRetryEligible(resp.StatusCode) && retryCounts[a.u.ID] < policy.MaxRetries
	if (directUpstream && !candidateRetry) || !failoverEligible(resp.StatusCode) {
		if failoverEligible(resp.StatusCode) {
			r.fail(a.routeName, a.u, cooldown(resp))
		} else {
			r.success(a.u)
		}
		// 401/403 是凭据失效的信号，不是可切换的故障：冷却它没有意义，
		// 换到另一个候选也只是把同一个坏凭据再试一遍。此时改为触发
		// 一次登录，拿到新 key 后下一请求自然恢复。
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			// PAT 被拒只废弃指纹命中的那一代：下一请求用存的 OAuth token
			// 重签，无需等整轮设备码登录（后者仍并行触发兜底）。
			r.noteZcodePATRejected(a.credential)
			r.maybeTriggerZcodeRelogin(a.u, "upstream rejected the credential")
			// qwen 候选：a.credential 是只读窥视值，可能与实际发出的
			// 刷新后 token 不同代，传空串无条件清缓存让下一请求重读自愈。
			r.noteQwenCredentialRejected(a.u, "")
		}
		upstreamError := r.copyErrorResponse(w, resp, a.u, a.endpoint)
		a.cancelAttempt()
		a.release()
		r.record(a.requestID, a.routeName, a.u, a.endpoint, resp.StatusCode, a.latency, a.streamed, a.attempt, Usage{Source: "unavailable"}, "client", a.meta)
		if r.logger.Core().Enabled(zap.WarnLevel) {
			fields := failureLogFields(a.requestID, a.routeName, a.u, a.endpoint, a.attempt, a.latency, a.streamed, resp.StatusCode, "upstream_rejected", false)
			fields = append(fields, upstreamError.logFields(true)...)
			fields = redactLogFields(fields, a.credential)
			r.logger.Warn(r.logMessage("upstream_attempt_finished"), eventFields("upstream_attempt_finished", fields...)...)
		}
		r.logRequestFailed(a.requestID, a.endpoint, a.routeName, a.streamed, resp.StatusCode, a.attempt+1, time.Since(a.startedAt), "upstream_rejected")
		return upstreamFailureResult{handled: true}
	}

	upstreamError := readUpstreamError(resp)
	a.cancelAttempt()
	a.release()
	result := upstreamFailureResult{rateLimited: resp.StatusCode == http.StatusTooManyRequests}
	if candidateRetry {
		number := retryCounts[a.u.ID] + 1
		delay := r.candidateRetryDelay(policy, number)
		delay = maxDuration(delay, retryAfter(resp))
		result.pending = &pendingCandidateRetry{
			Candidate: a.u, At: time.Now().Add(delay), Number: number,
			Status: resp.StatusCode, Policy: policy,
		}
	} else {
		r.fail(a.routeName, a.u, cooldown(resp))
	}
	r.record(a.requestID, a.routeName, a.u, a.endpoint, resp.StatusCode, a.latency, a.streamed, a.attempt, Usage{Source: "unavailable"}, "upstream", a.meta)
	r.failovers.WithLabelValues(a.routeName, http.StatusText(resp.StatusCode)).Inc()
	if r.logger.Core().Enabled(zap.WarnLevel) {
		fields := failureLogFields(a.requestID, a.routeName, a.u, a.endpoint, a.attempt, a.latency, a.streamed, resp.StatusCode, "upstream_unavailable", true)
		fields = append(fields, upstreamError.logFields(true)...)
		fields = redactLogFields(fields, a.credential)
		r.logger.Warn(r.logMessage("upstream_attempt_finished"), eventFields("upstream_attempt_finished", fields...)...)
	}
	return result
}

// handleNonStreamingResponse 写完或放弃响应后返回是否应换候选重试。
func (r *Router) handleNonStreamingResponse(w http.ResponseWriter, resp *http.Response, a proxyAttempt) bool {
	b, readErr := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamResponseBody+1))
	_ = resp.Body.Close()
	if readErr == nil && int64(len(b)) > maxUpstreamResponseBody {
		readErr = errUpstreamResponseTooLarge
	}
	a.cancelAttempt()
	if readErr != nil {
		a.release()
		if errors.Is(readErr, errUpstreamResponseTooLarge) {
			writeAPIErrorDialect(w, http.StatusBadGateway, "upstream response exceeds size limit", "upstream_response_too_large", a.endpoint)
			r.record(a.requestID, a.routeName, a.u, a.endpoint, http.StatusBadGateway, int(time.Since(a.start).Milliseconds()), false, a.attempt, Usage{Source: "unavailable"}, "upstream_response_too_large", a.meta)
			r.logRequestFailed(a.requestID, a.endpoint, a.routeName, false, http.StatusBadGateway, a.attempt+1, time.Since(a.startedAt), "upstream_response_too_large")
			return false
		}
		// 客户端取消会中断响应体读取，但这不是上游故障：释放探活租约
		// 并直接返回，冷却候选会让紧随其后的正常请求误判为全部不可用。
		if a.request.Context().Err() != nil {
			if a.reservedProbe {
				r.releaseProbe(a.u)
			}
			r.record(a.requestID, a.routeName, a.u, a.endpoint, 499, int(time.Since(a.start).Milliseconds()), false, a.attempt, Usage{Source: "unavailable"}, "client_canceled", a.meta)
			r.logRequestFailed(a.requestID, a.endpoint, a.routeName, false, 499, a.attempt+1, time.Since(a.startedAt), "client_canceled")
			return false
		}
		if a.ctx.Err() != nil {
			// 全局超时已到：不再切换健康备选，避免把已过期 ctx 传给下一个候选导致连带冷却。
			r.fail(a.routeName, a.u, 30*time.Second)
			writeAPIErrorDialect(w, http.StatusGatewayTimeout, "request deadline exceeded", "request_timeout", a.endpoint)
			r.record(a.requestID, a.routeName, a.u, a.endpoint, http.StatusGatewayTimeout, int(time.Since(a.start).Milliseconds()), false, a.attempt, Usage{Source: "unavailable"}, "request_timeout", a.meta)
			r.logRequestFailed(a.requestID, a.endpoint, a.routeName, false, http.StatusGatewayTimeout, a.attempt+1, time.Since(a.startedAt), "request_timeout")
			return false
		}
		r.fail(a.routeName, a.u, 30*time.Second)
		r.record(a.requestID, a.routeName, a.u, a.endpoint, http.StatusGatewayTimeout, int(time.Since(a.start).Milliseconds()), false, a.attempt, Usage{Source: "unavailable"}, "attempt_timeout", a.meta)
		return true
	}
	r.success(a.u)
	if a.mistralCompat {
		normalized, err := normalizeMistralCompletion(b)
		if err != nil {
			a.release()
			writeAPIErrorDialect(w, http.StatusBadGateway, "cannot normalize upstream chat response: "+err.Error(), "upstream_error", a.endpoint)
			r.record(a.requestID, a.routeName, a.u, a.endpoint, resp.StatusCode, a.latency, false, a.attempt, Usage{Source: "unavailable"}, "upstream", a.meta)
			r.logRequestFailed(a.requestID, a.endpoint, a.routeName, false, http.StatusBadGateway, a.attempt+1, time.Since(a.startedAt), "response_adaptation_failed")
			return false
		}
		b = normalized
	}
	var err error
	if a.adaptedResponses {
		if a.u.Anthropic {
			b, err = messagesToChatCompletion(b, a.routeName)
			if err != nil {
				a.release()
				writeAPIErrorDialect(w, http.StatusBadGateway, "cannot adapt upstream messages response: "+err.Error(), "upstream_error", a.endpoint)
				r.record(a.requestID, a.routeName, a.u, a.endpoint, resp.StatusCode, a.latency, false, a.attempt, Usage{Source: "unavailable"}, "upstream", a.meta)
				r.logRequestFailed(a.requestID, a.endpoint, a.routeName, false, http.StatusBadGateway, a.attempt+1, time.Since(a.startedAt), "response_adaptation_failed")
				return false
			}
		}
		b, err = chatCompletionToResponse(b, a.routeName)
		if err != nil {
			a.release()
			writeAPIErrorDialect(w, http.StatusBadGateway, "cannot adapt upstream chat response: "+err.Error(), "upstream_error", a.endpoint)
			r.record(a.requestID, a.routeName, a.u, a.endpoint, resp.StatusCode, a.latency, false, a.attempt, Usage{Source: "unavailable"}, "upstream", a.meta)
			r.logRequestFailed(a.requestID, a.endpoint, a.routeName, false, http.StatusBadGateway, a.attempt+1, time.Since(a.startedAt), "response_adaptation_failed")
			return false
		}
		w.Header().Set("Content-Type", "application/json")
	} else if a.u.Anthropic && a.endpoint == "chat_completions" {
		b, err = messagesToChatCompletion(b, a.routeName)
		if err != nil {
			a.release()
			writeAPIErrorDialect(w, http.StatusBadGateway, "cannot adapt upstream messages response: "+err.Error(), "upstream_error", a.endpoint)
			r.record(a.requestID, a.routeName, a.u, a.endpoint, resp.StatusCode, a.latency, false, a.attempt, Usage{Source: "unavailable"}, "upstream", a.meta)
			r.logRequestFailed(a.requestID, a.endpoint, a.routeName, false, http.StatusBadGateway, a.attempt+1, time.Since(a.startedAt), "response_adaptation_failed")
			return false
		}
		w.Header().Set("Content-Type", "application/json")
	} else {
		r.copyHeaders(w, resp.Header)
	}
	w.Header().Set("X-Nanorouter-Route", a.routeName)
	w.Header().Set("X-Nanorouter-Upstream", a.u.ID)
	w.Header().Set("X-Nanorouter-Attempts", fmt.Sprint(a.attempt+1))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(b)
	a.release()
	usage := usageFromJSON(b)
	duration := int(time.Since(a.start).Milliseconds())
	r.record(a.requestID, a.routeName, a.u, a.endpoint, resp.StatusCode, duration, false, a.attempt, usage, "", a.meta)
	if r.logger.Core().Enabled(zap.InfoLevel) {
		r.logger.Info(r.logMessage("upstream_attempt_finished"), eventFields("upstream_attempt_finished", successLogFields(a.requestID, a.routeName, a.u, a.endpoint, a.attempt, a.latency, duration, false, resp.StatusCode, usage)...)...)
	}
	r.logRequestCompleted(a.requestID, a.endpoint, a.routeName, a.u, false, a.attempt+1, time.Since(a.startedAt), usage)
	return false
}

// acquire 在向上游发请求前占用候选槽位。它不把本地拥塞标记为上游故障，
// 以免短暂排队导致错误冷却；槽位由调用方在完整响应（包括 SSE）结束后释放。
func (r *Router) acquire(ctx context.Context, u Candidate) (func(), bool) {
	limiter := r.limiters[u.ID]
	if limiter == nil {
		return func() {}, true
	}
	return limiter.acquire(ctx, u.QueueTimeout)
}

func candidateAttemptContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeout(parent, timeout)
	}
	return parent, func() {}
}

func (r *Router) observeConcurrency(u Candidate, status int, ttfb time.Duration, queued bool) {
	if limiter := r.limiters[u.ID]; limiter != nil {
		limit := limiter.observe(status, ttfb, queued)
		r.concurrency.WithLabelValues(u.ID).Set(float64(limit))
	}
}

// routeForModel 优先解析顶层路由；候选的 expose_as 则创建单候选路由，
// 让下游可绕过加权/故障切换池，直接选择特定上游。
func (r *Router) routeForModel(name string) (Route, bool) {
	if route, ok := r.cfg.Routes[name]; ok {
		// 顶层模型只包含参与聚合的候选；expose_as 的单候选路由不受此开关影响。
		candidates := make([]Candidate, 0, len(route.Candidates))
		for _, candidate := range route.Candidates {
			if candidate.IsAggregateEnabled() {
				candidates = append(candidates, candidate)
			}
		}
		route.Candidates = candidates
		return route, true
	}
	for _, route := range r.cfg.Routes {
		for _, candidate := range route.Candidates {
			if candidate.ExposeAs == name {
				return Route{Candidates: []Candidate{candidate}}, true
			}
		}
	}
	// 目录自动发现的模型是显式配置的兜底：路由名与 expose_as 永远优先。
	return r.vibeRouteForModel(name)
}

// 日志字段仅包含运行元数据，禁止将 prompt、模型回复和 Authorization 写入日志。
func requestLogFields(requestID, route string, u Candidate, endpoint string, attempt, ttfb int, streamed bool, status int) []zap.Field {
	return []zap.Field{
		zap.String("request_id", requestID),
		zap.String("route", route),
		zap.String("upstream", u.ID),
		zap.String("upstream_model", u.Model),
		zap.String("endpoint", endpoint),
		zap.Int("attempt", attempt+1),
		zap.Int("status", status),
		zap.Int("ttfb_ms", ttfb),
		zap.Bool("stream", streamed),
	}
}

// requestStartLogFields 仅记录可安全公开的下游元数据；请求正文与认证信息绝不写入日志。
func requestStartLogFields(q *http.Request, requestID, endpoint string) []zap.Field {
	fields := []zap.Field{
		zap.String("request_id", requestID),
		zap.String("endpoint", endpoint),
		zap.String("http_method", q.Method),
		zap.String("http_path", q.URL.Path),
		zap.String("remote_addr", q.RemoteAddr),
		zap.Int64("request_content_length", q.ContentLength),
	}
	if clientIP := requestClientIP(q); clientIP != "" {
		fields = append(fields, zap.String("client_ip", clientIP))
	}
	if userAgent := strings.TrimSpace(q.UserAgent()); userAgent != "" {
		fields = append(fields, zap.String("user_agent", truncateLogMessage(userAgent)))
	}
	if strings.TrimSpace(q.Header.Get(sessionAffinityHeader)) != "" {
		// 会话键可能用于关联用户行为，只记录是否存在，不记录其实际内容。
		fields = append(fields, zap.Bool("session_affinity", true))
	}
	return fields
}

func requestClientIP(q *http.Request) string {
	if forwarded := q.Header.Get("X-Forwarded-For"); forwarded != "" {
		if clientIP := strings.TrimSpace(strings.Split(forwarded, ",")[0]); clientIP != "" {
			return truncateLogMessage(clientIP)
		}
	}
	if realIP := strings.TrimSpace(q.Header.Get("X-Real-IP")); realIP != "" {
		return truncateLogMessage(realIP)
	}
	host, _, err := net.SplitHostPort(q.RemoteAddr)
	if err == nil {
		return host
	}
	return truncateLogMessage(strings.TrimSpace(q.RemoteAddr))
}

func requestOutcomeLogFields(requestID, route, endpoint string, streamed bool, attempts int, duration time.Duration) []zap.Field {
	return []zap.Field{
		zap.String("request_id", requestID),
		zap.String("route", route),
		zap.String("endpoint", endpoint),
		zap.Bool("stream", streamed),
		zap.Int("attempts", attempts),
		zap.Int("duration_ms", int(duration.Milliseconds())),
	}
}

func (r *Router) logRequestCompleted(requestID, endpoint, route string, u Candidate, streamed bool, attempts int, duration time.Duration, usage Usage) {
	if !r.logger.Core().Enabled(zap.InfoLevel) {
		return
	}
	fields := requestOutcomeLogFields(requestID, route, endpoint, streamed, attempts, duration)
	fields = append(fields,
		zap.String("outcome", "success"),
		zap.String("upstream", u.ID),
		zap.String("upstream_model", u.Model),
		zap.Int64("prompt_tokens", usage.Prompt),
		zap.Int64("completion_tokens", usage.Completion),
		zap.Int64("total_tokens", usage.Total),
		zap.String("usage_source", usage.Source),
	)
	r.logger.Info(r.logMessage("request_completed"), eventFields("request_completed", fields...)...)
}

func (r *Router) logRequestFailed(requestID, endpoint, route string, streamed bool, status, attempts int, duration time.Duration, outcome string) {
	if !r.logger.Core().Enabled(zap.WarnLevel) {
		return
	}
	fields := requestOutcomeLogFields(requestID, route, endpoint, streamed, attempts, duration)
	fields = append(fields, zap.Int("status", status), zap.String("outcome", outcome))
	r.logger.Warn(r.logMessage("request_failed"), eventFields("request_failed", fields...)...)
}

func (r *Router) logMessage(event string) string {
	if r.cfg.Logging.Language != "zh-CN" {
		return event
	}
	if message := chineseLogMessages[event]; message != "" {
		return message
	}
	return event
}

var chineseLogMessages = map[string]string{
	"request_started":            "收到下游请求",
	"request_sanitized":          "请求字段已清洗",
	"request_tokens_clamped":     "请求 token 上限已调整",
	"upstream_attempt_started":   "开始调用上游",
	"upstream_response_received": "已收到上游响应",
	"upstream_attempt_finished":  "上游调用结束",
	"retry_scheduled":            "已安排上游重试",
	"request_completed":          "请求处理完成",
	"request_failed":             "请求处理失败",
	"ledger_write_failed":        "账本写入失败",
	"upstream_probe_recovered":   "上游健康探活成功并恢复",
	"upstream_probe_failed":      "上游健康探活失败",
}

func eventFields(event string, fields ...zap.Field) []zap.Field {
	return append([]zap.Field{zap.String("event", event)}, fields...)
}

func failureLogFields(requestID, route string, u Candidate, endpoint string, attempt, ttfb int, streamed bool, status int, outcome string, retryable bool) []zap.Field {
	fields := requestLogFields(requestID, route, u, endpoint, attempt, ttfb, streamed, status)
	return append(fields, zap.String("outcome", outcome), zap.Bool("retryable", retryable))
}

// redactLogFields 纵深防御：上游把 Authorization/x-api-key 回显进错误消息、详情或
// 传输错误时（被入侵或镜像上游可为之），key 不得随日志落盘。必须在所有错误字段追加后调用。
func redactLogFields(fields []zap.Field, credential string) []zap.Field {
	if credential == "" {
		return fields
	}
	for i, field := range fields {
		switch field.Key {
		case "upstream_error_message", "upstream_error_detail":
			if field.String != "" && strings.Contains(field.String, credential) {
				fields[i] = zap.String(field.Key, strings.ReplaceAll(field.String, credential, "***"))
			}
		case "error":
			if field.Type == zapcore.ErrorType {
				if err, ok := field.Interface.(error); ok && err != nil {
					if msg := err.Error(); strings.Contains(msg, credential) {
						fields[i] = zap.String(field.Key, strings.ReplaceAll(msg, credential, "***"))
					}
				}
			}
		}
	}
	return fields
}
func successLogFields(requestID, route string, u Candidate, endpoint string, attempt, ttfb, duration int, streamed bool, status int, usage Usage) []zap.Field {
	fields := requestLogFields(requestID, route, u, endpoint, attempt, ttfb, streamed, status)
	return append(fields,
		zap.String("outcome", "success"),
		zap.Int("duration_ms", duration),
		zap.Int64("prompt_tokens", usage.Prompt),
		zap.Int64("completion_tokens", usage.Completion),
		zap.Int64("total_tokens", usage.Total),
		zap.String("usage_source", usage.Source),
		zap.String("finish_reason", usage.FinishReason),
	)
}
func (r *Router) do(ctx context.Context, u Candidate, endpoint string, streamed bool, body []byte, payload map[string]any, incomingReq *http.Request, credential string) (*http.Response, error) {
	base := strings.TrimRight(u.BaseURL, "/")
	// llama-server 的监听地址通常不带 /v1；保持其他 OpenAI 兼容上游的 base_url 语义不变。
	if u.LlamaServer && !strings.HasSuffix(strings.ToLower(base), "/v1") {
		base += "/v1"
	}
	// Qwen 免费线：base 由凭据 resource_url 动态决定，显式 base_url 静态
	// 覆盖。credential 参数可能是 prepareAttempt 的只读窥视值（会过期），
	// 文件鉴权一律走带刷新的编排，只有 env key 能绕过。
	var qwenCreds *qwenOAuthCreds
	if u.QwenOAuth {
		if resolveAPIKey(u.APIKeyEnv) == "" {
			creds, err := r.qwenOAuthCredentials(ctx)
			if err != nil {
				return nil, fmt.Errorf("get qwen oauth token: %w", err)
			}
			qwenCreds = creds
		}
		if base == "" {
			resourceURL := ""
			if qwenCreds != nil {
				resourceURL = qwenCreds.ResourceURL
			}
			base = qwenOAuthBaseURL(resourceURL)
		}
	}
	if u.QwenSubscription && base == "" {
		base = qwenSubBaseURL
	}
	path := strings.ReplaceAll(endpoint, "_", "/")
	if endpoint == "chat_completions" && u.ChatCompletionsPath != "" {
		path = strings.TrimLeft(u.ChatCompletionsPath, "/")
	}
	// Anthropic 候选到达此处时 endpoint 已统一为 "messages"（原生透传或
	// 翻译后），路径按 显式覆盖 > 渠道网关路径 > v1/messages 解析。
	if u.Anthropic && endpoint == "messages" {
		path = zcodeMessagesPath(u)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	ua := u.UserAgent
	if ua == "" && u.SimulateZcode {
		// 显式 user_agent 优先；未配置时复刻 ZCode CLI 经 AI SDK 发出的完整 UA。
		ua = "ZCode/" + ZcodeClientVersion + zcodeUserAgentSuffix
	} else if ua == "" && u.SimulateOpenCode {
		ua = defaultOpenCodeUserAgent
	} else if ua == "" && u.isMistralVibe() {
		// 未显式配置 user_agent 时对 Mistral Vibe 候选默认发送第一方 SDK UA，
		// 避免继承全局 user_agent（如 claude-cli/...）导致归因失配。
		ua = mistralVibeAPIUserAgent
	} else if ua == "" {
		ua = r.userAgent
	}
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	if u.Anthropic {
		key := credential
		if key == "" {
			key = r.resolveCandidateAPIKey(ctx, u)
		}
		if key != "" {
			// ZCode 网关要求 Bearer 与 x-api-key 并存；原生 Anthropic
			// 忽略 Authorization，两个都发与两类上游兼容。
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("x-api-key", key)
		}
		// anthropic-version 是 Messages 协议的必需头，对全部 anthropic
		// 候选注入；候选 Headers 配置可覆盖。
		req.Header.Set("anthropic-version", ZcodeAnthropicVersion)
		if u.SimulateZcode {
			messages, _ := payload["messages"].([]any)
			ids := deriveZcodeRequestIDs(messages)
			for name, value := range zcodeClientIdentityHeaders() {
				req.Header.Set(name, value)
			}
			// 设备身份头与官方一致按条件展开：machine 上没有 ZCode 客户端
			// 写过设备身份时不发，而不是伪造。
			for name, value := range zcodeDeviceHeaders(r.zcodeDeviceMid(ctx)) {
				req.Header.Set(name, value)
			}
			// 归因 id：会话 id 从对话派生（同会话稳定），请求/追踪/query id
			// 每次全新。x-session-affinity 是旧指纹，官方 v4 已无此头，删除。
			// x-zcode-query-source / x-zcode-session-features 官方只在调用上下
			// 文有值时才发，网关无此上下文，不伪造（与 deviceMid 同理）。
			req.Header.Set("x-request-id", ids.request)
			req.Header.Set("x-session-id", ids.session)
			req.Header.Set("x-query-id", ids.query)
			req.Header.Set("x-zcode-trace-id", ids.trace)
			req.Header.Set("x-zcode-session-type", zcodeSessionTypeForRequest(incomingReq))
			for name, value := range zcodeBetaHeaders(payload) {
				req.Header.Set(name, value)
			}
		}
	} else if u.QwenOAuth {
		key := resolveAPIKey(u.APIKeyEnv)
		if key == "" && qwenCreds != nil {
			key = qwenCreds.AccessToken
		}
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		// 免费线指纹（dashscope.ts buildHeaders 逐字）：UA 双头 + 缓存
		// 开关 + 鉴权类型。显式 user_agent 覆盖 User-Agent，
		// X-DashScope-UserAgent 保持合同值。
		ua := qwenUserAgent()
		if u.UserAgent != "" {
			ua = u.UserAgent
		}
		req.Header.Set("User-Agent", ua)
		req.Header.Set("X-DashScope-UserAgent", qwenUserAgent())
		req.Header.Set("X-DashScope-CacheControl", "enable")
		req.Header.Set("X-DashScope-AuthType", "qwen-oauth")
	} else if u.QwenSubscription {
		token := resolveAPIKey(u.APIKeyEnv)
		if token == "" {
			fresh, err := r.qwenSubscriptionToken(ctx)
			if err != nil {
				return nil, fmt.Errorf("get qwen subscription token: %w", err)
			}
			token = fresh
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		// 订阅线推理带 Bearer + QwenCode UA（core 主线 default.ts
		// buildHeaders 形状，仅 UA 一个指纹头；harness 仅 Bearer 的
		// 分歧见 QWEN.md）。显式 user_agent 覆盖。
		subUA := qwenUserAgent()
		if u.UserAgent != "" {
			subUA = u.UserAgent
		}
		req.Header.Set("User-Agent", subUA)
	} else if u.MistralTokenFile {
		// Mistral Vibe 凭据：标准 OpenAI 兼容 Bearer，key 来自凭据文件
		// （login mistral 写入）。与 credential 主链一致：env 命中优先，
		// 未命中读文件。
		key := credential
		if key == "" {
			key = r.resolveCandidateAPIKey(ctx, u)
		}
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
	} else if key := resolveAPIKey(u.APIKeyEnv); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	// 模拟 OpenCode 客户端行为（会话头）；simulate_zcode 已在上方按
	// 对话派生并写入会话头，不进入这里的下游头透传，避免覆盖派生值。
	if u.SimulateZcode {
		// derived ids already set
	} else if u.SimulateOpenCode {
		sessionID := ""
		if incomingReq != nil {
			sessionID = strings.TrimSpace(incomingReq.Header.Get(sessionAffinityHeader))
			if sessionID == "" {
				sessionID = strings.TrimSpace(incomingReq.Header.Get("X-Session-Id"))
			}
		}
		if sessionID == "" {
			sessionID = generateSessionID()
		}
		req.Header.Set(sessionAffinityHeader, sessionID)
		req.Header.Set("X-Session-Id", sessionID)
		if incomingReq != nil {
			if pid := strings.TrimSpace(incomingReq.Header.Get("X-Parent-Session-Id")); pid != "" {
				req.Header.Set("X-Parent-Session-Id", pid)
			}
		}
	} else if incomingReq != nil {
		if aff := incomingReq.Header.Get(sessionAffinityHeader); aff != "" {
			req.Header.Set(sessionAffinityHeader, aff)
		}
		if sid := incomingReq.Header.Get("X-Session-Id"); sid != "" {
			req.Header.Set("X-Session-Id", sid)
		}
		if pid := strings.TrimSpace(incomingReq.Header.Get("X-Parent-Session-Id")); pid != "" {
			req.Header.Set("X-Parent-Session-Id", pid)
		}
	}

	// 注入候选自定义 Headers（显式配置可覆盖默认值）
	if u.isMistralVibe() {
		affinity := mistralVibePayloadSessionID(payload)
		if affinity == "" && incomingReq != nil {
			affinity = strings.TrimSpace(incomingReq.Header.Get(sessionAffinityHeader))
			if affinity == "" {
				affinity = strings.TrimSpace(incomingReq.Header.Get("X-Session-Id"))
			}
		}
		if affinity != "" {
			req.Header.Set("x-affinity", affinity)
		}
	}
	for k, v := range u.Headers {
		req.Header.Set(k, v)
	}

	return r.client.Do(req)
}

func resolveAPIKey(envName string) string {
	if envName == "" {
		return ""
	}
	if key := os.Getenv(envName); key != "" {
		return key
	}
	// 智谱 API Key 常见环境变量名互备容错
	if envName == "ZHIPU_API_KEY" {
		return os.Getenv("ZHIPUAI_API_KEY")
	}
	if envName == "ZHIPUAI_API_KEY" {
		return os.Getenv("ZHIPU_API_KEY")
	}
	return ""
}

func generateSessionID() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("ses_%d", time.Now().UnixNano())
	}
	return "ses_" + hex.EncodeToString(b)
}

func newUpstreamHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// 网关的并发通常集中到少量上游；扩大空闲池可复用 TLS/HTTP2 连接，减少握手和端口抖动。
	transport.MaxIdleConns = upstreamMaxIdleConns
	transport.MaxIdleConnsPerHost = upstreamMaxIdleConnsPerHost
	return &http.Client{Transport: transport}
}

func (r *Router) pick(name string, route Route, endpoint string, excluded map[string]bool, sessionAffinity string, requireVision bool) (Candidate, bool) {
	u, ok, _ := r.pickWithProbe(name, route, endpoint, excluded, sessionAffinity, requireVision)
	return u, ok
}

func (r *Router) pickWithProbe(name string, route Route, endpoint string, excluded map[string]bool, sessionAffinity string, requireVision bool) (Candidate, bool, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// 用累计权重定位槽位，避免为大 weight 展开重复候选切片。
	// 同时过滤正在冷却、或未声明支持 Responses API 的候选。
	totalWeight := 0
	now := time.Now()
	for _, u := range route.Candidates {
		if r.candidateEligible(u, endpoint, excluded, now, requireVision) {
			totalWeight += max(1, u.Weight)
		}
	}
	if totalWeight == 0 {
		return Candidate{}, false, false
	}
	slot := 0
	if sessionAffinity != "" {
		// 下游提供会话键时使用稳定哈希，同一会话在候选集合不变时固定到同一上游。
		// 候选冷却或本次请求已尝试失败时，eligible 会变化，从而仍可故障切换。
		slot = affinitySlot(name, sessionAffinity, totalWeight)
	} else {
		slot = r.next[name] % totalWeight
		r.next[name]++
	}
	for _, u := range route.Candidates {
		if !r.candidateEligible(u, endpoint, excluded, now, requireVision) {
			continue
		}
		weight := max(1, u.Weight)
		if slot < weight {
			reserved := r.reserveProbeLocked(u, now)
			return u, true, reserved
		}
		slot -= weight
	}
	return Candidate{}, false, false
}

func (r *Router) candidateEligible(u Candidate, endpoint string, excluded map[string]bool, now time.Time, requireVision bool) bool {
	if !u.IsEnabled() || excluded[u.ID] {
		return false
	}
	// 带图的请求只允许落到声明 vision 的候选：图片在网关是透明字段，
	// 转发给不收图的上游只会换回一个 400，比提前跳过更糟——跳过还能换成
	// 同路由里能收图的候选。
	if requireVision && !u.Vision {
		return false
	}
	if endpoint == "responses" && !u.Responses && !u.ResponsesViaChatCompletions && !u.Anthropic {
		return false
	}
	// Anthropic Messages 端点只接受 anthropic 候选：OpenAI 候选缺乏
	// 反向翻译层，静默转发必然产生协议损坏的请求。
	if endpoint == "messages" && !u.Anthropic {
		return false
	}
	st := r.states[u.ID]
	if st == nil {
		return true
	}
	if r.isProbeEnabled(u) {
		return st.failures == 0 && !now.Before(st.until)
	}
	return !now.Before(st.until)
}

func (r *Router) reserveProbeLocked(u Candidate, now time.Time) bool {
	if st := r.states[u.ID]; st != nil && st.failures > 0 && !now.Before(st.until) {
		lease := u.AttemptTimeout
		if lease <= 0 || lease > 15*time.Second {
			lease = 10 * time.Second
		}
		st.until = now.Add(lease)
		return true
	}
	return false
}

func (r *Router) releaseProbe(u Candidate) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st := r.states[u.ID]; st != nil && st.failures > 0 {
		st.until = time.Time{}
	}
}

func affinitySlot(routeName, sessionAffinity string, slots int) int {
	h := fnv.New64a()
	_, _ = h.Write([]byte(routeName))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(sessionAffinity))
	return int(h.Sum64() % uint64(slots))
}

func hasEnabledAggregateCandidate(route Route) bool {
	for _, candidate := range route.Candidates {
		if candidate.IsEnabled() && candidate.IsAggregateEnabled() {
			return true
		}
	}
	return false
}
func (r *Router) fail(_ string, u Candidate, d time.Duration) {
	r.failUntil(u, time.Now().Add(d))
}

// failUntil 记录候选冷却到 until。这个时间与请求内重试调度（pendingRetries）会同时维护：
// states[].until 供所有并发请求的 pick() 过滤候选；pendingRetries[].At 只服务当前请求的
// earliestPendingRetry 等待。两者的恢复时间由调用方通过 failUntil(u, retryAt) 保持同步。
func (r *Router) failUntil(u Candidate, until time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.states[u.ID]
	if s == nil {
		s = &state{}
		r.states[u.ID] = s
	}
	s.failures++
	s.until = until
}

// retryUntil 只设置请求内临时退避截止时间，不递增 failures，避免把尚未耗尽重试的
// 探活候选提前送入熔断状态。
func (r *Router) retryUntil(u Candidate, until time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.states[u.ID]
	if s == nil {
		s = &state{}
		r.states[u.ID] = s
	}
	if until.After(s.until) {
		s.until = until
	}
}
func (r *Router) success(u Candidate) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.states[u.ID]; s != nil {
		s.failures = 0
		s.until = time.Time{}
	}
}
func (r *Router) record(requestID, route string, u Candidate, ep string, status, latency int, stream bool, attempt int, usage Usage, kind string, meta requestMeta) {
	// 账本写入失败（队列满、已关闭或数据库错误）不阻塞请求本身，
	// 但必须留下带 request_id 的日志，否则只能靠聚合指标定位丢失。
	// 写入使用独立的有界 context，不受请求上下文取消（例如客户端断开）影响。
	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()
	if err := r.db.Insert(ctx, Record{
		ID: newID(), Route: route, UpstreamID: u.ID, UpstreamModel: u.Model,
		Endpoint: ep, ErrorKind: kind, Status: status, LatencyMS: latency,
		Attempt: attempt, Streamed: stream, Usage: usage,
		ToolsCount: meta.Tools, ToolNames: meta.ToolNames, ClientIP: meta.ClientIP, ClientAgent: meta.ClientAgent,
	}); err != nil && r.logger.Core().Enabled(zap.WarnLevel) {
		r.logger.Warn(r.logMessage("ledger_write_failed"), eventFields("ledger_write_failed",
			zap.String("request_id", requestID),
			zap.String("route", route),
			zap.String("upstream", u.ID),
			zap.String("endpoint", ep),
			zap.Int("status", status),
			zap.Int("attempt", attempt+1),
			zap.String("error_kind", kind),
			zap.Error(err),
		)...)
	}
	r.requests.WithLabelValues(route, u.ID, ep, fmt.Sprint(status)).Inc()
	if usage.Source == "upstream" {
		r.tokens.WithLabelValues(route, u.ID, "prompt").Add(float64(usage.Prompt))
		r.tokens.WithLabelValues(route, u.ID, "completion").Add(float64(usage.Completion))
	}
}

// readUpstreamErrorPrefix 读取并解析上游错误体的有限前缀，供直接回传（copyErrorResponse）
// 或切换候选前诊断（readUpstreamError）复用。
func readUpstreamErrorPrefix(resp *http.Response) ([]byte, upstreamError) {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamErrorBody+1))
	return body, parseUpstreamError(body)
}

func (r *Router) copyErrorResponse(w http.ResponseWriter, resp *http.Response, u Candidate, endpoint string) upstreamError {
	defer resp.Body.Close()
	// 只缓存有限的错误前缀用于提取诊断字段，剩余响应继续透明转发给下游。
	body, ue := readUpstreamErrorPrefix(resp)
	// Anthropic 错误信封发给 OpenAI 形状下游前改写；messages 端点保持
	// 同方言透传，上游诊断原样到达。
	if u.Anthropic && endpoint != "messages" {
		body = anthropicErrorToChat(body)
	}
	// Mistral 的错误体是扁平对象；只有在显式开启规整的候选上改写，
	// 其他上游的同名错误保持透明转发。
	if u.MistralCompat {
		body = mistralErrorToOpenAI(body)
	}
	r.copyHeaders(w, resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
	_, _ = io.Copy(w, resp.Body)
	return ue
}

func readUpstreamError(resp *http.Response) upstreamError {
	defer resp.Body.Close()
	// 切换候选前只读取有限错误前缀：足以提取诊断信息，又不会缓存大响应。
	_, ue := readUpstreamErrorPrefix(resp)
	return ue
}
func (r *Router) copyHeaders(w http.ResponseWriter, h http.Header) {
	for k, v := range h {
		if strings.EqualFold(k, "Content-Length") {
			continue
		}
		for _, x := range v {
			w.Header().Add(k, x)
		}
	}
}

// streamInBandError 表示上游在 HTTP 200 SSE 流内发送的错误帧或 finish_reason="error"。
// status 为上游显式携带的 HTTP 状态码（如 raw_status_code）；0 表示未携带，按服务端故障处理。
type streamInBandError struct {
	message string
	status  int
}

func (e *streamInBandError) Error() string { return e.message }

// isClientError 判断流内错误是否明确属于 4xx 客户端侧拒绝（不含 408/429），
// 这类错误记录到账本但不冷却上游候选。
func (e *streamInBandError) isClientError() bool {
	return e.status >= 400 && e.status < 500 && e.status != http.StatusTooManyRequests && e.status != http.StatusRequestTimeout
}

func extractInBandStatus(m map[string]any) int {
	for _, key := range []string{"raw_status_code", "status_code", "http_status", "status"} {
		if status := int(number(m[key])); status >= 400 && status <= 599 {
			return status
		}
	}
	return 0
}

func detectStreamInBandError(raw map[string]any) *streamInBandError {
	if raw == nil {
		return nil
	}
	if apiError, ok := raw["error"].(map[string]any); ok && apiError != nil {
		message := stringValue(apiError["message"])
		if message == "" {
			message = "upstream returned an error"
		}
		status := extractInBandStatus(apiError)
		if status == 0 {
			status = extractInBandStatus(raw)
		}
		return &streamInBandError{message: message, status: status}
	}
	if apiError, ok := raw["error"].(string); ok && apiError != "" {
		return &streamInBandError{message: apiError, status: extractInBandStatus(raw)}
	}
	if stringValue(raw["object"]) == "error" {
		message := stringValue(raw["message"])
		if message == "" {
			message = "upstream returned an error"
		}
		return &streamInBandError{message: message, status: extractInBandStatus(raw)}
	}
	if stringValue(raw["type"]) == "error" {
		message := stringValue(raw["message"])
		if message == "" {
			message = "upstream returned an error"
		}
		return &streamInBandError{message: message, status: extractInBandStatus(raw)}
	}
	if stringValue(raw["type"]) == "response.failed" {
		message := "upstream response failed"
		status := extractInBandStatus(raw)
		if respObj, ok := raw["response"].(map[string]any); ok {
			if apiError, ok := respObj["error"].(map[string]any); ok {
				if m := stringValue(apiError["message"]); m != "" {
					message = m
				}
				if status == 0 {
					status = extractInBandStatus(apiError)
				}
			}
			if status == 0 {
				status = extractInBandStatus(respObj)
			}
		}
		return &streamInBandError{message: message, status: status}
	}
	if s, ok := raw["status"].(map[string]any); ok {
		if code := number(s["code"]); code != 0 {
			return &streamInBandError{message: fmt.Sprintf("SenseNova status %d: %v", code, s["message"])}
		}
	}
	return nil
}

func inBandErrorFromPayload(payload []byte) *streamInBandError {
	if !bytes.Contains(payload, []byte(`"error"`)) && !bytes.Contains(payload, []byte(`"response.failed"`)) && !bytes.Contains(payload, []byte(`"status"`)) {
		return nil
	}
	var raw map[string]any
	if json.Unmarshal(payload, &raw) != nil {
		return nil
	}
	return detectStreamInBandError(raw)
}

func (r *Router) stream(w http.ResponseWriter, resp *http.Response) (Usage, error) {
	defer resp.Body.Close()
	r.copyHeaders(w, resp.Header)
	w.WriteHeader(resp.StatusCode)
	f, _ := w.(http.Flusher)
	// 逐行转发 SSE，避免为了统计 usage 而把长输出完整缓存在内存中。
	reader := acquireSSEReader(resp.Body)
	defer releaseSSEReader(reader)
	usage := Usage{Source: "unavailable"}
	finishReason := ""
	var inBandErr *streamInBandError
	for {
		line, err := readSSELine(reader, maxUpstreamResponseBody)
		if len(line) > 0 {
			if _, writeErr := w.Write(line); writeErr != nil {
				return usage, writeErr
			}
			trimmed := bytes.TrimSpace(line)
			if bytes.HasPrefix(trimmed, []byte("data:")) {
				payload := bytes.TrimSpace(bytes.TrimPrefix(trimmed, []byte("data:")))
				if !bytes.Equal(payload, []byte("[DONE]")) {
					if inBandErr == nil {
						inBandErr = inBandErrorFromPayload(payload)
					}
					if u := usageFromJSON(payload); u.Source == "upstream" {
						// Anthropic 的 usage 分段到达（message_start 带输入侧、
						// message_delta 带累计输出侧）；合并而非覆盖，OpenAI 的
						// 单帧 usage 语义不受影响。
						usage = mergeUsage(usage, u)
					}
					// 收尾帧的 finish_reason 与 usage 可能不在同一帧到达，各记各的。
					if finish := finishReasonFromPayload(payload); finish != "" {
						finishReason = finish
					}
				}
			}
			if f != nil {
				f.Flush()
			}
		}
		if err != nil {
			if err == io.EOF {
				usage.FinishReason = finishReason
				if inBandErr == nil && finishReason == "error" {
					inBandErr = &streamInBandError{message: "upstream stream ended with finish_reason=error"}
				}
				if inBandErr != nil {
					return usage, inBandErr
				}
				return usage, nil
			}
			return usage, err
		}
	}
}

// mergeUsage 合并分段到达的 usage：各字段取已见最大值（Anthropic 的
// message_delta 输出侧是累计值），总数按两侧之和重算。
func mergeUsage(dst, src Usage) Usage {
	if src.Prompt > dst.Prompt {
		dst.Prompt = src.Prompt
	}
	if src.Completion > dst.Completion {
		dst.Completion = src.Completion
	}
	dst.Total = dst.Prompt + dst.Completion
	dst.Source = "upstream"
	if dst.FinishReason == "" {
		dst.FinishReason = src.FinishReason
	}
	return dst
}

func failoverEligible(s int) bool {
	return s == 401 || s == 403 || s == 404 || s == 408 || s == 425 || s == 429 || s == 500 || s == 502 || s == 503 || s == 504
}

func internalRetryEligible(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

type pendingCandidateRetry struct {
	Candidate Candidate
	At        time.Time
	Number    int
	Status    int
	Policy    candidateRetryPolicy
}

func earliestPendingRetry(pending map[string]pendingCandidateRetry) (pendingCandidateRetry, bool) {
	var earliest pendingCandidateRetry
	found := false
	for _, retry := range pending {
		if !found || retry.At.Before(earliest.At) {
			earliest = retry
			found = true
		}
	}
	return earliest, found
}

func (r *Router) candidateRetryDelay(policy candidateRetryPolicy, retry int) time.Duration {
	if !policy.CustomWait {
		return r.retryBackoff(retry)
	}
	return jitteredExponentialBackoff(retry, policy.BaseDelay, policy.MaxDelay)
}

func cooldown(resp *http.Response) time.Duration {
	if delay := retryAfter(resp); delay > 0 {
		return delay
	}
	return 30 * time.Second
}

func retryAfter(resp *http.Response) time.Duration {
	value := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		if delay := time.Until(at); delay > 0 {
			return delay
		}
	}
	return 0
}

// boundedExponentialBackoff 计算第 retry 次的指数退避延迟（上限 maximum）。
// 默认 1s→16s 的调度由全局 RetryConfig 的 BaseDelay/MaxDelay 提供，无需固定参数别名。
func boundedExponentialBackoff(retry int, base, maximum time.Duration) time.Duration {
	delay := base
	for step := 1; step < retry && delay < maximum; step++ {
		if delay > maximum/2 {
			return maximum
		}
		delay *= 2
	}
	if delay > maximum {
		return maximum
	}
	return delay
}

func jitteredExponentialBackoff(retry int, base, maximum time.Duration) time.Duration {
	upper := boundedExponentialBackoff(retry, base, maximum)
	lower := upper / 2
	span := upper - lower
	if span <= 0 {
		return upper
	}
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return upper
	}
	return lower + time.Duration(binary.LittleEndian.Uint64(random[:])%uint64(span+1))
}

func waitForRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func maxDuration(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}
func clone(a map[string]any) map[string]any {
	b := map[string]any{}
	for k, v := range a {
		b[k] = v
	}
	return b
}

type upstreamError struct {
	Type         string
	Code         string
	Message      string
	ErrorType    string
	Provider     string
	ProviderCode string
	Param        string
	Detail       string
}

func parseUpstreamError(body []byte) upstreamError {
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil {
		return upstreamError{}
	}
	data := payload
	if nested, ok := payload["error"].(map[string]any); ok {
		data = nested
	}
	result := upstreamError{Type: stringField(data, "type"), Message: stringField(data, "message")}
	if result.Type == "" {
		result.Type = stringField(payload, "type")
	}
	if result.Message == "" {
		result.Message = stringField(payload, "message")
	}
	if code, ok := data["code"]; ok {
		result.Code = fmt.Sprint(code)
	} else if code, ok := payload["error_code"]; ok {
		result.Code = fmt.Sprint(code)
	}
	// OpenRouter 会把供应商原始错误放进 error.metadata；只提取诊断字段，
	// 避免 flagged_input、prompt、content 等可能含用户输入的数据进入日志。
	if metadata, ok := data["metadata"].(map[string]any); ok {
		result.ErrorType = stringField(metadata, "error_type")
		result.Provider = stringField(metadata, "provider_name")
		result.ProviderCode = scalarField(metadata, "provider_code")
		result.Param = scalarField(metadata, "param")
		if raw, ok := metadata["raw"].(string); ok {
			if nested := parseUpstreamError([]byte(raw)); nested.Message != "" {
				result.Detail = nested.Message
				if result.ErrorType == "" {
					result.ErrorType = nested.Type
				}
				if result.ProviderCode == "" {
					result.ProviderCode = nested.Code
				}
				if result.Param == "" {
					result.Param = nested.Param
				}
			}
		}
	}
	return result
}

func stringField(data map[string]any, key string) string {
	v, _ := data[key].(string)
	return v
}

func scalarField(data map[string]any, key string) string {
	switch value := data[key].(type) {
	case string:
		return value
	case float64, float32, int, int64, int32, uint, uint64, uint32, bool:
		return fmt.Sprint(value)
	default:
		return ""
	}
}

func (e upstreamError) logFields(includeMessage bool) []zap.Field {
	fields := []zap.Field{}
	if e.Type != "" {
		fields = append(fields, zap.String("upstream_error_type", e.Type))
	} else if e.ErrorType != "" {
		fields = append(fields, zap.String("upstream_error_type", e.ErrorType))
	}
	if e.Code != "" {
		fields = append(fields, zap.String("upstream_error_code", e.Code))
	}
	if e.Type != "" && e.ErrorType != "" && e.ErrorType != e.Type {
		fields = append(fields, zap.String("upstream_error_category", e.ErrorType))
	}
	if e.Provider != "" {
		fields = append(fields, zap.String("upstream_provider", e.Provider))
	}
	if e.ProviderCode != "" {
		fields = append(fields, zap.String("upstream_provider_error_code", e.ProviderCode))
	}
	if e.Param != "" {
		fields = append(fields, zap.String("upstream_error_param", e.Param))
	}
	// 上游错误是故障切换的关键诊断信息；仍限制长度并压缩空白，避免日志膨胀。
	if includeMessage && e.Message != "" {
		fields = append(fields, zap.String("upstream_error_message", truncateLogMessage(e.Message)))
	}
	if includeMessage && e.Detail != "" && e.Detail != e.Message {
		fields = append(fields, zap.String("upstream_error_detail", truncateLogMessage(e.Detail)))
	}
	return fields
}

func truncateLogMessage(message string) string {
	message = strings.Join(strings.Fields(message), " ")
	if len(message) <= maxUpstreamErrorMessage {
		return message
	}
	return message[:maxUpstreamErrorMessage] + "…"
}

func newID() string { b := make([]byte, 12); _, _ = rand.Read(b); return hex.EncodeToString(b) }
func requestID(q *http.Request) string {
	if id := q.Header.Get("X-Request-ID"); id != "" && len(id) <= 128 {
		return id
	}
	return newID()
}
func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// routeHasVision 报告路由里是否至少有一个可聚合候选声明了 vision。
// 只有在这种路由上，按图收缩候选面才是"收窄"而不是"改变既有行为"。
func routeHasVision(route Route) bool {
	for _, candidate := range route.Candidates {
		// 与 pick 的候选面保持一致：已禁用或退出聚合的候选不算，否则会把
		// 一份本来会正常转发的发图请求收缩成"无候选可用"的 503。
		if candidate.IsEnabled() && candidate.IsAggregateEnabled() && candidate.Vision {
			return true
		}
	}
	return false
}

// requestHasImages 判定一次下游请求是否携带图片输入，覆盖三个入站协议：
// Chat Completions / Responses 的 content part 数组，以及 Messages 的
// image 块（其形状是 source 而不是 image_url）。
// 判错方向不对称：多判一次只会把请求收缩到 vision 候选（通常只有一个），
// 漏判一次会把图片发给不收图的上游换来 400，因此宁可宽松。
func requestHasImages(payload map[string]any) bool {
	if messages, ok := payload["messages"].([]any); ok {
		for _, rawMessage := range messages {
			message, ok := rawMessage.(map[string]any)
			if !ok {
				continue
			}
			if contentHasImageParts(message["content"]) {
				return true
			}
		}
	}
	// Responses 的 input 可以是字符串、part 数组，或带 content 数组的 item 列表。
	if contentHasImageParts(payload["input"]) {
		return true
	}
	if items, ok := payload["input"].([]any); ok {
		for _, rawItem := range items {
			item, ok := rawItem.(map[string]any)
			if !ok {
				continue
			}
			if contentHasImageParts(item["content"]) {
				return true
			}
		}
	}
	return false
}

// contentHasImageParts 检查一个 content 值里是否含图片 part。
func contentHasImageParts(raw any) bool {
	parts, ok := raw.([]any)
	if !ok {
		return false
	}
	for _, rawPart := range parts {
		part, ok := rawPart.(map[string]any)
		if !ok {
			continue
		}
		switch part["type"] {
		case "image_url", "input_image", "image":
			return true
		}
	}
	return false
}
