package monolith

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"wattharbor/internal/platform/config"
)

// remoteGatewayOptions 指定过渡期独立 Gateway 的内网地址，以及 Go Central 的监听地址。
type remoteGatewayOptions struct {
	// target 是无路径、凭据和查询串的 HTTP(S) 起点。
	target *url.URL
	// centralAddr 为 Go Central 的独立监听地址，须只暴露在受控内网。
	centralAddr string
}

// parseRemoteGatewayOptions 校验配置。两项均空时沿用进程内 Gateway。
func parseRemoteGatewayOptions(target, centralAddr string) (*remoteGatewayOptions, error) {
	if target == "" && centralAddr == "" {
		return nil, nil
	}
	base, err := url.Parse(target)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") ||
		base.Hostname() == "" || base.User != nil || (base.Path != "" && base.Path != "/") ||
		base.RawPath != "" || base.RawQuery != "" || base.ForceQuery || strings.Contains(target, "#") {
		return nil, errors.New("GATEWAY_REMOTE_URL must be an HTTP(S) origin without credentials or paths")
	}
	if _, port, err := net.SplitHostPort(centralAddr); err != nil || port == "" || port == "0" {
		return nil, errors.New("CENTRAL_INTERNAL_ADDR must specify the internal Central listener address")
	}
	return &remoteGatewayOptions{target: base, centralAddr: centralAddr}, nil
}

// gatewayTransport 只将 Gateway 内部调用交给已配置的网络连接池，其余服务保留原 handler。
type gatewayTransport struct {
	// local 是逐角色装配的进程内路由。
	local localTransport
	// target 是独立 Gateway 的配置起点。
	target *url.URL
	// network 是专用地址的连接池，由单体退出后关闭空闲连接。
	network *http.Transport
}

// newGatewayTransport 配置内网直连和有限的 TCP 及头部等待时间。
func newGatewayTransport(local localTransport, target *url.URL) *gatewayTransport {
	return &gatewayTransport{
		local:  local,
		target: target,
		network: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			ForceAttemptHTTP2:     true,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: 10 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		},
	}
}

// RoundTrip 保留内部请求的路径、查询参数及认证头，接口调用结果由调用方判断。
func (t *gatewayTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Host != config.GatewayServiceHost {
		return t.local.RoundTrip(request)
	}
	if !strings.HasPrefix(request.URL.Path, "/api/v1/internal/") {
		if request.Body != nil {
			_ = request.Body.Close()
		}
		return nil, errors.New("remote Gateway transport only serves internal routes")
	}
	out := request.Clone(request.Context())
	out.URL.Scheme, out.URL.Host = t.target.Scheme, t.target.Host
	out.Host = t.target.Host
	out.GetBody = nil
	return t.network.RoundTrip(out)
}

// diagnostics 请求 Gateway 自身的健康及指标，公网请求的 Cookie 和鉴权头不跨边界。
func (t *gatewayTransport) diagnostics() http.Handler {
	client := &http.Client{
		Transport:     t.network,
		Timeout:       2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || (r.URL.Path != "/health/ready" && r.URL.Path != "/metrics") {
			http.NotFound(w, r)
			return
		}
		endpoint := *t.target
		endpoint.Path = r.URL.Path
		request, err := http.NewRequestWithContext(r.Context(), http.MethodGet, endpoint.String(), nil)
		if err != nil {
			http.Error(w, "gateway unavailable", http.StatusServiceUnavailable)
			return
		}
		response, err := client.Do(request)
		if err != nil {
			http.Error(w, "gateway unavailable", http.StatusServiceUnavailable)
			return
		}
		defer response.Body.Close()
		if contentType := response.Header.Get("Content-Type"); contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		w.WriteHeader(response.StatusCode)
		_, _ = io.Copy(w, response.Body)
	})
}

// internalCentralServer 将现有带服务令牌的 Central 接口装配在独立内网端口。
func internalCentralServer(addr string, central http.Handler) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("/api/v1/internal/", central)
	mux.Handle("GET /health/live", central)
	mux.Handle("GET /health/ready", central)
	return &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 90 * time.Second}
}

// bindHTTP 绑定指定角色的 HTTP 地址，失败结果包含角色及监听地址。
func bindHTTP(server *http.Server, role string) (net.Listener, error) {
	port, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return nil, fmt.Errorf("listen %s %s: %w", role, server.Addr, err)
	}
	return port, nil
}
