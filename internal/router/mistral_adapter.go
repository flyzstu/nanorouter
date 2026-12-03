package router

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"io"
	"runtime"
	"strings"

	json "github.com/goccy/go-json"
)

// Mistral 的 chat completions 与 OpenAI 规范存在四类偏差：
//  1. assistant content 可能是 parts 数组，thinking 部分混在其中；
//  2. 流式 chunk 带私有字段 p，usage 内联在最后一个内容帧且不会补
//     choices:[] 独立帧，即使请求了 stream_options.include_usage；
//  3. 错误体是扁平对象，而不是 {"error": {...}} 信封；
//  4. temperature=0 表示贪心采样，此时上游要求 top_p 必须为 1，否则
//     直接 400（error code 3054），而 OpenAI 客户端通常只发 temperature。
//
// 本文件只在候选显式配置 mistral_compat 时介入，且只改写响应方向；
// 请求方向唯一的介入是第 4 条：补 top_p，不动温度语义、凭据与故障切换。

var mistralCompletionFields = map[string]bool{
	"id": true, "object": true, "created": true, "model": true,
	"choices": true, "usage": true, "system_fingerprint": true,
	"service_tier": true, "error": true,
}

var mistralChoiceFields = map[string]bool{
	"index": true, "message": true, "delta": true,
	"finish_reason": true, "logprobs": true,
}

var mistralMessageFields = map[string]bool{
	"role": true, "content": true, "name": true, "tool_calls": true,
	"function_call": true, "refusal": true, "audio": true,
	"annotations": true, "reasoning_content": true,
}

var mistralDeltaFields = map[string]bool{
	"role": true, "content": true, "tool_calls": true, "function_call": true,
	"refusal": true, "audio": true, "reasoning_content": true,
}

// normalizeMistralCompletion 把非流式 Mistral chat completion 规整为
// OpenAI 形状；非 chat completion（错误对象等）原样返回。
func normalizeMistralCompletion(body []byte) ([]byte, error) {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return body, nil
	}
	if stringValue(raw["object"]) != "chat.completion" {
		return body, nil
	}
	out := make(map[string]any, len(raw))
	for key, value := range raw {
		if mistralCompletionFields[key] {
			out[key] = value
		}
	}
	if choices, ok := raw["choices"].([]any); ok {
		normalized := make([]any, len(choices))
		for i, rawChoice := range choices {
			choice, _ := rawChoice.(map[string]any)
			normalized[i] = normalizeMistralChoice(choice)
		}
		out["choices"] = normalized
	}
	return json.Marshal(out)
}

func normalizeMistralChoice(choice map[string]any) map[string]any {
	out := make(map[string]any, len(choice))
	for key, value := range choice {
		if mistralChoiceFields[key] {
			out[key] = value
		}
	}
	if message, ok := choice["message"].(map[string]any); ok {
		out["message"] = normalizeMistralMessage(message)
	}
	return out
}

func normalizeMistralMessage(message map[string]any) map[string]any {
	out := make(map[string]any, len(message)+1)
	for key, value := range message {
		if mistralMessageFields[key] {
			out[key] = value
		}
	}
	if _, ok := message["content"]; ok {
		text, reasoning := mistralSplitContent(message["content"])
		if text == "" {
			// OpenAI 对没有可见文本的 assistant 消息使用 null，
			// 只有 thinking 内容时不应伪造空字符串回答。
			out["content"] = nil
		} else {
			out["content"] = text
		}
		if reasoning != "" {
			out["reasoning_content"] = reasoning
		}
	}
	if calls, ok := message["tool_calls"].([]any); ok {
		// 非流式 message 的 tool_calls 没有 index 字段。
		out["tool_calls"] = normalizeMistralToolCalls(calls, false)
	}
	return out
}

func normalizeMistralDelta(delta map[string]any) map[string]any {
	out := make(map[string]any, len(delta)+1)
	for key, value := range delta {
		if mistralDeltaFields[key] {
			out[key] = value
		}
	}
	text, reasoning := mistralSplitContent(delta["content"])
	if _, ok := delta["content"]; ok {
		out["content"] = text
	}
	if reasoning != "" {
		out["reasoning_content"] = reasoning
	}
	if calls, ok := delta["tool_calls"].([]any); ok {
		// 流式 delta 的 tool_calls 依赖 index 拼装，必须保留。
		out["tool_calls"] = normalizeMistralToolCalls(calls, true)
	}
	return out
}

