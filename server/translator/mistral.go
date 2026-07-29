// Package translator 实现 OpenAI Chat Completions 与 Mistral Le Chat 协议之间的双向翻译。
//
// 协议要点（见 ../README.md 与 ../captures/sse-sample-pretty.txt）：
//
//	请求：POST https://chat.mistral.ai/api/chat，body 含 content[].text 与一堆固定字段，
//	     唯一身份字段 stableAnonymousIdentifier（任意 6 位即可，由 executor 注入）。
//	响应：text/event-stream，每行 "<len>:<json>"（len 是字节长度前缀），内容为
//	     tRPC superjson + JSON Patch 增量。最终答案在 type=="message" 的 patches 中
//	     path=="/contentChunks" 的 value[].text 里，每个 text 是新增 delta（不重复累积，
//	     已由 lechat-browser.js / lechat_client.py 实测验证）。
//
// 本包 init() 向 CLIProxyAPI 的默认 translator registry 注册两对翻译：
//  1. 请求方向：FormatOpenAI  -> mistral.chat
//  2. 响应方向：mistral.chat  -> FormatOpenAI   (stream + nonstream)
package translator

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	sdktr "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

// FMistral 是 Mistral Le Chat 的 provider 协议标识。
const FMistral sdktr.Format = "mistral.chat"

// 占位匿名 ID：请求翻译阶段拿不到 auth，executor 发送前会覆盖此字段。
const anonPlaceholder = "ANON_PLACEHOLDER"

// ============================================================================
// 请求翻译：OpenAI Chat Completions -> Mistral Le Chat
// ============================================================================

func init() {
	// 请求方向：openai -> mistral.chat
	// TranslateRequest(from,to) 查 requests[from][to]，故 Register(from=OpenAI, to=FMistral, reqFn)。
	sdktr.Register(sdktr.FormatOpenAI, FMistral, openAIToMistralReq, sdktr.ResponseTransform{})

	// 响应方向：mistral.chat -> openai
	// TranslateStream/TranslateNonStream(from=FMistral, to=FormatOpenAI) 查 responses[to][from]
	// = responses[FormatOpenAI][FMistral]，故注册时须 Register(from=FormatOpenAI, to=FMistral)。
	sdktr.Register(sdktr.FormatOpenAI, FMistral, nil, sdktr.ResponseTransform{
		Stream:    mistralToOpenAIStream,
		NonStream: mistralToOpenAINonStream,
	})
}

// openAIToMistralReq 把 OpenAI messages 合并成单条文本，嵌入 Mistral 固定请求体。
// 匿名 Le Chat 无会话续载能力（mode:"create" 每次新会话），故多轮历史以
// "[role] content" 分隔合并为一条用户文本，不向 Mistral 传历史消息。
func openAIToMistralReq(model string, raw []byte, stream bool) []byte {
	prompt := mergeMessagesToText(raw)

	body := map[string]any{
		"content":                []map[string]string{{"type": "text", "text": prompt}},
		"transcriptionsMetadata": []any{},
		"incognito":              false,
		"files":                  []any{},
		"features": []string{
			"beta-code-interpreter", "beta-imagegen",
			"beta-trampoline", "beta-websearch",
		},
		"integrations": []any{},
		"libraries":    []any{},
		"mode":         "create",
		"productType":  "chat",
		"boostMode":    false,
		"clientPromptData": map[string]string{
			"currentDate":  time.Now().Format("2006-01-02"),
			"userTimezone": "T+00:00 (UTC)",
		},
		"disabledFeatures":          []string{"memory-inference"},
		"stableAnonymousIdentifier": anonPlaceholder, // executor 发送前用真实 ID 覆盖
		"supportedTaskCallbacks":    supportedTaskCallbacks(),
	}
	out, err := json.Marshal(body)
	if err != nil {
		// 理论上不可达；回退原始 OpenAI 体以免请求彻底失败。
		return raw
	}
	return out
}

// mergeMessagesToText 抽取 OpenAI messages 并合并为带 role 前缀的单条文本。
// 支持 content 为 string 或 [{type:"text", text}] parts。
func mergeMessagesToText(raw []byte) string {
	var req struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &req); err != nil || len(req.Messages) == 0 {
		// 兜底：直接当单段文本。
		return gjsonGetString(raw, "messages.0.content")
	}

	var b strings.Builder
	for i, m := range req.Messages {
		if i > 0 {
			b.WriteString("\n\n")
		}
		text := extractContentText(m.Content)
		role := strings.TrimSpace(m.Role)
		if role == "" {
			role = "user"
		}
		fmt.Fprintf(&b, "[%s] %s", role, text)
	}
	return b.String()
}

// extractContentText 处理 content 既可能是 string 又可能是多模态 parts 数组的情况。
func extractContentText(content json.RawMessage) string {
	if len(content) == 0 {
		return ""
	}
	// string 形式
	var s string
	if err := json.Unmarshal(content, &s); err == nil {
		return s
	}
	// parts 数组形式：抽取 type=="text" 的 text 拼接
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(content, &parts); err == nil {
		var sb strings.Builder
		for _, p := range parts {
			if p.Type == "text" || p.Type == "" {
				sb.WriteString(p.Text)
			}
		}
		return sb.String()
	}
	return ""
}

