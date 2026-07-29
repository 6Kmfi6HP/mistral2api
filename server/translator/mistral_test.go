package translator

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// goldenSSERaw 是 captures/sse-sample-pretty.txt 的逐行内容（"What is 1+1?" -> "Two"）。
// 这里内联以保持自包含，避免单测依赖项目其它目录文件。
var goldenSSERaw = []byte(strings.Join([]string{
	`15:{"json":{"type":"bootstrap","canvas":[],"chat":{"id":"020c0819","title":"New chat","productType":"chat"},"messages":[{"role":"user","content":"What is 1+1? One word answer.","generationStatus":"success"}]},"meta":{"v":1}}`,
	`16:{"json":{"disclaimers":[]}}`,
	`15:{"json":{"type":"message","messageId":"68efd222","patches":[{"op":"replace","path":"/","value":{"role":"assistant","content":"","generationStatus":"in-progress"}}]}}`,
	`15:{"json":{"type":"message","messageId":"68efd222","patches":[{"op":"replace","path":"/contentChunks","value":[{"type":"text","text":"Two","_context":null}]}]}}`,
	`15:{"json":{"type":"message","messageId":"68efd222","patches":[{"op":"replace","path":"/generationStatus","value":"success"}]}}`,
	`8:null`,
	`15:{"json":{"type":"message","messageId":"62a08a58","patches":[{"op":"replace","path":"/moderationCategory","value":"safe"}]}}`,
	"",
}, "\n"))

func TestSplitLenPrefix(t *testing.T) {
	cases := []struct {
		in     string
		want   string
		wantOk bool
	}{
		{`15:{"json":{}}`, `{"json":{}}`, true},
		{`8:null`, `null`, true},
		{``, ``, false},
		{`noColon`, ``, false},
	}
	for _, c := range cases {
		got, ok := splitLenPrefix([]byte(c.in))
		if ok != c.wantOk {
			t.Errorf("splitLenPrefix(%q) ok=%v want %v", c.in, ok, c.wantOk)
			continue
		}
		if ok && string(got) != c.want {
			t.Errorf("splitLenPrefix(%q) payload=%q want %q", c.in, got, c.want)
		}
	}
}

func TestMistralToOpenAIStream(t *testing.T) {
	ctx := context.Background()
	var param any
	origReq := []byte(`{"model":"mistral-lechat"}`)

	var sawFirst, sawFinish bool
	var textSeen []string
	for _, line := range splitLines(goldenSSERaw) {
		chunks := mistralToOpenAIStream(ctx, "", origReq, nil, line, &param)
		for _, c := range chunks {
			sawFirst = true
			var obj map[string]any
			if err := json.Unmarshal(c, &obj); err != nil {
				t.Fatalf("non-json chunk %q: %v", c, err)
			}
			if obj["object"] != "chat.completion.chunk" {
				t.Errorf("unexpected object=%v", obj["object"])
			}
			choices := obj["choices"].([]any)
			choice := choices[0].(map[string]any)
			delta := choice["delta"].(map[string]any)
			if fr, has := choice["finish_reason"]; has && fr != nil {
				if fr != "stop" {
					t.Errorf("finish_reason=%v want stop", fr)
				}
				sawFinish = true
			} else if content, ok := delta["content"].(string); ok && content != "" {
				textSeen = append(textSeen, content)
			}
		}
	}
	if !sawFirst {
		t.Fatal("expected at least one OpenAI chunk")
	}
	if !sawFinish {
		t.Error("expected a finish chunk with finish_reason=stop")
	}
	joined := strings.Join(textSeen, "")
	if joined != "Two" {
		t.Errorf("delta content=%q want %q", joined, "Two")
	}
}

func TestMistralToOpenAIStreamMultipleDeltas(t *testing.T) {
	// 验证多个 /contentChunks 文本块各自产生一个 delta chunk。
	lines := [][]byte{
		[]byte(`15:{"json":{"type":"message","messageId":"m","patches":[{"op":"replace","path":"/contentChunks","value":[{"type":"text","text":"Hello"},{"type":"text","text":" world"}]}]}}`),
		[]byte(`15:{"json":{"type":"message","messageId":"m","patches":[{"op":"replace","path":"/contentChunks","value":[{"type":"text","text":"!"}]}]}}`),
		[]byte(`15:{"json":{"type":"message","messageId":"m","patches":[{"op":"replace","path":"/generationStatus","value":"success"}]}}`),
	}
	ctx := context.Background()
	var param any
	var got []string
	var finishCount int
	for _, line := range lines {
		for _, c := range mistralToOpenAIStream(ctx, "", []byte(`{"model":"x"}`), nil, line, &param) {
			var obj map[string]any
			if json.Unmarshal(c, &obj) != nil {
				continue
			}
			choice := obj["choices"].([]any)[0].(map[string]any)
			if fr, ok := choice["finish_reason"]; ok && fr != nil {
				finishCount++
				continue
			}
			delta := choice["delta"].(map[string]any)
			if s, ok := delta["content"].(string); ok {
				got = append(got, s)
			}
		}
	}
	if strings.Join(got, "") != "Hello world!" {
		t.Errorf("joined deltas=%q want %q", strings.Join(got, ""), "Hello world!")
	}
	if finishCount != 1 {
		t.Errorf("finish chunks=%d want 1 (no duplicate)", finishCount)
	}
}