func normalizeMistralToolCalls(calls []any, keepIndex bool) []any {
	out := make([]any, 0, len(calls))
	for _, rawCall := range calls {
		call, ok := rawCall.(map[string]any)
		if !ok {
			continue
		}
		clean := make(map[string]any, 4)
		for _, key := range []string{"id", "type", "function", "index"} {
			if key == "index" && !keepIndex {
				continue
			}
			if value, exists := call[key]; exists {
				clean[key] = value
			}
		}
		if function, ok := call["function"].(map[string]any); ok {
			cleanFunction := make(map[string]any, 2)
			for _, key := range []string{"name", "arguments"} {
				if value, exists := function[key]; exists {
					cleanFunction[key] = value
				}
			}
			clean["function"] = cleanFunction
		}
		out = append(out, clean)
	}
	return out
}

// mistralSplitContent 把 content（字符串或 parts 数组）拆成可见文本与
// thinking 文本。parts 中非 thinking 的 text 累加为回答，thinking 部分
// 单独返回，供调用方写入 reasoning_content。
func mistralSplitContent(content any) (text, reasoning string) {
	switch value := content.(type) {
	case string:
		return value, ""
	case []any:
		var textBuilder, reasoningBuilder strings.Builder
		for _, rawPart := range value {
			part, ok := rawPart.(map[string]any)
			if !ok {
				if s, ok := rawPart.(string); ok {
					textBuilder.WriteString(s)
				}
				continue
			}
			if stringValue(part["type"]) == "thinking" {
				thinking := mistralThinkingText(part["thinking"])
				if thinking == "" {
					thinking = stringValue(part["text"])
				}
				reasoningBuilder.WriteString(thinking)
				continue
			}
			textBuilder.WriteString(stringValue(part["text"]))
		}
		return textBuilder.String(), reasoningBuilder.String()
	}
	return "", ""
}

func mistralThinkingText(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case []any:
		var builder strings.Builder
		for _, raw := range typed {
			if part, ok := raw.(map[string]any); ok {
				builder.WriteString(stringValue(part["text"]))
			}
		}
		return builder.String()
	}
	return ""
}

// mistralErrorToOpenAI 把 Mistral 的扁平错误体包装成 OpenAI 信封。
// 非 Mistral 形状（已带 error 字段或其他 JSON）原样返回。
func mistralErrorToOpenAI(body []byte) []byte {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return body
	}
	if _, ok := raw["error"]; ok {
		return body
	}
	if stringValue(raw["object"]) != "error" {
		return body
	}
	inner := map[string]any{
		"message": stringValue(raw["message"]),
		"type":    stringValue(raw["type"]),
	}
	if value, ok := raw["param"]; ok {
		inner["param"] = value
	}
	if value, ok := raw["code"]; ok {
		inner["code"] = value
	}
	converted, err := json.Marshal(map[string]any{"error": inner})
	if err != nil {
		return body
	}
	return converted
}

// streamWantsUsage 判断下游是否请求了 stream_options.include_usage。
func streamWantsUsage(payload map[string]any) bool {
	if streamed, _ := payload["stream"].(bool); !streamed {
		return false
	}
	options, _ := payload["stream_options"].(map[string]any)
	if options == nil {
		return false
	}
	include, _ := options["include_usage"].(bool)
	return include
}

// mistralSSEAdapter 包装上游 SSE 响应体：逐帧剥离私有字段并把 content
// parts 折成 delta.content / delta.reasoning_content；捕获内联 usage，
// 请求了 include_usage 时在 [DONE] 前补一个标准 choices:[] usage 帧。
type mistralSSEAdapter struct {
	source       io.Reader
	reader       *bufio.Reader
	out          bytes.Buffer
	includeUsage bool
	usage        Usage
	usageRaw     map[string]any
	id           string
	model        string
	created      int64
	finished     bool
	finishReason string
	inBandErr    *streamInBandError
	err          error
}

func newMistralSSEAdapter(source io.Reader, includeUsage bool) *mistralSSEAdapter {
	return &mistralSSEAdapter{
		source:       source,
		reader:       acquireSSEReader(source),
		includeUsage: includeUsage,
		usage:        Usage{Source: "unavailable"},
	}
}

func (a *mistralSSEAdapter) Read(p []byte) (int, error) {
	for a.out.Len() == 0 {
		if a.finished {
			return 0, io.EOF
		}
		if a.err != nil {
			return 0, a.err
		}
		a.fill()
	}
	return a.out.Read(p)
}

