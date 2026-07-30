// Package executor 实现 Mistral Le Chat 的 CLIProxyAPI ProviderExecutor。
//
// 它把已翻译好的 Mistral 请求体（见 translator 包）POST 到 chat.mistral.ai/api/chat，
// 读取 text/event-stream 逐行，交给 SDK 的 translator 把 Mistral SSE 转成 OpenAI chunk，
// 再通过 StreamChunk channel 回传给 SDK handler。
//
// 认证：Mistral 对未登录用户零认证，唯一身份是请求体 stableAnonymousIdentifier。
// 网关：Cloudflare managed challenge 前置；需带有效 cf_clearance（auth.Attributes 提供）。
package executor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	clipexec "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktr "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"

	mistralcfg "mistral-lechat-server/config"
)

// ProviderKey 是 Mistral Le Chat 在 SDK 中的 provider 标识（与 model 注册、auth.Provider 一致）。
const ProviderKey = "mistral"

// 占位匿名 ID：translator 写死的占位符，executor 用真实 ID 覆盖请求体该字段。
const anonPlaceholder = "ANON_PLACEHOLDER"

// MistralExecutor 实现 auth.ProviderExecutor。
type MistralExecutor struct {
	cfg *mistralcfg.MistralConfig
}

// New 创建 executor。
func New(cfg *mistralcfg.MistralConfig) *MistralExecutor {
	return &MistralExecutor{cfg: cfg}
}

// Identifier 返回 provider key，SDK 依此把 auth.Provider=="mistral" 路由到本 executor。
func (e *MistralExecutor) Identifier() string { return ProviderKey }

