// Command mistral-lechat-server 启动一个 OpenAI chat/completions 兼容的服务端点，
// 内部把请求翻译并路由到 Mistral Le Chat 未登录聊天端点。
//
// 架构（经 SDK v7.2.104 源码核实后确定，详见 README）：
// 本服务同进程运行两个监听：
//
//  1. 旁路适配器（默认 127.0.0.1:8318）：自实现 OpenAI 兼容路由，复用 executor.Adapter
//     完成 OpenAI -> Mistral 协议翻译、调用 chat.mistral.ai、Mistral SSE -> OpenAI chunk 往返。
//     不挂 CLIProxyAPI 的 watcher/executor 调度（那条路径会用 OpenAICompatExecutor 覆盖自定义
//     provider），故 Mistral 协议适配走独立旁路。
//
//  2. CLIProxyAPI SDK 主服务（默认 :8317）：读取 config.yaml 的 openai-compatibility 段，
//     把客户端的 openai 请求按其内置 OpenAI-compat 机制转发给旁路适配器（base-url 指向 8318）。
//     凭证调度、模型路由、热重载均走 SDK 标准路径；openai-compat 是内置 provider，不被 watcher 顶替。
//
//     client --(:8317)--> SDK 主服务 --openai-compat--> 旁路 8318 --translator--> chat.mistral.ai
//
// 用法：
//
//	./server                       # 使用同目录 config.yaml + mistral.yml
//	CONFIG=config.yaml ./server    # 指定 SDK 配置
//	MISTRAL_CF_CLEARANCE=xxx ./server
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
	_ "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator/builtin" // 载入内置 translator

	"mistral-lechat-server/adapterhttp"
	mistralcfg "mistral-lechat-server/config"
	"mistral-lechat-server/executor"
	_ "mistral-lechat-server/translator" // 触发 mistral.chat 翻译注册到全局 registry
)

func main() {
	if err := run(); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "fatal: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := envOr("CONFIG", "config.yaml")
	mistralConfigPath := envOr("MISTRAL_CONFIG", "mistral.yml")

	// 相对路径基于可执行文件所在目录解析，避免因 cwd 不确定导致读不到配置。
	exeDir := exeDir()
	configPath = resolveDefaultPath(configPath, "config.yaml", exeDir)
	mistralConfigPath = resolveDefaultPath(mistralConfigPath, "mistral.yml", exeDir)
	fmt.Fprintf(os.Stderr, "[mistral] using config=%s mistralConfig=%s\n", configPath, mistralConfigPath)

	// 1. SDK 配置（含 openai-compatibility 段，指向旁路适配器）。
	cfg, err := config.LoadConfigOptional(configPath, true)
	if err != nil {
		return fmt.Errorf("load sdk config: %w", err)
	}
	if cfg.Port == 0 {
		cfg.Port = 8317
	}

	// 2. 自定义 Mistral 配置（匿名 ID / cf_clearance / UA / 旁路端口）。
	mc, err := mistralcfg.LoadMistralConfig(mistralConfigPath)
	if err != nil {
		return fmt.Errorf("load mistral config: %w", err)
	}
	fmt.Fprintf(os.Stderr, "[mistral] authID=%s anon=%s cf_clearance=%s endpoint=%s adapterAddr=%s\n",
		mc.AuthID, mc.StableAnonymousIdentifier, maskSecret(mc.CFClearance), mc.Endpoint, mc.AdapterAddr)

	// 3. 启动旁路适配器（先起，SDK 主服务依赖其就绪）。
	adapter := executor.NewAdapter(mc)
	adapterAddr := strings.TrimSpace(mc.AdapterAddr)
	if adapterAddr == "" {
		adapterAddr = "127.0.0.1:8318"
	}
	adapterSrv := adapterhttp.New(adapterAddr, adapter)
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if errStart := adapterSrv.Start(ctx); errStart != nil {
		return fmt.Errorf("start adapter http: %w", errStart)
	}
	defer func() { _ = adapterSrv.Shutdown(context.Background()) }()

	// 4. 构建 SDK 主服务。
	svc, err := cliproxy.NewBuilder().
		WithConfig(cfg).
		WithConfigPath(configPath).
		Build()
	if err != nil {
		return fmt.Errorf("build service: %w", err)
	}

	// 5. 运行。SDK 主服务阻塞在 Run；SIGINT/SIGTERM 触发优雅停止。
	fmt.Fprintf(os.Stderr, "[mistral] sdk service starting on port %d (host=%q)\n", cfg.Port, cfg.Host)
	return svc.Run(ctx)
}

// envOr 读环境变量，空则回退 def。
func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// exeDir 返回可执行文件所在目录，用于解析相对配置路径（cwd 在某些环境不稳定）。
func exeDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	dir := filepath.Dir(filepath.Clean(exe))
	if dir == "" {
		return "."
	}
	return dir
}

// resolveDefaultPath 当 path 为默认文件名且不存在时，优先在 exeDir 下查找；
// 显式提供（非默认）的路径保持原样。
func resolveDefaultPath(path, defaultName, exeDir string) string {
	if path != defaultName {
		return path
	}
	cand := filepath.Join(exeDir, defaultName)
	if _, err := os.Stat(cand); err == nil {
		return cand
	}
	return defaultName
}

// maskSecret 把长密钥遮掩，仅用于启动日志。
func maskSecret(s string) string {
	if s == "" {
		return "<empty>"
	}
	if len(s) <= 8 {
		return "***"
	}
	return s[:4] + "..." + s[len(s)-4:]
}
