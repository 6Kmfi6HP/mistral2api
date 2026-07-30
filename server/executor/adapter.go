// Package executor 适配器门面：供旁路 HTTP 服务调用，封装 OpenAI<->Mistral 的完整翻译往返。
//
// 背景：CLIProxyAPI 的 file watcher 会用 OpenAICompatExecutor 覆盖自定义 provider（见 README 架构说明），
// 故 Mistral 协议适配不挂在 SDK executor 上，而由旁路服务 8318 独立完成。本门面复用 executor 内部
// 已实现的 doUpstream / injectAnonID / expectSSE / 错误透传 与 translator 包的翻译注册，
// 将"OpenAI 请求 -> Mistral 请求 -> 上游 SSE -> OpenAI 响应/chunk"整条链路收敛为两个导出方法。
package executor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	clipexec "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktr "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"

	mistralcfg "mistral-lechat-server/config"
)

// Adapter 封装一个可供旁路 HTTP 服务调用的 Mistral 适配器。
// 它与 ProviderExecutor 共用同一份 MistralConfig（匿名 ID/cf_clearance/UA/endpoint）。
type Adapter struct {
	exec *MistralExecutor
}

// NewAdapter 创建适配器门面。
func NewAdapter(cfg *mistralcfg.MistralConfig) *Adapter {
	return &Adapter{exec: New(cfg)}
}

// Models 返回适配器对外暴露的 OpenAI 兼容模型清单（供 /v1/models 与 SDK 的 openai-compatibility 模型列表）。
func (a *Adapter) Models() []ModelInfo {
	return []ModelInfo{{ID: "mistral-lechat", OwnedBy: "mistral", DisplayName: "Mistral Le Chat"}}
}

// ModelInfo 是适配器对外暴露的模型描述（与 SDK registry.ModelInfo 等价的最小字段）。
type ModelInfo struct {
	ID          string `json:"id"`
	OwnedBy     string `json:"owned_by,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
}

// ChatParams 是一次聊天请求的可选参数。
type ChatParams struct {
	Model  string // OpenAI 请求里的 model；回退 mistral-lechat
	Stream bool
	// APIKey 可选：旁路服务可校验客户端传入的 bearer（SDK 已校验，通常留空=不校验）。
	APIKey string
}

// ChatStream 执行流式聊天，逐个把 OpenAI chunk（不含 data: 前缀）写入 sink。
// 调用方负责在 sink 前/后加 SSE 帧封装（"data: %s\n\n" 与终止的 "data: [DONE]\n\n"）。
// error 返回时已是可透传的 mistralError（实现 StatusCode()+IsRequestScoped()）。
func (a *Adapter) ChatStream(ctx context.Context, openAIBody []byte, params ChatParams, sink func(chunk []byte)) error {
	model := params.Model
	if model == "" {
		model = "mistral-lechat"
	}
	mistralBody := a.translateRequest(openAIBody, model, true)

	resp, err := a.exec.doUpstream(ctx, nil, clipexec.Request{
		Model:   model,
		Payload: mistralBody,
		Format:  translatorFMistral(),
	}, true)
	if err != nil {
		return err
	}
	if !syncSuccess(resp.StatusCode) {
		errBody := readErrBody(resp)
		_ = resp.Body.Close()
		return mistralErr(resp.StatusCode, errBody)
	}
	if err := expectSSE(resp); err != nil {
		_ = resp.Body.Close()
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(nil, 16<<20)

	var param any
	emitted := 0
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if eventErr := mistralEventError(line); eventErr != nil {
			return eventErr
		}
		chunks := sdktr.TranslateStream(ctx, translatorFMistral(), sdktr.FormatOpenAI,
			model, openAIBody, mistralBody, line, &param)
		for _, c := range chunks {
			if len(c) == 0 {
				continue
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}
			sink(c)
			emitted++
		}
	}
	if errScan := scanner.Err(); errScan != nil {
		return errScan
	}
	if emitted == 0 {
		return mistralErr(http.StatusBadGateway, []byte("upstream SSE closed before any translatable response"))
	}
	return nil
}

// ChatNonStream 执行非流式聊天，返回单个 OpenAI ChatCompletion JSON。
func (a *Adapter) ChatNonStream(ctx context.Context, openAIBody []byte, params ChatParams) ([]byte, error) {
	model := params.Model
	if model == "" {
		model = "mistral-lechat"
	}
	mistralBody := a.translateRequest(openAIBody, model, false)

	resp, err := a.exec.doUpstream(ctx, nil, clipexec.Request{
		Model:   model,
		Payload: mistralBody,
		Format:  translatorFMistral(),
	}, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if !syncSuccess(resp.StatusCode) {
		return nil, mistralErr(resp.StatusCode, readErrBody(resp))
	}
	if err := expectSSE(resp); err != nil {
		return nil, err
	}
	fullBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if eventErr := mistralBodyError(fullBody); eventErr != nil {
		return nil, eventErr
	}
	var param any
	out := sdktr.TranslateNonStream(ctx, translatorFMistral(), sdktr.FormatOpenAI,
		model, openAIBody, mistralBody, fullBody, &param)
	if !openAIResponseHasContent(out) {
		return nil, mistralErr(http.StatusBadGateway, []byte("upstream SSE contained no translatable response"))
	}
	return out, nil
}

// translateRequest 做 OpenAI -> Mistral 请求翻译，并注入匿名 ID（占位替换）。
func (a *Adapter) translateRequest(openAIBody []byte, model string, stream bool) []byte {
	payload := sdktr.TranslateRequest(sdktr.FormatOpenAI, translatorFMistral(), model, openAIBody, stream)
	if len(payload) == 0 {
		payload = openAIBody // 兜底：翻译无产出时原样透传（极少发生）
	}
	// executor.doUpstream 内部会再 injectAnonID，但此处复用即可。
	return payload
}

// ModelsList 返回 OpenAI /v1/models 格式的 JSON 列表。
func (a *Adapter) ModelsList() []byte {
	type modelObj struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	type list struct {
		Object string     `json:"object"`
		Data   []modelObj `json:"data"`
	}
	out := list{Object: "list"}
	for _, m := range a.Models() {
		out.Data = append(out.Data, modelObj{ID: m.ID, Object: "model", OwnedBy: m.OwnedBy})
	}
	b, _ := json.Marshal(out)
	return b
}

// authHeaderOK 极简 bearer 校验（空 apiKey 视为不启用校验）。
func authHeaderOK(r *http.Request, expected string) bool {
	if strings.TrimSpace(expected) == "" {
		return true
	}
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(strings.ToLower(h), "bearer ") {
		return strings.TrimSpace(h[7:]) == expected
	}
	return false
}