func (a *mistralSSEAdapter) Close() error {
	if a.reader != nil {
		releaseSSEReader(a.reader)
		a.reader = nil
	}
	if closer, ok := a.source.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// Usage 返回观测到的上游 usage；没有 usage 时为 unavailable，
// 由调用方决定是否回退到流内旁路采集的结果。finish_reason 独立于 usage
// 帧存在，调用方合并时保留。
func (a *mistralSSEAdapter) Usage() Usage {
	if a.usage.Source != "upstream" {
		return Usage{Source: "unavailable", FinishReason: a.finishReason}
	}
	a.usage.FinishReason = a.finishReason
	return a.usage
}

// StreamError 返回适配前在原始上游帧中观测到的流内错误（保留原始 raw_status_code）。
func (a *mistralSSEAdapter) StreamError() *streamInBandError {
	return a.inBandErr
}

func (a *mistralSSEAdapter) fill() {
	line, err := readSSELine(a.reader, maxUpstreamResponseBody)
	if len(line) > 0 {
		trimmed := bytes.TrimSpace(line)
		if bytes.HasPrefix(trimmed, []byte("data:")) {
			a.handleData(bytes.TrimSpace(trimmed[len("data:"):]))
		}
	}
	if err != nil {
		if err == io.EOF {
			a.finish()
			a.finished = true
			return
		}
		a.err = err
	}
}

func (a *mistralSSEAdapter) handleData(payload []byte) {
	if bytes.Equal(payload, []byte("[DONE]")) {
		a.finish()
		a.writeRaw([]byte("[DONE]"))
		a.finished = true
		return
	}
	var chunk map[string]any
	if err := json.Unmarshal(payload, &chunk); err != nil {
		a.writeRaw(payload)
		return
	}
	object := stringValue(chunk["object"])
	if object != "chat.completion.chunk" {
		if inBand := detectStreamInBandError(chunk); inBand != nil && a.inBandErr == nil {
			a.inBandErr = inBand
		}
		if object == "error" {
			// Mistral 流内扁平错误体规整为 OpenAI {"error": {...}} 信封，
			// 便于 OpenAI SDK、mistral-vibe 与 streamChatAsResponses 统一识别。
			a.writeRaw(mistralErrorToOpenAI(payload))
			return
		}
		// 其余错误帧与未知事件不是 chat chunk，保持原样避免损坏语义。
		a.writeRaw(payload)
		return
	}
	a.capture(chunk)
	normalized := make(map[string]any, len(chunk))
	for key, value := range chunk {
		if mistralChunkFields[key] {
			normalized[key] = value
		}
	}
	if choices, ok := chunk["choices"].([]any); ok {
		streamed := make([]any, len(choices))
		for i, rawChoice := range choices {
			choice, _ := rawChoice.(map[string]any)
			clean := make(map[string]any, len(choice))
			for key, value := range choice {
				if mistralChoiceFields[key] {
					clean[key] = value
				}
			}
			if delta, ok := choice["delta"].(map[string]any); ok {
				clean["delta"] = normalizeMistralDelta(delta)
			}
			streamed[i] = clean
		}
		normalized["choices"] = streamed
	}
	encoded, err := json.Marshal(normalized)
	if err != nil {
		a.writeRaw(payload)
		return
	}
	a.writeRaw(encoded)
}

var mistralChunkFields = map[string]bool{
	"id": true, "object": true, "created": true, "model": true,
	"choices": true, "system_fingerprint": true, "service_tier": true,
}

func (a *mistralSSEAdapter) capture(chunk map[string]any) {
	if id := stringValue(chunk["id"]); id != "" {
		a.id = id
	}
	if model := stringValue(chunk["model"]); model != "" {
		a.model = model
	}
	if created := number(chunk["created"]); created != 0 {
		a.created = created
	}
	if finish := finishReasonFromChunk(chunk); finish != "" {
		a.finishReason = finish
	}
	if rawUsage, ok := chunk["usage"].(map[string]any); ok {
		a.usageRaw = rawUsage
		if usage := usageFromMap(map[string]any{"usage": rawUsage}); usage.Source == "upstream" {
			a.usage = usage
		}
	}
}

// finish 在流结束时补发标准 usage 尾帧；无论是否补发，都只执行一次。
func (a *mistralSSEAdapter) finish() {
	if a.finished {
		return
	}
	a.finished = true
	if !a.includeUsage || a.usage.Source != "upstream" {
		return
	}
	total := a.usage.Total
	if total == 0 {
		total = a.usage.Prompt + a.usage.Completion
	}
	usage := map[string]any{
		"prompt_tokens":     a.usage.Prompt,
		"completion_tokens": a.usage.Completion,
		"total_tokens":      total,
	}
	for _, key := range []string{"prompt_tokens_details", "completion_tokens_details"} {
		if details, ok := a.usageRaw[key]; ok {
			usage[key] = details
		}
	}
	id := a.id
	if id == "" {
		id = "chatcmpl-mistral"
	}
	chunk := map[string]any{
		"id": id, "object": "chat.completion.chunk",
		"created": a.created, "model": a.model,
		"choices": []any{}, "usage": usage,
	}
	encoded, err := json.Marshal(chunk)
	if err != nil {
		return
	}
	a.writeRaw(encoded)
}

func (a *mistralSSEAdapter) writeRaw(payload []byte) {
	a.out.WriteString("data: ")
	a.out.Write(payload)
	a.out.WriteString("\n\n")
}

// normalizeMistralSampling 补齐 Mistral 的贪心采样约束：temperature=0 即贪心
// 采样，上游要求 top_p 必须为 1，否则 400（code 3054）。客户端只发
// temperature=0 时补上 top_p=1；显式指定 top_p 的请求不动，非 0 温度也不动。
func normalizeMistralSampling(payload map[string]any) {
	if _, ok := payload["top_p"]; ok {
		return
	}
	if !isZeroNumber(payload["temperature"]) {
		return
	}
	payload["top_p"] = 1
}

func isZeroNumber(v any) bool {
	switch n := v.(type) {
	case float64:
		return n == 0
	case float32:
		return n == 0
	case int:
		return n == 0
	case int64:
		return n == 0
	case json.Number:
		f, err := n.Float64()
		return err == nil && f == 0
	}
	return false
}

func mistralVibePlatformOS() string {
	switch runtime.GOOS {
	case "windows", "darwin", "linux":
		return runtime.GOOS
	default:
		return runtime.GOOS
	}
}

func mistralVibePlatformArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "arm64"
	case "386":
		return "i386"
	default:
		return runtime.GOARCH
	}
}

