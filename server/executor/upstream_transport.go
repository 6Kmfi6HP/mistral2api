// Package executor 的上游传输层：用 utls 伪装 Chrome 的 TLS ClientHello，
// 并经 HTTP/2 ALPN 与 chat.mistral.ai 通信，绕过 Cloudflare 对 Go 标准
// crypto/tls 指纹的 bot 识别。
//
// 背景：Cloudflare 反爬网关不仅校验 cf_clearance 与 IP/UA，还校验 TLS ClientHello
// 指纹。Go 标准库 crypto/tls 的 ClientHello 与 Chrome 差异显著，被 CF 判为 bot
// 直接 403。utls 的 HelloChrome_Auto 复刻 Chrome 的 ClientHello（含扩展顺序、
// curve、ALPN 等），实测无需任何 cookie 即可通过 CF 拿到 200 SSE。
//
// HTTP/2 必须显式用 golang.org/x/net/http2.Transport 挂在已建好的 utls 连接上：
// 标准 net/http.Transport 的 ForceAttemptHTTP2 仅对 crypto/tls 连接生效，不认 utls
// 连接，否则会出现 "malformed HTTP response" 的 HTTP/2 帧被当 HTTP/1.x 解析的报错。
package executor

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"time"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/http2"
)

// utlsClient 返回一个用 Chrome 指纹 + HTTP/2 与上游通信的 http.Client。
// 流式请求靠 ctx 取消，故不设总超时。
func utlsClient() *http.Client {
	// 拨号并完成 utls 握手；ALPN 期望 h2，http2.Transport 在该连接上跑 HTTP/2。
	dialTLS := func(ctx context.Context, network, addr string) (net.Conn, string, error) {
		d := &net.Dialer{Timeout: 15 * time.Second}
		rawConn, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, "", err
		}
		host, _, _ := net.SplitHostPort(addr)
		// HelloChrome_Auto：自动适配较新 Chrome 的 ClientHello 指纹。
		uConn := utls.UClient(rawConn, &utls.Config{ServerName: host}, utls.HelloChrome_Auto)
		if err := uConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, "", err
		}
		alpn := uConn.ConnectionState().NegotiatedProtocol
		return uConn, alpn, nil
	}

	h2t := &http2.Transport{
		AllowHTTP: false,
		// 忽略标准 tls.Config（utls 已自管），仅在此返回 utls 连接。
		DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
			c, _, err := dialTLS(ctx, network, addr)
			return c, err
		},
	}

	return &http.Client{
		Timeout:   0,
		Transport: h2t,
	}
}