// PrepareRequest 注入发往 Mistral 所需的请求头与 cf_clearance。
// 这是 SDK 可选的 RequestPreparer 接口。
//
// Cloudflare 反爬不仅校验 TLS 指纹（由 utlsClient 处理），还校验 sec-ch-ua 系列
// client hints 头是否与 User-Agent 一致：少了这些头，即便 TLS 指纹正确仍会被
// 判为 bot 而 403（实测：带 sec-ch-* → 200，不带 → 403）。故必须补齐与 UA 匹配的
// Chrome client hints 头。
func (e *MistralExecutor) PrepareRequest(req *http.Request, a *auth.Auth) error {
	if req == nil {
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Origin", "https://chat.mistral.ai")
	req.Header.Set("Referer", "https://chat.mistral.ai/chat")
	req.Header.Set("User-Agent", e.userAgent(a))
	// Chrome client hints：与上方 Chrome UA 配套，CF 据此判断客户端一致性。
	req.Header.Set("sec-ch-ua", `"Not;A=Brand";v="8", "Chromium";v="150", "Google Chrome";v="150"`)
	req.Header.Set("sec-ch-ua-mobile", "?0")
	req.Header.Set("sec-ch-ua-platform", `"macOS"`)
	if cf := e.cfClearance(a); cf != "" {
		req.Header.Set("Cookie", "cf_clearance="+cf)
	}
	return nil
}

// HttpRequest 注入凭证后执行任意 HTTP 请求（SDK ProviderExecutor 要求）。
func (e *MistralExecutor) HttpRequest(ctx context.Context, a *auth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("mistral executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, a); err != nil {
		return nil, err
	}
	return utlsClient().Do(httpReq)
}

// Execute 处理非流式执行：全量读 upstream SSE，交给 nonstream translator 聚合为一个 OpenAI JSON。
func (e *MistralExecutor) Execute(ctx context.Context, a *auth.Auth, req clipexec.Request, opts clipexec.Options) (clipexec.Response, error) {
	resp, err := e.doUpstream(ctx, a, req, false)
	if err != nil {
		return clipexec.Response{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if !syncSuccess(resp.StatusCode) {
		return clipexec.Response{}, mistralErr(resp.StatusCode, readErrBody(resp))
	}
	if err := expectSSE(resp); err != nil {
		return clipexec.Response{}, err
	}

	fullBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return clipexec.Response{}, fmt.Errorf("mistral executor: read upstream: %w", err)
	}
	if eventErr := mistralBodyError(fullBody); eventErr != nil {
		return clipexec.Response{}, eventErr
	}
	var param any
	out := sdktr.TranslateNonStream(ctx, translatorFMistral(), clipexec.ResponseFormatOrSource(opts),
		req.Model, opts.OriginalRequest, req.Payload, fullBody, &param)
	if !openAIResponseHasContent(out) {
		return clipexec.Response{}, mistralErr(http.StatusBadGateway, []byte("upstream SSE contained no translatable response"))
	}
	return clipexec.Response{Payload: out, Headers: resp.Header.Clone()}, nil
}

// ExecuteStream 处理流式执行：逐行读 SSE，每行经 stream translator 转 OpenAI chunk 发出。
func (e *MistralExecutor) ExecuteStream(ctx context.Context, a *auth.Auth, req clipexec.Request, opts clipexec.Options) (*clipexec.StreamResult, error) {
	resp, err := e.doUpstream(ctx, a, req, true)
	if err != nil {
		return nil, err
	}
	if !syncSuccess(resp.StatusCode) {
		errBody := readErrBody(resp)
		_ = resp.Body.Close()
		return nil, mistralErr(resp.StatusCode, errBody)
	}
	if err := expectSSE(resp); err != nil {
		_ = resp.Body.Close()
		return nil, err
	}

	out := make(chan clipexec.StreamChunk, 16)
	go func() {
		defer close(out)
		defer func() { _ = resp.Body.Close() }()

		scanner := bufio.NewScanner(resp.Body)
		// 放大单行缓冲：长 SSE 行可能很长。
		scanner.Buffer(nil, 16<<20)

		var param any
		emitted := 0
		for scanner.Scan() {
			line := scanner.Bytes()
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			if eventErr := mistralEventError(line); eventErr != nil {
				select {
				case out <- clipexec.StreamChunk{Err: eventErr}:
				case <-ctx.Done():
				}
				return
			}
			chunks := sdktr.TranslateStream(ctx, translatorFMistral(), clipexec.ResponseFormatOrSource(opts),
				req.Model, opts.OriginalRequest, req.Payload, line, &param)
			for i := range chunks {
				if len(chunks[i]) == 0 {
					continue
				}
				select {
				case out <- clipexec.StreamChunk{Payload: chunks[i]}:
					emitted++
				case <-ctx.Done():
					return
				}
			}
		}
		if errScan := scanner.Err(); errScan != nil {
			select {
			case out <- clipexec.StreamChunk{Err: errScan}:
			case <-ctx.Done():
			}
		} else if emitted == 0 {
			select {
			case out <- clipexec.StreamChunk{Err: mistralErr(http.StatusBadGateway, []byte("upstream SSE closed before any translatable response"))}:
			case <-ctx.Done():
			}
		}
	}()

	return &clipexec.StreamResult{Headers: resp.Header.Clone(), Chunks: out}, nil
}

// Refresh Mistral 无需刷新凭证，原样返回。
func (e *MistralExecutor) Refresh(_ context.Context, a *auth.Auth) (*auth.Auth, error) {
	return a, nil
}

// CountTokens 未实现（匿名协议无 token 用量）。
func (e *MistralExecutor) CountTokens(_ context.Context, _ *auth.Auth, _ clipexec.Request, _ clipexec.Options) (clipexec.Response, error) {
	return clipexec.Response{}, fmt.Errorf("mistral executor: count tokens not implemented")
}

// ---- 内部 ----

// doUpstream 构造并发送请求。返回 resp 已可读 body；stream 标记是否流式（仅用于读 body 的策略）。
func (e *MistralExecutor) doUpstream(ctx context.Context, a *auth.Auth, req clipexec.Request, stream bool) (*http.Response, error) {
	endpoint := e.endpoint(a)
	payload := e.injectAnonID(req.Payload, a)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	if err = e.PrepareRequest(httpReq, a); err != nil {
		return nil, err
	}
	return utlsClient().Do(httpReq)
}

// injectAnonID 把 translator 占位的匿名 ID 替换为 auth 中的真实 ID。
func (e *MistralExecutor) injectAnonID(body []byte, a *auth.Auth) []byte {
	anon := e.anonID(a)
	if anon == "" {
		return body
	}
	// 仅做一次字符串替换；占位符在请求体中作为 JSON 字符串值出现。
	return bytes.Replace(body, []byte(`"stableAnonymousIdentifier":"`+anonPlaceholder+`"`),
		[]byte(`"stableAnonymousIdentifier":"`+anon+`"`), 1)
}

// anonID 取匿名 ID（auth.Attributes 优先，回退全局 cfg）。
func (e *MistralExecutor) anonID(a *auth.Auth) string {
	if a != nil && a.Attributes != nil {
		if v := strings.TrimSpace(a.Attributes["stableAnonymousIdentifier"]); v != "" {
			return v
		}
	}
	if e.cfg != nil {
		return strings.TrimSpace(e.cfg.StableAnonymousIdentifier)
	}
	return ""
}

// cfClearance 取 cf_clearance（auth.Attributes 优先，回退全局 cfg）。
func (e *MistralExecutor) cfClearance(a *auth.Auth) string {
	if a != nil && a.Attributes != nil {
		if v := strings.TrimSpace(a.Attributes["cf_clearance"]); v != "" {
			return v
		}
	}
	if e.cfg != nil {
		return strings.TrimSpace(e.cfg.CFClearance)
	}
	return ""
}

// userAgent 取 UA（auth.Attributes 优先，回退全局 cfg）。
func (e *MistralExecutor) userAgent(a *auth.Auth) string {
	if a != nil && a.Attributes != nil {
		if v := strings.TrimSpace(a.Attributes["user_agent"]); v != "" {
			return v
		}
	}
	if e.cfg != nil && strings.TrimSpace(e.cfg.UserAgent) != "" {
		return e.cfg.UserAgent
	}
	return "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/150.0.0.0 Safari/537.36"
}

// endpoint 取端点（auth.Attributes "endpoint" 优先，回退全局 cfg）。
func (e *MistralExecutor) endpoint(a *auth.Auth) string {
	if a != nil && a.Attributes != nil {
		if v := strings.TrimSpace(a.Attributes["endpoint"]); v != "" {
			return v
		}
	}
	if e.cfg != nil && strings.TrimSpace(e.cfg.Endpoint) != "" {
		return e.cfg.Endpoint
	}
	return "https://chat.mistral.ai/api/chat"
}

// translatorFMistral 返回 translator 包定义的 Mistral 格式常量，避免循环导入：
// translator 不可 import executor，故用等价的 sdktr.Format 字面值。
func translatorFMistral() sdktr.Format { return sdktr.Format("mistral.chat") }

// syncSuccess 判断 HTTP 状态是否成功。
func syncSuccess(code int) bool { return code >= 200 && code < 300 }

// readErrBody 读取错误响应体（上限 4KiB）用于错误信息。读到 EOF 即停。
func readErrBody(resp *http.Response) []byte {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return b
}

// mistralEventError extracts application errors carried inside an HTTP 200 SSE
// response. Le Chat reports quota and validation failures this way instead of
// using the HTTP response status.
func mistralEventError(line []byte) *mistralError {
	s := bytes.TrimSpace(line)
	if len(s) == 0 {
		return nil
	}
	if i := bytes.IndexByte(s, ':'); i >= 0 {
		s = bytes.TrimSpace(s[i+1:])
	}
	if len(s) == 0 || bytes.Equal(s, []byte("null")) {
		return nil
	}

	type eventError struct {
		Message  string `json:"message"`
		Category string `json:"category"`
		HTTPCode int    `json:"httpCode"`
	}
	var envelope struct {
		JSON  eventError `json:"json"`
		Error eventError `json:"error"`
		eventError
	}
	if err := json.Unmarshal(s, &envelope); err != nil {
		return nil
	}
	candidate := envelope.eventError
	if candidate.HTTPCode == 0 && candidate.Message == "" {
		candidate = envelope.JSON
	}
	if candidate.HTTPCode == 0 && candidate.Message == "" {
		candidate = envelope.Error
	}
	if candidate.HTTPCode == 0 && candidate.Message == "" {
		return nil
	}
	code := candidate.HTTPCode
	if code < 400 || code > 599 {
		code = http.StatusBadGateway
	}
	message := strings.TrimSpace(candidate.Message)
	if message == "" {
		message = "Mistral upstream application error"
	}
	if category := strings.TrimSpace(candidate.Category); category != "" {
		message += " (" + category + ")"
	}
	return &mistralError{code: code, body: truncateBody([]byte(message), 512)}
}

func mistralBodyError(body []byte) *mistralError {
	for _, line := range bytes.Split(body, []byte("\n")) {
		if err := mistralEventError(line); err != nil {
			return err
		}
	}
	return nil
}

func openAIResponseHasContent(body []byte) bool {
	var response struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(body, &response) != nil {
		return false
	}
	for _, choice := range response.Choices {
		if choice.Message.Content != "" {
			return true
		}
	}
	return false
}

// expectSSE 校验响应是否为 text/event-stream。
// Cloudflare managed challenge 通过时返回 200 + text/html 挑战页，
// 若不拦截会导致 SSE 扫描输出空流。校验失败返回 502 错误（StatusError 透传）。
func expectSSE(resp *http.Response) error {
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(ct, "text/event-stream") {
		return &mistralError{
			code: http.StatusBadGateway,
			body: fmt.Sprintf("unexpected upstream content-type %q (expected text/event-stream; likely Cloudflare challenge)", ct),
		}
	}
	return nil
}

//httpClient removed: 见 upstream_transport.go 的 utlsClient（Chrome 指纹 + HTTP/2）。

// ---- 错误类型 ----

// mistralError 携带 HTTP 状态码，实现 SDK 的 StatusError 与 RequestScopedError：
//   - StatusCode() 使 SDK 把 403/429 原样透传给客户端（而非一律 500）。
//   - IsRequestScoped() 使 SDK 不切换/不重试凭证（CF 403 与配额 429 同凭证重试无意义）。
type mistralError struct {
	code int
	body string
}

func (e *mistralError) Error() string         { return fmt.Sprintf("mistral upstream %d: %s", e.code, e.body) }
func (e *mistralError) StatusCode() int       { return e.code } // StatusError
func (e *mistralError) IsRequestScoped() bool { return true }   // RequestScopedError

func mistralErr(code int, body []byte) error {
	return &mistralError{code: code, body: truncateBody(body, 512)}
}

func truncateBody(b []byte, n int) string {
	s := string(b)
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}