func mistralVibeUUIDFromBytes(b [16]byte) string {
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func mistralVibeRandomUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		sum := sha256.Sum256([]byte(newID()))
		copy(b[:], sum[:16])
	}
	return mistralVibeUUIDFromBytes(b)
}

// mistralVibeSessionIDFor 解析本次 Mistral Vibe 请求的 session_id：
// 优先复用下游传入的会话标识；未传时按首轮 user 消息内容稳定派生 UUIDv4，
// 确保同一对话的多轮请求与 x-affinity 保持一致。
func mistralVibeSessionIDFor(payload map[string]any, incomingSessionID string) string {
	if s := strings.TrimSpace(incomingSessionID); s != "" {
		return s
	}
	messages, _ := payload["messages"].([]any)
	seed := zcodeConversationSeed(messages)
	if seed == "" || seed == "{}" {
		return mistralVibeRandomUUID()
	}
	sum := sha256.Sum256([]byte("mistral-vibe-session\x00" + seed))
	var b [16]byte
	copy(b[:], sum[:16])
	return mistralVibeUUIDFromBytes(b)
}

// mistralVibeCallType 对齐 vibe/app_server/_completion_attribution.py：
// 末条消息是 tool 结果时视作工具循环的二次调用，其余归为 main_call。
func mistralVibeCallType(payload map[string]any) string {
	messages, _ := payload["messages"].([]any)
	if len(messages) > 0 {
		if last, ok := messages[len(messages)-1].(map[string]any); ok {
			if role, _ := last["role"].(string); role == "tool" {
				return "secondary_call"
			}
		}
	}
	return "main_call"
}

// applyMistralVibeMetadata 向 Chat Completions 请求体写入 Mistral Vibe 官方
// 第一方归因字段（call_source: "vibe_code" 等）。上游校验 metadata 仅接受字符串值，
// 合并下游既有 metadata 时会丢弃非字符串字段并让 Vibe 归因字段优先。
func applyMistralVibeMetadata(payload map[string]any, incomingSessionID string) string {
	sessionID := mistralVibeSessionIDFor(payload, incomingSessionID)
	meta := make(map[string]any, 13)
	if existing, ok := payload["metadata"].(map[string]any); ok {
		for k, v := range existing {
			if s, ok := v.(string); ok {
				meta[k] = s
			}
		}
	}
	meta["os"] = mistralVibePlatformOS()
	meta["arch"] = mistralVibePlatformArch()
	if osVer := zcodeOSVersion(); osVer != "" {
		meta["os_version"] = osVer
	}
	meta["version"] = MistralVibeVersion
	meta["agent_entrypoint"] = "cli"
	meta["agent_version"] = MistralVibeVersion
	meta["client_name"] = "vibe_rs"
	meta["client_version"] = MistralVibeVersion
	meta["session_id"] = sessionID
	meta["call_type"] = mistralVibeCallType(payload)
	meta["call_source"] = "vibe_code"
	meta["host_kind"] = "local"
	meta["message_id"] = mistralVibeRandomUUID()
	payload["metadata"] = meta
	return sessionID
}

func mistralVibePayloadSessionID(payload map[string]any) string {
	if payload == nil {
		return ""
	}
	meta, ok := payload["metadata"].(map[string]any)
	if !ok {
		return ""
	}
	sid, _ := meta["session_id"].(string)
	return strings.TrimSpace(sid)
}
