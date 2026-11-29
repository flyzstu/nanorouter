// ZCode Coding Plan 用量查询：把 glm-usage 看板的页面统计功能内嵌进网关。
//
// 数据来自智谱 bigmodel.cn 的用量监控端点（不是模型网关），凭据复用
// resolveCandidateAPIKey 同一条链（数据库 → 凭据文件），不引入新配置。
// 每个端点独立缓存、失败隔离：一块挂了只清自己的数据并进 failures，
// 其余块照常渲染——与 glm-usage 的容忍读取器同构。
//
// 上游合同的两个坑（来自 glm-usage 的实测，见其 client.py）：
//   - 鉴权失败以 HTTP 200 + {"code":401|1001,...} 信封返回，只看状态码
//     会把拒绝渲染成全零卡片；
//   - 时间窗是 Asia/Shanghai 的 "YYYY-MM-DD HH:mm:ss" 文本，其他格式被拒。

package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	zcodeUsageBaseURL = "https://bigmodel.cn"
	// zai 渠道的用量面与网关同域：官方 v4 里 zai 家族的 origin 是 api.z.ai，
	// bigmodel 家族走 bigmodel.cn。用量请求按凭据渠道切域，与网关路径
	// zcodeGatewayPath 的切法同源。
	zcodeUsageZaiBaseURL = "https://api.z.ai"
	// 单端点超时。这是页面辅助数据，等待上游超过 8 秒不如尽快返回已缓存
	// 的旧值——页面还有网关自身的统计可看。
	zcodeUsageTimeout = 8 * time.Second
	// 失败后旧值还能服役的窗口。设短：宁可块报错，也别把过期的配额数字
	// 当成现状。
	zcodeUsageStaleTTL = 10 * time.Minute
	// 单飞条目的存活上限：超时后允许新请求重新进上游，避免一次卡死的
	// 上游调用把所有后续请求吊在同一个已僵死的 call 上。
	zcodeUsageSingleflightTTL = 10 * time.Second
	// 无旧值可降级时的失败退避：统计页的 10 秒自动刷新不该在冷失败期间
	// 以每 10 秒 4 个请求的节奏持续敲打故障中的上游。
	zcodeUsageFailureRetry = 30 * time.Second

	// 上游响应体上限：四个端点都是聚合 JSON，8 MiB 绰绰有余，防病态响应。
	zcodeUsageMaxBodyBytes = 8 << 20
)

// errZcodeUsageStaleServe 标注一次降级读：数据可用但已过新鲜期，刷新
// 结果未知。调用方应继续使用随行的旧数据，只把新鲜度问题如实写进
// failures——丢弃旧值等于让计量条每分钟消失几秒。
var errZcodeUsageStaleServe = errors.New("zcode usage 已过缓存新鲜期，刷新未完成")

// zcodeUsageBaseURLFor 按凭据渠道选用量域。测试夹具直接改 cache.baseURL，
// 传空渠道时回落默认域。
func zcodeUsageBaseURLFor(channel string) string {
	if channel == ZcodeChannelZai {
		return zcodeUsageZaiBaseURL
	}
	return zcodeUsageBaseURL
}

// zcodeUsageEndpoint 是一个上游端点：路径与对应的缓存 TTL。windowed 标记
// 是否携带时间窗参数——quota 是即时快照，glm-usage 调它时不带任何参数。
// extraParams 是端点固定参数：glm-usage 的合同里 usage-detail 带
// type=1&usageType=MODEL、activity 带 type=1（PLAN_TYPE="1"），缺了上游
// 会返回空体。bizTolerant 标记 biz 端点：data 可能是列表、布尔或整个缺省
// （glm-usage 实测返回 payload.get("data", payload)），解码时缺省回退整个
// 信封体而不是报错。
type zcodeUsageEndpoint struct {
	key         string
	path        string
	cacheTTL    time.Duration
	windowed    bool
	bizTolerant bool
	extraParams map[string]string
}

