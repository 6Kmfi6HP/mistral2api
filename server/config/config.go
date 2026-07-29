// Package config 负责加载自定义 Mistral provider 配置。
//
// CLIProxyAPI v7 SDK 的 config.yaml schema 不含 Mistral 字段；为避免污染 SDK
// schema，自定义配置从独立文件 mistral.yml 读取，并允许环境变量覆盖。
package config

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// MistralConfig 封装运行 executor 所需的 Mistral Le Chat 参数。
type MistralConfig struct {
	// StableAnonymousIdentifier 是 Le Chat 匿名身份字段（任意 6 位即可被接受）。
	// 服务端按此字段计额度。为空则启动时随机生成并固化（建议填固定值以稳定额度归属）。
	StableAnonymousIdentifier string `yaml:"stableAnonymousIdentifier"`
	// CFClearance 是绕过 Cloudflare 网关所需的 cf_clearance cookie。
	// 与 IP+UA 绑定且有时效，需从已过 CF 的浏览器导出。为空则不带 Cookie。
	CFClearance string `yaml:"cf_clearance"`
	// UserAgent 是发往 chat.mistral.ai 的 UA。cf_clearance 与 UA 绑定，二者须匹配导出浏览器。
	UserAgent string `yaml:"userAgent"`
	// AuthID 是注册到 core auth manager 的凭证 ID（驱动 model 路由）。
	AuthID string `yaml:"authID"`
	// Endpoint 是 Le Chat 聊天端点。
	Endpoint string `yaml:"endpoint"`
	// AdapterAddr 是旁路 OpenAI 兼容适配器的监听地址（SDK 主服务的 openai-compat base-url 指向它）。
	// 仅 loopback；缺省 127.0.0.1:8318。
	AdapterAddr string `yaml:"adapterAddr"`
}

// 默认常量。
const (
	defaultUA          = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/150.0.0.0 Safari/537.36"
	defaultAuthID      = "mistral-anon"
	defaultEndpoint    = "https://chat.mistral.ai/api/chat"
	defaultAdapterAddr = "127.0.0.1:8318"
	defaultAnonPrefix  = "lechat" // anon id 随机生成时的可读前缀（可任意）
)

// LoadMistralConfig 从 path 读取 YAML 配置，缺省字段填默认值，并允许环境变量覆盖。
// 文件缺失不报错（返回纯默认配置）。
func LoadMistralConfig(path string) (*MistralConfig, error) {
	cfg := &MistralConfig{
		UserAgent:   defaultUA,
		AuthID:      defaultAuthID,
		Endpoint:    defaultEndpoint,
		AdapterAddr: defaultAdapterAddr,
	}

	if data, err := os.ReadFile(path); err == nil {
		if len(data) > 0 {
			if errUn := yaml.Unmarshal(data, cfg); errUn != nil {
				return nil, fmt.Errorf("parse %s: %w", path, errUn)
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	// 环境变量覆盖（优先级最高）。
	if v := strings.TrimSpace(os.Getenv("MISTRAL_ANON_ID")); v != "" {
		cfg.StableAnonymousIdentifier = v
	}
	if v := strings.TrimSpace(os.Getenv("MISTRAL_CF_CLEARANCE")); v != "" {
		cfg.CFClearance = v
	}
	if v := strings.TrimSpace(os.Getenv("MISTRAL_UA")); v != "" {
		cfg.UserAgent = v
	}
	if v := strings.TrimSpace(os.Getenv("MISTRAL_ENDPOINT")); v != "" {
		cfg.Endpoint = v
	}
	if v := strings.TrimSpace(os.Getenv("MISTRAL_AUTH_ID")); v != "" {
		cfg.AuthID = v
	}
	if v := strings.TrimSpace(os.Getenv("MISTRAL_ADAPTER_ADDR")); v != "" {
		cfg.AdapterAddr = v
	}

	// anon id 缺省：随机生成一串（长度 8，字符集 hex）。
	if strings.TrimSpace(cfg.StableAnonymousIdentifier) == "" {
		cfg.StableAnonymousIdentifier = defaultAnonPrefix + randomAnon(6)
	}

	// 兜底默认值（YAML 里显式空串也回退默认）。
	if strings.TrimSpace(cfg.UserAgent) == "" {
		cfg.UserAgent = defaultUA
	}
	if strings.TrimSpace(cfg.AuthID) == "" {
		cfg.AuthID = defaultAuthID
	}
	if strings.TrimSpace(cfg.Endpoint) == "" {
		cfg.Endpoint = defaultEndpoint
	}
	if strings.TrimSpace(cfg.AdapterAddr) == "" {
		cfg.AdapterAddr = defaultAdapterAddr
	}

	return cfg, nil
}

// randomAnon 生成 n 个 hex 字符的随机串（用于匿名标识）。
func randomAnon(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)[:n]
}