func supportedTaskCallbacks() []string {
	return []string{
		"ask_user_question", "ask_user_confirmation", "enable_connector",
		"ask_retry_or_continue_rate_limit", "collect_workflow_input", "delegate_workflow_execution",
	}
}

// ============================================================================
// 响应翻译：Mistral Le Chat SSE -> OpenAI
// ============================================================================

// streamState 是 stream 翻译跨 chunk 复用的状态（放 sdk translator 的 param）。
type streamState struct {
	id       string // chatcmpl- 前缀
	created  int64  // 首块时确定的时间戳
	model    string // 优先原始 OpenAI 模型名，回退 executor 传入模型
	finished bool   // 是否已发 finish chunk
}

// newStreamState 初始化一次性的流头部信息。model 从 originalRequestRawJSON 取。
func newStreamState(originalReq, fallbackModel []byte) streamState {
	return streamState{
		id:      "chatcmpl-" + randomID(12),
		created: time.Now().Unix(),
		model:   resolveModel(originalReq, fallbackModel),
	}
}

// mistralToOpenAIStream 处理单行 Mistral SSE，返回需转发给客户端的 OpenAI chunk 数组。
// 每行格式 "<len>:<json>"；解析失败或非 message 行返回 nil（无输出）。
func mistralToOpenAIStream(_ context.Context, model string, originalReq, translatedReq, rawLine []byte, param *any) [][]byte {
	st, ok := (*param).(*streamState)
	if !ok || st == nil {
		st = newStreamStatePtr(originalReq, []byte(model))
		*param = st
	}

	payload, ok := splitLenPrefix(rawLine)
	if !ok || len(payload) == 0 {
		return nil
	}

	var obj struct {
		JSON struct {
			Type    string  `json:"type"`
			Patches []patch `json:"patches"`
		} `json:"json"`
	}
	if err := json.Unmarshal(payload, &obj); err != nil {
		return nil
	}
	// 上层 json 可能在 obj.json（superjson 包裹）；若 type 为空尝试 unwrap。
	evt := obj.JSON
	if evt.Type == "" {
		// 兼容未包裹的裸 json。
		var bare struct {
			Type    string  `json:"type"`
			Patches []patch `json:"patches"`
		}
		if err := json.Unmarshal(payload, &bare); err == nil {
			evt.Type, evt.Patches = bare.Type, bare.Patches
		}
	}
	if evt.Type != "message" {
		return nil
	}

	var out [][]byte
	for _, p := range evt.Patches {
		switch {
		case p.Path == "/contentChunks":
			// 整块替换：value 为 contentChunk 数组。
			for _, c := range parseContentChunks(p.Value) {
				if c.Type == "text" && c.Text != "" {
					out = append(out, st.contentChunk(c.Text))
				}
			}
		case strings.HasPrefix(p.Path, "/contentChunks/") && strings.HasSuffix(p.Path, "/text"):
			// 增量追加：value 为纯文本标量（op 通常为 append）。
			if s := parseScalarString(p.Value); s != "" {
				out = append(out, st.contentChunk(s))
			}
		case p.Path == "/generationStatus":
			if parseScalarString(p.Value) == "success" && !st.finished {
				out = append(out, st.finishChunk())
			}
		}
	}
	return out
}

// mistralToOpenAINonStream 聚合完整的 Mistral SSE 响应体为单个 OpenAI ChatCompletion JSON。
// raw 是 executor 全量读到的 upstream body（多行 SSE）。
func mistralToOpenAINonStream(_ context.Context, model string, originalReq, translatedReq, raw []byte, param *any) []byte {
	st, ok := (*param).(*streamState)
	if !ok || st == nil {
		st = newStreamStatePtr(originalReq, []byte(model))
		*param = st
	}

	var content strings.Builder
	for _, line := range splitLines(raw) {
		payload, ok := splitLenPrefix(line)
		if !ok || len(payload) == 0 {
			continue
		}
		var obj struct {
			JSON struct {
				Type    string  `json:"type"`
				Patches []patch `json:"patches"`
			} `json:"json"`
		}
		if err := json.Unmarshal(payload, &obj); err != nil {
			// 尝试裸 json。
			var bare struct {
				Type    string  `json:"type"`
				Patches []patch `json:"patches"`
			}
			if err2 := json.Unmarshal(payload, &bare); err2 != nil {
				continue
			}
			obj.JSON.Type, obj.JSON.Patches = bare.Type, bare.Patches
		}
		if obj.JSON.Type != "message" {
			continue
		}
		for _, p := range obj.JSON.Patches {
			switch {
			case p.Path == "/contentChunks":
				for _, c := range parseContentChunks(p.Value) {
					if c.Type == "text" {
						content.WriteString(c.Text)
					}
				}
			case strings.HasPrefix(p.Path, "/contentChunks/") && strings.HasSuffix(p.Path, "/text"):
				if s := parseScalarString(p.Value); s != "" {
					content.WriteString(s)
				}
			}
		}
	}

	resp := map[string]any{
		"id":      st.id,
		"object":  "chat.completion",
		"created": st.created,
		"model":   st.model,
		"choices": []map[string]any{
			{
				"index": 0,
				"message": map[string]string{
					"role":    "assistant",
					"content": content.String(),
				},
				"finish_reason": "stop",
			},
		},
	}
	b, _ := json.Marshal(resp)
	return b
}