var zcodeUsageEndpoints = []zcodeUsageEndpoint{
	{key: "quota", path: "/api/monitor/usage/quota/limit", cacheTTL: 60 * time.Second},
	{key: "usage", path: "/api/monitor/credit-usage/usage-detail", cacheTTL: 5 * time.Minute, windowed: true,
		extraParams: map[string]string{"type": "1", "usageType": "MODEL"}},
	{key: "activity", path: "/api/monitor/credit-usage/activity", cacheTTL: 5 * time.Minute, windowed: true,
		extraParams: map[string]string{"type": "1"}},
	{key: "performance", path: "/api/monitor/usage/model-performance-day", cacheTTL: 5 * time.Minute, windowed: true},
	// 只读账户面（glm-usage /account 的可用子集，全部只要 api_key）：套餐、
	// 自动续费、额度重置记录、账户资金。变更频率低，缓存 1 小时（对齐
	// glm-usage 的 account_ttl）。不含任何核销类破坏性端点；customer/
	// magnitude 两端点实测被上游拒绝（403/系统异常），已移除不再外呼。
	{key: "subscription", path: "/api/biz/subscription/list", cacheTTL: time.Hour, bizTolerant: true,
		extraParams: map[string]string{"pageSize": "9999", "pageNum": "1"}},
	{key: "auto_renew", path: "/api/biz/subscription/v1-coding-plan-auto-renew-closed-by-system", cacheTTL: time.Hour, bizTolerant: true},
	{key: "resets", path: "/api/biz/customer-package-reset/list", cacheTTL: time.Hour, bizTolerant: true,
		extraParams: map[string]string{"targetType": "PERSONAL"}},
	{key: "account", path: "/api/biz/account/query-customer-account-report", cacheTTL: time.Hour, bizTolerant: true},
}

// zcodeUsageEntry 是一个端点的缓存条目。err 非空表示上次拉取失败：
// 数据仍在 staleTTL 内可降级返回（glm-usage 的 expired-but-readable 语义），
// 但同时要触发后台刷新，不能让旧值一直服役到天荒地老。
type zcodeUsageEntry struct {
	data      json.RawMessage
	fetchedAt time.Time
	err       error
}

type zcodeUsageCall struct {
	done    chan struct{}
	started time.Time
	data    json.RawMessage
	err     error
}

// zcodeUsageCache 按端点+时间窗缓存上游结果，单飞去重并发拉取：页面一次
// 打开就是四个请求，多人同时开页面也不该放大上游流量。
//
// fetch 的四种结局：新鲜缓存直接回；旧值降级回 + 后台刷新；无缓存时由
// 单飞 owner 阻塞进上游（并发后来者共享结果）；owner 取消/超时不落缓存，
// 下一次请求重新进上游。
type zcodeUsageCache struct {
	mu       sync.Mutex
	entries  map[string]zcodeUsageEntry
	inflight map[string]*zcodeUsageCall
	client   *http.Client
	now      func() time.Time
	// baseURL 默认 zcodeUsageBaseURL；测试指向 httptest 服务器。
	baseURL string
}

func newZcodeUsageCache() *zcodeUsageCache {
	return &zcodeUsageCache{
		entries:  map[string]zcodeUsageEntry{},
		inflight: map[string]*zcodeUsageCall{},
		client:   newUpstreamHTTPClient(),
		now:      time.Now,
		baseURL:  zcodeUsageBaseURL,
	}
}

// baseFor 按渠道选定用量域。生产环境的 baseURL 恒为默认值之一，
// 走渠道映射；被显式改成别的（测试桩）时保持覆盖。
func (c *zcodeUsageCache) baseFor(channel string) string {
	if c.baseURL != "" && c.baseURL != zcodeUsageBaseURL && c.baseURL != zcodeUsageZaiBaseURL {
		return c.baseURL
	}
	return zcodeUsageBaseURLFor(channel)
}

