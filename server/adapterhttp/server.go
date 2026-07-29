// Package adapterhttp 是侦听于本地的 OpenAI 兼容旁路服务。
//
// 它不依赖 CLIProxyAPI 的 watcher/executor 调度（那条路径会用 OpenAICompatExecutor
// 覆盖自定义 provider，见 README 架构说明），而是直接复用 executor.Adapter 完成
// OpenAI Chat Completions -> Mistral Le Chat 的协议翻译往返。
//
// 路由：
//
//	POST /v1/chat/completions  与  POST /chat/completions  —— 兼容 SDK OpenAICompatExecutor
//	  拼出的 baseURL + "/chat/completions"（base-url 形如 http://127.0.0.1:8318/v1）
//	  以及客户端直连的 /v1/chat/completions，两者都映射到同一处理逻辑。
//	GET  /v1/models  —— 返回 mistral-lechat 模型清单。
//
// 该服务仅监听 loopback，不接受外部 API Key（由前置的 SDK 主服务负责鉴权）。
package adapterhttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"mistral-lechat-server/executor"
)

// Server 是旁路 OpenAI 兼容服务。
type Server struct {
	addr    string
	adapter *executor.Adapter
	srv     *http.Server
}

// New 创建旁路服务。addr 形如 "127.0.0.1:8318"。
func New(addr string, adapter *executor.Adapter) *Server {
	s := &Server{addr: addr, adapter: adapter}
	mux := http.NewServeMux()
	// /chat/completions 与 /v1/chat/completions 同一处理（SDK 拼接与直连两种入口）。
	mux.HandleFunc("/v1/chat/completions", s.handleChat)
	mux.HandleFunc("/chat/completions", s.handleChat)
	mux.HandleFunc("/v1/models", s.handleModels)
	// 健康检查，便于主服务就绪探测。
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	s.srv = &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	return s
}

// Start 在新 goroutine 启动；监听已绑定即返回。
func (s *Server) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return fmt.Errorf("adapterhttp: listen %s: %w", s.addr, err)
	}
	fmt.Fprintf(os.Stderr, "[mistral] adapter http listening on %s\n", ln.Addr())
	go func() {
		if errServe := s.srv.Serve(ln); errServe != nil && !errors.Is(errServe, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "[mistral] adapter http serve error: %v\n", errServe)
		}
	}()
	return nil
}

// Shutdown 优雅停止。
func (s *Server) Shutdown(ctx context.Context) error {
	return s.srv.Shutdown(ctx)
}

// ---- handlers ----

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "read body: "+err.Error())
		return
	}
	stream := isStream(body)
	model := extractModel(body)
	if stream {
		s.serveStream(w, r, body, model)
		return
	}
	s.serveNonStream(w, r, body, model)
}

func (s *Server) serveStream(w http.ResponseWriter, r *http.Request, body []byte, model string) {
	// 取消传播：客户端断开 → 上游 ctx 取消。
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	flusher, _ := w.(http.Flusher)
	firstErr := error(nil)
	wrote := 0

	writeFrame := func(payload []byte) bool {
		if _, err := w.Write(payload); err != nil {
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}

	err := s.adapter.ChatStream(ctx, body, executor.ChatParams{Model: model, Stream: true}, func(chunk []byte) {
		if !writeFrame([]byte("data: ")) || !writeFrame(chunk) || !writeFrame([]byte("\n\n")) {
			cancel()
			return
		}
		wrote++
	})

	if err != nil && wrote == 0 {
		// 首块前失败：尚未发任何有效 chunk，以 SSE 错误事件形式补发。
		_ = writeFrame([]byte("data: "))
		_ = writeFrame(buildErrorChunk(model, err))
		_ = writeFrame([]byte("\n\n"))
		firstErr = err
	}
	_ = firstErr

	// 终止帧。
	_ = writeFrame([]byte("data: [DONE]\n\n"))
}

func (s *Server) serveNonStream(w http.ResponseWriter, r *http.Request, body []byte, model string) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	out, err := s.adapter.ChatNonStream(ctx, body, executor.ChatParams{Model: model, Stream: false})
	if err != nil {
		code := statusFromErr(err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write(jsonErrorBytes(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

func (s *Server) handleModels(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(s.adapter.ModelsList())
}

// ---- 辅助 ----

// isStream 读取请求体 stream 字段。
func isStream(body []byte) bool {
	var probe struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(body, &probe)
	return probe.Stream
}

// extractModel 读取请求体 model 字段，缺省 mistral-lechat。
func extractModel(body []byte) string {
	var probe struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(body, &probe) == nil {
		if m := strings.TrimSpace(probe.Model); m != "" {
			return m
		}
	}
	return "mistral-lechat"
}

// statusFromErr 从实现 StatusCode 的错误取码，否则 502。
func statusFromErr(err error) int {
	type statusErr interface{ StatusCode() int }
	if se, ok := err.(statusErr); ok {
		if c := se.StatusCode(); c > 0 {
			return c
		}
	}
	return http.StatusBadGateway
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = fmt.Fprintf(w, `{"error":{"message":%q,"type":"adapter_error"}}`, msg)
}

func jsonErrorBytes(err error) []byte {
	return []byte(fmt.Sprintf(`{"error":{"message":%q,"type":"upstream_error","code":%d}}`, err.Error(), statusFromErr(err)))
}

// buildErrorChunk 构造一个 OpenAI chat.completion.chunk 风格的错误事件 payload。
func buildErrorChunk(model string, err error) []byte {
	return []byte(fmt.Sprintf(`{"error":{"message":%q,"type":"upstream_error","model":%q,"code":%d}}`, err.Error(), model, statusFromErr(err)))
}