// ---- OpenAI chunk 辅助 ----

func (s *streamState) contentChunk(text string) []byte {
	c := openAIChunk(s.id, s.created, s.model, map[string]string{"content": text}, false)
	b, _ := json.Marshal(c)
	return []byte(strings.TrimSpace(string(b)))
}

func (s *streamState) finishChunk() []byte {
	s.finished = true
	c := openAIChunk(s.id, s.created, s.model, map[string]string{}, true)
	b, _ := json.Marshal(c)
	return []byte(strings.TrimSpace(string(b)))
}

// openAIChunk 构造一个 chat.completion.chunk 对象。finish=true 时 finish_reason 为 "stop"。
func openAIChunk(id string, created int64, model string, delta map[string]string, finish bool) map[string]any {
	choice := map[string]any{
		"index":         0,
		"delta":         delta,
		"finish_reason": nil,
	}
	if finish {
		choice["finish_reason"] = "stop"
	}
	return map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []map[string]any{choice},
	}
}

// ============================================================================
// SSE 行解析辅助
// ============================================================================

// patch 描述 JSON Patch 中的一个操作。
// Value 统一保留为原始 JSON，按 path 延迟判别：/contentChunks 期望数组，
// /generationStatus 期望字符串。这样可避免对一种形态硬解析导致另一种丢失。
type patch struct {
	Op    string          `json:"op"`
	Path  string          `json:"path"`
	Value json.RawMessage `json:"value"`
}

// contentChunk 是 /contentChunks 数组中的单项。
type contentChunk struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// splitLenPrefix 切 "<len>:<json>" 的长度前缀，返回 payload（含 null）。
// 失败（无冒号 / 空行）返回 ok=false。
func splitLenPrefix(line []byte) ([]byte, bool) {
	s := strings.TrimSpace(string(line))
	if s == "" {
		return nil, false
	}
	idx := strings.IndexByte(s, ':')
	if idx < 0 {
		return nil, false
	}
	return []byte(s[idx+1:]), true
}

// splitLines 按换行切分，去空行。
func splitLines(data []byte) [][]byte {
	parts := strings.Split(string(data), "\n")
	out := make([][]byte, 0, len(parts))
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			out = append(out, []byte(p))
		}
	}
	return out
}

// resolveModel 优先用原始 OpenAI 请求里的 model，否则回退 fallbackModel 字符串。
func resolveModel(originalReq, fallbackModel []byte) string {
	if m := strings.TrimSpace(gjsonGetString(originalReq, "model")); m != "" {
		return m
	}
	return strings.TrimSpace(string(fallbackModel))
}

// newStreamStatePtr 构造指针形式的 streamState。
func newStreamStatePtr(originalReq, fallbackModel []byte) *streamState {
	s := newStreamState(originalReq, fallbackModel)
	return &s
}

// randomID 生成 n 个 hex 字符的随机 ID 前缀。
func randomID(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)[:n]
}

// parseContentChunks 从 patch.value（RawMessage）解析 contentChunks 数组。
// 仅保留 type=="text" 项；解析失败返回 nil。
func parseContentChunks(raw json.RawMessage) []contentChunk {
	var chunks []contentChunk
	if err := json.Unmarshal(raw, &chunks); err != nil {
		return nil
	}
	return chunks
}

// parseScalarString 从 patch.value（RawMessage）解析一个裸字符串标量。
// 用于 /generationStatus 的 "success" 判定。
func parseScalarString(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

// gjsonGetString 是一个最小化的字符串提取（避免对 gjson 产生硬依赖：
// 只需 originalReq 里顶层 "model" / "messages.0.content"）。
// 若无此包，回退空串。这里用 encoding/json 实现。
func gjsonGetString(raw []byte, path string) string {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return ""
	}
	// 仅支持 "model" 与 "messages.0.content" 两种用法。
	switch path {
	case "model":
		if v, ok := top["model"]; ok {
			var s string
			if json.Unmarshal(v, &s) == nil {
				return s
			}
		}
	case "messages.0.content":
		if v, ok := top["messages"]; ok {
			var arr []struct {
				Content json.RawMessage `json:"content"`
			}
			if json.Unmarshal(v, &arr) == nil && len(arr) > 0 {
				return extractContentText(arr[0].Content)
			}
		}
	}
	return ""
}