// fetch 拉一个端点。channel 决定用量域（回退到 zai 凭据时同时切域，
// 缓存键按域隔离、互不污染）；cache.baseURL 被显式改过（测试桩）时
// 保持覆盖，生产环境恒为默认值、走渠道映射。
func (c *zcodeUsageCache) fetch(ctx context.Context, ep zcodeUsageEndpoint, window zcodeUsageWindow, token, channel string) (json.RawMessage, error) {
	baseURL := c.baseFor(channel)
	// 时间窗只进带窗端点的缓存键：biz 快照端点跨窗口共享同一份缓存。
	cacheKey := baseURL + "|" + ep.key
	if ep.windowed {
		cacheKey += "|" + window.cacheKey()
	}
	serve, call, owner := c.claim(cacheKey, ep)

	if !owner {
		if call != nil {
			select {
			case <-call.done:
				return call.data, call.err
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return serve.data, serve.err
	}

	// owner 带着可降级旧值（过 fresh TTL 或上次失败，但仍在 stale 窗内）：
	// 先把旧值返回给本次调用者，刷新放后台，页面不必为一次刷新干等。
	if len(serve.data) > 0 {
		result := serve.err
		if result == nil {
			// 数据已过新鲜期但没有失败记录：本次刷新结果未知，如实标注降级。
			result = errZcodeUsageStaleServe
		}
		go func() {
			refreshCtx, cancel := context.WithTimeout(context.Background(), zcodeUsageTimeout)
			defer cancel()
			data, err := c.upstream(refreshCtx, ep, window, token, baseURL)
			c.complete(cacheKey, call, data, err)
			c.store(cacheKey, data, err)
		}()
		return serve.data, result
	}

	data, err := c.upstream(ctx, ep, window, token, baseURL)
	c.complete(cacheKey, call, data, err)
	// 请求被下游取消或自身超时不落缓存：这是本次调用的状态，不是端点的。
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}
	c.store(cacheKey, data, err)
	return data, err
}

// claim 三选一：缓存命中 → (serve, nil, false)；共享既有单飞 →
// (零值, call, false)；否则登记本次单飞 → (可能带降级旧值, call, true)。
// 降级窗口 = 过 fresh TTL（或上次失败）但数据仍在 stale TTL 内，且上次
// 失败不是凭据被拒（401/1001 不降级：凭据失效必须暴露给操作者）。
func (c *zcodeUsageCache) claim(cacheKey string, ep zcodeUsageEndpoint) (serve zcodeUsageEntry, call *zcodeUsageCall, owner bool) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, ok := c.entries[cacheKey]
	if ok && entry.err == nil && now.Sub(entry.fetchedAt) < ep.cacheTTL {
		return entry, nil, false
	}
	// 降级窗口：有过好数据、已过新鲜期但仍在 stale 窗内，且失败不是凭据
	// 被拒（401/1001 不降级：凭据失效必须暴露给操作者）。旧值立即返回，
	// 刷新放后台；已有刷新在跑时直接回旧值而不加入等待——glm-usage 的
	// stale-while-revalidate 语义是旧值永远立即可用，刷新结果服务下一轮。
	if ok && len(entry.data) > 0 && now.Sub(entry.fetchedAt) >= ep.cacheTTL &&
		now.Sub(entry.fetchedAt) < zcodeUsageStaleTTL && !isZcodeUsageAuthError(entry.err) {
		if inflight, busy := c.inflight[cacheKey]; busy && now.Sub(inflight.started) < zcodeUsageSingleflightTTL {
			return entry, nil, false
		}
		refresh := &zcodeUsageCall{done: make(chan struct{}), started: now}
		c.inflight[cacheKey] = refresh
		return entry, refresh, true
	}
	if inflight, busy := c.inflight[cacheKey]; busy && now.Sub(inflight.started) < zcodeUsageSingleflightTTL {
		return zcodeUsageEntry{}, inflight, false
	}
	// 冷失败节流：上次失败且无旧值可降级时，重试窗内直接回失败、不进上游
	// ——错误照常返回给每次调用方（前端能看到），只是不拿 10 秒自动刷新
	// 去轰炸故障中的上游。
	if ok && entry.err != nil && len(entry.data) == 0 && now.Sub(entry.fetchedAt) < zcodeUsageFailureRetry {
		return entry, nil, false
	}
	fresh := &zcodeUsageCall{done: make(chan struct{}), started: now}
	c.inflight[cacheKey] = fresh
	return zcodeUsageEntry{}, fresh, true
}