func TestMistralToOpenAINonStream(t *testing.T) {
	ctx := context.Background()
	var param any
	out := mistralToOpenAINonStream(ctx, "mistral-lechat", []byte(`{"model":"mistral-lechat"}`), nil, goldenSSERaw, &param)

	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("nonstream not json: %v", err)
	}
	if obj["object"] != "chat.completion" {
		t.Errorf("object=%v want chat.completion", obj["object"])
	}
	if obj["model"] != "mistral-lechat" {
		t.Errorf("model=%v want mistral-lechat", obj["model"])
	}
	choice := obj["choices"].([]any)[0].(map[string]any)
	msg := choice["message"].(map[string]any)
	if msg["role"] != "assistant" {
		t.Errorf("role=%v want assistant", msg["role"])
	}
	if msg["content"] != "Two" {
		t.Errorf("content=%v want Two", msg["content"])
	}
	if choice["finish_reason"] != "stop" {
		t.Errorf("finish_reason=%v want stop", choice["finish_reason"])
	}
}

func TestOpenAIToMistralReq(t *testing.T) {
	in := []byte(`{"model":"mistral-lechat","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"}]}`)
	out := openAIToMistralReq("mistral-lechat", in, false)

	var body map[string]any
	if err := json.Unmarshal(out, &body); err != nil {
		t.Fatalf("request not json: %v", err)
	}
	if body["mode"] != "create" {
		t.Errorf("mode=%v want create", body["mode"])
	}
	if body["stableAnonymousIdentifier"] != anonPlaceholder {
		t.Errorf("anon placeholder not set")
	}
	// content 数组首项 text 应包含合并后的两段消息。
	content := body["content"].([]any)[0].(map[string]any)
	text := content["text"].(string)
	if !strings.Contains(text, "[system] be brief") || !strings.Contains(text, "[user] hi") {
		t.Errorf("merged text missing role prefixes: %q", text)
	}
}

// realSSERaw 是 2026-07-29 实测从 chat.mistral.ai 抓取的真实匿名聊天 SSE
// （body 同 translator 生成的 schema，浏览器内 fetch 返回 200）。
// 问题 "What is 2+2?"，答案 "4"（在 /contentChunks value[0].text）。
// 与 goldenSSERaw（手工构造）互补，验证解析器在真实生产流（含 op:"replace" path:"/"
// 整体替换行、bootstrap、moderationCategory 行等）下仍能正确抽取答案。
var realSSERaw = []byte(strings.Join([]string{
	`15:{"json":{"type":"bootstrap","canvas":[],"chat":{"id":"cac689f9","title":"New chat","productType":"chat"},"messages":[{"role":"user","content":"What is 2+2? Reply with just the number, one digit.","generationStatus":"success"}]},"meta":{"v":1}}`,
	`16:{"json":{"disclaimers":[]}}`,
	`15:{"json":{"type":"message","messageId":"b4d6f7fc","messageVersion":0,"patches":[{"op":"replace","path":"/","value":{"role":"assistant","content":"","contentChunks":null,"generationStatus":"in-progress"}}]}}`,
	`15:{"json":{"type":"message","messageId":"b4d6f7fc","messageVersion":0,"patches":[{"op":"replace","path":"/contentChunks","value":[{"type":"text","text":"4","_context":null}]}]}}`,
	`15:{"json":{"type":"message","messageId":"b4d6f7fc","messageVersion":0,"patches":[{"op":"replace","path":"/generationStatus","value":"success"}]}}`,
	`8:null`,
	`15:{"json":{"type":"message","messageId":"83ec2cf0","messageVersion":0,"patches":[{"op":"replace","path":"/moderationCategory","value":"safe"}]}}`,
	"",
}, "\n"))

// TestParseRealCaptureNonStream 用真实生产 SSE 样本验证非流式解析产出正确答案。
func TestParseRealCaptureNonStream(t *testing.T) {
	ctx := context.Background()
	var param any
	out := mistralToOpenAINonStream(ctx, "mistral-lechat", []byte(`{"model":"mistral-lechat"}`), nil, realSSERaw, &param)

	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("nonstream not json: %v", err)
	}
	choice := obj["choices"].([]any)[0].(map[string]any)
	msg := choice["message"].(map[string]any)
	if msg["content"] != "4" {
		t.Errorf("real capture content=%v want 4", msg["content"])
	}
	if choice["finish_reason"] != "stop" {
		t.Errorf("finish_reason=%v want stop", choice["finish_reason"])
	}
}