// complete 唤醒等单飞的请求。等价结果之后按需落缓存（store）。
func (c *zcodeUsageCache) complete(cacheKey string, call *zcodeUsageCall, data json.RawMessage, err error) {
	call.data, call.err = data, err
	close(call.done)
	c.mu.Lock()
	defer c.mu.Unlock()
	// 只有仍是自己登记的条目才删：极端情况下条目已被下一轮 owner 覆盖。
	if current, ok := c.inflight[cacheKey]; ok && current == call {
		delete(c.inflight, cacheKey)
	}
}

const zcodeUsageCacheMaxEntries = 256

func (c *zcodeUsageCache) store(cacheKey string, data json.RawMessage, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	// 失败不覆盖最后一份好数据：glm-usage 的语义是旧值在整个 stale 窗内
	// 一直可读，直到某次成功刷新才被替换。仅当没有旧值时才落失败条目。
	if err != nil {
		if entry, ok := c.entries[cacheKey]; ok && len(entry.data) > 0 {
			c.entries[cacheKey] = zcodeUsageEntry{data: entry.data, fetchedAt: entry.fetchedAt, err: err}
			return
		}
	}
	c.entries[cacheKey] = zcodeUsageEntry{data: data, fetchedAt: now, err: err}
	// 淘汰超龄条目并兜底总条目上限，防止按小时和 days 组合的窗口键无限增长。
	if len(c.entries) > zcodeUsageCacheMaxEntries {
		for k, entry := range c.entries {
			if k != cacheKey && now.Sub(entry.fetchedAt) >= zcodeUsageStaleTTL {
				delete(c.entries, k)
			}
		}
		for len(c.entries) > zcodeUsageCacheMaxEntries {
			oldestKey := ""
			var oldestAt time.Time
			for k, entry := range c.entries {
				if k == cacheKey {
					continue
				}
				if oldestKey == "" || entry.fetchedAt.Before(oldestAt) {
					oldestKey = k
					oldestAt = entry.fetchedAt
				}
			}
			if oldestKey == "" {
				break
			}
			delete(c.entries, oldestKey)
		}
	}
}

// upstream 发起真正的上游请求。状态码优先于信封解析：4xx/5xx 是传输层
// 结论，信封 code 只是补充。
func (c *zcodeUsageCache) upstream(ctx context.Context, ep zcodeUsageEndpoint, window zcodeUsageWindow, token, baseURL string) (json.RawMessage, error) {
	values := url.Values{}
	if baseURL == "" {
		baseURL = c.baseURL
	}
	if ep.windowed {
		for key, value := range window.params() {
			values.Set(key, value)
		}
	}
	for key, value := range ep.extraParams {
		values.Set(key, value)
	}
	target := baseURL + ep.path
	if len(values) > 0 {
		target += "?" + values.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("zcode usage request: %w", err)
	}
	req.Header.Set("Authorization", token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("zcode usage 上游不可达: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("zcode usage 上游 HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, zcodeUsageMaxBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("zcode usage 读响应失败: %w", err)
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil, errors.New("zcode usage 上游返回空响应")
	}
	return decodeZcodeUsageEnvelope(body, ep.bizTolerant)
}

// zcodeUsageAuthError 标记「上游明确拒绝了凭据」（HTTP 200 信封 code
// 401/1001）。这类失败不允许降级旧值。
type zcodeUsageAuthError struct{ code int }

func (e *zcodeUsageAuthError) Error() string {
	return fmt.Sprintf("zcode usage 鉴权失败（code %d）：凭据可能已过期，请重新 login zcode", e.code)
}

func isZcodeUsageAuthError(err error) bool {
	var authErr *zcodeUsageAuthError
	return errors.As(err, &authErr)
}

func isZcodeUsageAuthErrorText(message string) bool {
	return strings.Contains(message, "zcode usage 鉴权失败")
}

// decodeZcodeUsageEnvelope 解开上游的 {"code":..,"data":..} 信封。
// glm-usage 实测：鉴权失败回 HTTP 200 + code 401/1001；成功 code 为 200 或
// 缺省。bizTolerant 时 data 缺省不是错误——biz 端点的 data 可能是列表、
// 布尔或整个缺省（glm-usage 返回 payload.get("data", payload)），回退整个
// 信封体交给前端按形状容忍渲染。
func decodeZcodeUsageEnvelope(body []byte, bizTolerant bool) (json.RawMessage, error) {
	var envelope struct {
		Code    *int            `json:"code"`
		Success *bool           `json:"success"`
		Message string          `json:"message"`
		Msg     string          `json:"msg"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("zcode usage 返回非 JSON 响应: %w", err)
	}
	if envelope.Code != nil && (*envelope.Code == 401 || *envelope.Code == 1001) {
		return nil, &zcodeUsageAuthError{code: *envelope.Code}
	}
	if (envelope.Success != nil && !*envelope.Success) || (envelope.Code != nil && *envelope.Code != 200) {
		message := envelope.Message
		if message == "" {
			message = envelope.Msg
		}
		if message == "" {
			if envelope.Code != nil {
				message = fmt.Sprintf("错误码 %d", *envelope.Code)
			} else {
				message = "success=false"
			}
		}
		return nil, fmt.Errorf("zcode usage 上游错误: %s", message)
	}
	if len(envelope.Data) == 0 {
		if bizTolerant {
			return json.RawMessage(body), nil
		}
		return nil, errors.New("zcode usage 响应缺少 data 字段")
	}
	return envelope.Data, nil
}

// ---------------------------------------------------------------------------
// 时间窗：上游只认 Asia/Shanghai 的 "YYYY-MM-DD HH:mm:ss"（固定 UTC+8，
// 无夏令时）。缺省窗口对齐到整点/整天，保证同一窗口内的反复请求共享缓存。
// ---------------------------------------------------------------------------

const zcodeUsageLocationOffset = 8 * time.Hour

type zcodeUsageWindow struct {
	startShanghai string
	endShanghai   string
	days          int
}

// resolveZcodeUsageWindow 解析 ?days=（1..366）。缺省 7 天；endTime 对齐
// 当前整点（上游是日粒度聚合，秒级边界只会让缓存键每秒一换），start 取
// end 前 days 天。
func resolveZcodeUsageWindow(now time.Time, daysParam string) (zcodeUsageWindow, error) {
	days := 7
	if daysParam != "" {
		parsed, err := strconv.Atoi(daysParam)
		if err != nil || parsed < 1 || parsed > 366 {
			return zcodeUsageWindow{}, errors.New("days 必须是 1-366 的整数")
		}
		days = parsed
	}
	shanghaiNow := now.UTC().Add(zcodeUsageLocationOffset)
	end := shanghaiNow.Truncate(time.Hour)
	start := end.AddDate(0, 0, -days)
	return zcodeUsageWindow{
		startShanghai: start.Format("2006-01-02 15:04:05"),
		endShanghai:   end.Format("2006-01-02 15:04:05"),
		days:          days,
	}, nil
}

func (w zcodeUsageWindow) params() map[string]string {
	return map[string]string{"startTime": w.startShanghai, "endTime": w.endShanghai}
}

func (w zcodeUsageWindow) cacheKey() string {
	return w.startShanghai + ".." + w.endShanghai
}

// ---------------------------------------------------------------------------
// HTTP handler：GET /v1/zcode/usage
// ---------------------------------------------------------------------------

// zcodeUsageResponse 是聚合响应。sections 的值原样透传上游 data
// （json.RawMessage），不做字段猜测；usage 的 data 内含 summary /
// modelSummaryList / xTime / modelDataList，前端按 glm-usage 同款逻辑渲染。
type zcodeUsageResponse struct {
	Range      zcodeUsageWindowMeta       `json:"range"`
	Sections   map[string]json.RawMessage `json:"sections"`
	Failures   []zcodeUsageFailure        `json:"failures"`
	Credential string                     `json:"credential,omitempty"`
}

type zcodeUsageWindowMeta struct {
	StartTime string `json:"start_time"`
	EndTime   string `json:"end_time"`
	Days      int    `json:"days"`
	Timezone  string `json:"timezone"`
}

type zcodeUsageFailure struct {
	Section string `json:"section"`
	Error   string `json:"error"`
}

// zcodeUsageShared 返回进程内用量缓存。懒初始化：测试可以直接构造
// Router{} 而不必经过 NewWithLogger。
func (r *Router) zcodeUsageShared() *zcodeUsageCache {
	r.zcodeUsageOnce.Do(func() { r.zcodeUsage = newZcodeUsageCache() })
	return r.zcodeUsage
}

// zcodeUsageHandler 服务 GET /v1/zcode/usage?days=7。四个上游端点并发拉取，
// 一块失败不影响其他块；全部失败时按失败形态选状态码（凭据问题 401，
// 其他 502）。
func (r *Router) zcodeUsageHandler(w http.ResponseWriter, q *http.Request) {
	window, err := resolveZcodeUsageWindow(time.Now(), q.URL.Query().Get("days"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error(), "invalid_days")
		return
	}
	// 页面请求不该被下游客户端的断开间接掐断刷新：脱离请求 ctx，只留超时。
	ctx, cancel := context.WithTimeout(context.WithoutCancel(q.Context()), zcodeUsageTimeout+2*time.Second)
	defer cancel()

	// 精确按渠道查找凭据（bigmodel 优先于 zai），不做跨渠道回退，
	// 避免把仅有的 zai 凭据错发到 bigmodel.cn。
	channel := ZcodeChannelBigmodel
	token := r.resolveExactZcodeAPIKey(ctx, channel)
	if token == "" {
		token = r.resolveExactZcodeAPIKey(ctx, ZcodeChannelZai)
		if token != "" {
			channel = ZcodeChannelZai
		}
	}
	if token == "" {
		writeJSONError(w, http.StatusServiceUnavailable, "没有可用的 ZCode 凭据，请先运行 login zcode", "zcode_credential_missing")
		return
	}

	type result struct {
		key  string
		data json.RawMessage
		err  error
	}
	results := make(chan result, len(zcodeUsageEndpoints))
	var wg sync.WaitGroup
	for _, ep := range zcodeUsageEndpoints {
		wg.Add(1)
		go func(ep zcodeUsageEndpoint) {
			defer wg.Done()
			data, err := r.zcodeUsageShared().fetch(ctx, ep, window, token, channel)
			results <- result{key: ep.key, data: data, err: err}
		}(ep)
	}
	wg.Wait()
	close(results)

	resp := zcodeUsageResponse{
		Range: zcodeUsageWindowMeta{
			StartTime: window.startShanghai,
			EndTime:   window.endShanghai,
			Days:      window.days,
			Timezone:  "Asia/Shanghai",
		},
		Sections:   map[string]json.RawMessage{},
		Failures:   []zcodeUsageFailure{},
		Credential: channel,
	}
	for res := range results {
		if res.err != nil {
			resp.Failures = append(resp.Failures, zcodeUsageFailure{Section: res.key, Error: res.err.Error()})
		}
		// 降级旧值同时携带数据与错误：数据照常进 sections，错误进 failures。
		if len(res.data) > 0 {
			resp.Sections[res.key] = res.data
		}
	}
	if len(resp.Sections) == 0 {
		status := http.StatusBadGateway
		for _, failure := range resp.Failures {
			if isZcodeUsageAuthErrorText(failure.Error) {
				status = http.StatusUnauthorized
				break
			}
		}
		writeJSONError(w, status, "ZCode 用量查询全部失败", "zcode_usage_unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(resp)
}