// TestParseRealCaptureStream 用真实生产 SSE 样本验证流式解析产出单 delta + finish。
func TestParseRealCaptureStream(t *testing.T) {
	ctx := context.Background()
	var param any
	var deltas []string
	var finishes int
	for _, line := range splitLines(realSSERaw) {
		for _, c := range mistralToOpenAIStream(ctx, "", []byte(`{"model":"mistral-lechat"}`), nil, line, &param) {
			var obj map[string]any
			if json.Unmarshal(c, &obj) != nil {
				continue
			}
			choice := obj["choices"].([]any)[0].(map[string]any)
			if fr, ok := choice["finish_reason"]; ok && fr != nil {
				if fr == "stop" {
					finishes++
				}
				continue
			}
			if delta, ok := choice["delta"].(map[string]any); ok {
				if s, ok := delta["content"].(string); ok && s != "" {
					deltas = append(deltas, s)
				}
			}
		}
	}
	if strings.Join(deltas, "") != "4" {
		t.Errorf("stream deltas=%v want [4]", deltas)
	}
	if finishes != 1 {
		t.Errorf("finish chunks=%d want 1", finishes)
	}
}

// realAppendSSERaw 是 2026-07-29 实测长回答的真实 SSE（op:"append" 增量到
// /contentChunks/0/text，与整块 replace 互补），答案经分片 append 拼成 "Hi! How's your day going so far?"。
var realAppendSSERaw = []byte(strings.Join([]string{
	`15:{"json":{"type":"message","messageId":"c01f590d","messageVersion":0,"patches":[{"op":"replace","path":"/","value":{"role":"assistant","content":"","contentChunks":null,"generationStatus":"in-progress"}}]}}`,
	`15:{"json":{"type":"message","messageId":"c01f590d","messageVersion":0,"patches":[{"op":"replace","path":"/contentChunks","value":[{"type":"text","text":"Hi","_context":null}]}]}}`,
	`15:{"json":{"type":"message","messageId":"c01f590d","messageVersion":0,"patches":[{"op":"append","path":"/contentChunks/0/text","value":"! How’s"}]}}`,
	`15:{"json":{"type":"message","messageId":"c01f590d","messageVersion":0,"patches":[{"op":"append","path":"/contentChunks/0/text","value":" your day going so"}]}}`,
	`15:{"json":{"type":"message","messageId":"c01f590d","messageVersion":0,"patches":[{"op":"append","path":"/contentChunks/0/text","value":" far?"}]}}`,
	`15:{"json":{"type":"message","messageId":"c01f590d","messageVersion":0,"patches":[{"op":"replace","path":"/generationStatus","value":"success"}]}}`,
	`8:null`,
	"",
}, "\n"))

// TestParseRealAppendStream 验证 op:"append" 增量 path 在 stream 下逐片产出 delta。
func TestParseRealAppendStream(t *testing.T) {
	ctx := context.Background()
	var param any
	var deltas []string
	var finishes int
	for _, line := range splitLines(realAppendSSERaw) {
		for _, c := range mistralToOpenAIStream(ctx, "", []byte(`{"model":"mistral-lechat"}`), nil, line, &param) {
			var obj map[string]any
			if json.Unmarshal(c, &obj) != nil {
				continue
			}
			choice := obj["choices"].([]any)[0].(map[string]any)
			if fr, ok := choice["finish_reason"]; ok && fr != nil {
				if fr == "stop" {
					finishes++
				}
				continue
			}
			if delta, ok := choice["delta"].(map[string]any); ok {
				if s, ok := delta["content"].(string); ok && s != "" {
					deltas = append(deltas, s)
				}
			}
		}
	}
	if strings.Join(deltas, "") != "Hi! How’s your day going so far?" {
		t.Errorf("append stream deltas=%q", strings.Join(deltas, ""))
	}
	if finishes != 1 {
		t.Errorf("finish chunks=%d want 1", finishes)
	}
}

// TestParseRealAppendNonStream 验证 op:"append" 增量在 nonstream 下正确拼成完整 content。
func TestParseRealAppendNonStream(t *testing.T) {
	ctx := context.Background()
	var param any
	out := mistralToOpenAINonStream(ctx, "mistral-lechat", []byte(`{"model":"mistral-lechat"}`), nil, realAppendSSERaw, &param)
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("nonstream not json: %v", err)
	}
	choice := obj["choices"].([]any)[0].(map[string]any)
	msg := choice["message"].(map[string]any)
	if msg["content"] != "Hi! How’s your day going so far?" {
		t.Errorf("append nonstream content=%v", msg["content"])
	}
}

func TestExtractContentTextMultimodal(t *testing.T) {
	// content 为 parts 数组形式。
	c := json.RawMessage(`[{"type":"text","text":"part1 "},{"type":"text","text":"part2"}]`)
	got := extractContentText(c)
	if got != "part1 part2" {
		t.Errorf("multimodal extract=%q want part1 part2", got)
	}
	// content 为字符串形式。
	if got := extractContentText(json.RawMessage(`"plain"`)); got != "plain" {
		t.Errorf("string extract=%q want plain", got)
	}
}
