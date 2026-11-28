package monolith

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"wattharbor/internal/platform/config"
)

// TestParseRemoteGatewayOptions 核对单体默认值和远端模式的必填边界。
func TestParseRemoteGatewayOptions(t *testing.T) {
	for _, tc := range []struct {
		name, url, addr string
		remote          bool
		failure         string
	}{
		{name: "默认单体"},
		{name: "有效内网地址", url: "http://gateway:8090/", addr: ":8081", remote: true},
		{name: "缺 Central 地址", url: "https://gateway:8090", failure: "CENTRAL_INTERNAL_ADDR"},
		{name: "缺 Gateway 地址", addr: ":8081", failure: "GATEWAY_REMOTE_URL"},
		{name: "禁止凭据", url: "http://user:password@gateway:8090", addr: ":8081", failure: "GATEWAY_REMOTE_URL"},
		{name: "禁止重写路径", url: "http://gateway:8090/internal", addr: ":8081", failure: "GATEWAY_REMOTE_URL"},
		{name: "禁止零端口", url: "http://gateway:8090", addr: ":0", failure: "CENTRAL_INTERNAL_ADDR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseRemoteGatewayOptions(tc.url, tc.addr)
			if tc.failure != "" {
				if err == nil || !strings.Contains(err.Error(), tc.failure) {
					t.Fatalf("配置错误 = %v，期望 %s", err, tc.failure)
				}
				return
			}
			if err != nil || (got != nil) != tc.remote {
				t.Fatalf("远端模式 = %t，错误 = %v", got != nil, err)
			}
		})
	}
}

// TestGatewayTransportKeepsInternalContract 验证远端转发和本地路由走各自的连接。
func TestGatewayTransportKeepsInternalContract(t *testing.T) {
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPost ||
			r.URL.RequestURI() != "/api/v1/internal/charge/start?limit=2" ||
			r.Header.Get("X-Service-Token") != "test-service-token" || string(body) != "payload" {
			t.Error("Gateway 收到的请求不符合原内部契约")
		}
		w.WriteHeader(http.StatusConflict)
	}))
	defer remote.Close()
	opts, err := parseRemoteGatewayOptions(remote.URL, "127.0.0.1:8081")
	if err != nil {
		t.Fatal(err)
	}
	local := localTransport{config.CentralServiceHost: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.RemoteAddr != "127.0.0.1:0" {
			t.Errorf("Central 未使用进程内通信")
		}
		w.WriteHeader(http.StatusAccepted)
	})}
	transport := newGatewayTransport(local, opts.target)
	defer transport.network.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	for _, tc := range []struct {
		host   string
		status int
	}{
		{config.GatewayServiceHost, http.StatusConflict},
		{config.CentralServiceHost, http.StatusAccepted},
	} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+tc.host+"/api/v1/internal/charge/start?limit=2", strings.NewReader("payload"))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("X-Service-Token", "test-service-token")
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != tc.status {
			t.Fatalf("%s 状态 = %d，期望 %d", tc.host, response.StatusCode, tc.status)
		}
	}
}

// TestGatewayTransportHonorsCancellation 验证远端取消传递到实际 HTTP 会话。
func TestGatewayTransportHonorsCancellation(t *testing.T) {
	started := make(chan struct{})
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer remote.Close()
	opts, err := parseRemoteGatewayOptions(remote.URL, "127.0.0.1:8081")
	if err != nil {
		t.Fatal(err)
	}
	transport := newGatewayTransport(nil, opts.target)
	defer transport.network.CloseIdleConnections()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, config.GatewayServiceURL+"/api/v1/internal/devices", nil)
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() {
		response, err := transport.RoundTrip(request)
		if response != nil {
			response.Body.Close()
		}
		finished <- err
	}()
	select {
	case <-started:
		cancel()
	case <-time.After(5 * time.Second):
		t.Fatal("Gateway 未收到请求")
	}
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("远端请求结果 = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("远端请求未随调用方取消")
	}
}

// TestRemoteDiagnosticsDoesNotForwardCredentials 验证聚合指标只转发目标路径。
func TestRemoteDiagnosticsDoesNotForwardCredentials(t *testing.T) {
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" || r.Header.Get("Authorization") != "" ||
			r.Header.Get("X-Service-Token") != "" || r.Header.Get("Cookie") != "" {
			t.Error("诊断请求携带了上游凭据")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer remote.Close()
	opts, err := parseRemoteGatewayOptions(remote.URL, ":8081")
	if err != nil {
		t.Fatal(err)
	}
	transport := newGatewayTransport(nil, opts.target)
	defer transport.network.CloseIdleConnections()
	router := transport.diagnostics()
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/metrics", http.StatusOK}, {"/api/v1/internal/devices", http.StatusNotFound},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
		r.Header.Set("Authorization", "Bearer test")
		r.Header.Set("X-Service-Token", "test-service-token")
		r.Header.Set("Cookie", "session=test")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("%s 返回 %d，期望 %d", tc.path, w.Code, tc.status)
		}
	}
}

// TestInternalCentralServerLimitsPaths 确认独立监听只把内部契约和健康检查交给 Central。
func TestInternalCentralServerLimitsPaths(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})
	server := internalCentralServer("127.0.0.1:8081", handler)
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/api/v1/internal/charge/authorize", http.StatusAccepted},
		{"/health/ready", http.StatusAccepted},
		{"/api/v1/admin/orders", http.StatusNotFound},
	} {
		w := httptest.NewRecorder()
		server.Handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil))
		if w.Code != tc.status {
			t.Fatalf("%s 返回 %d，期望 %d", tc.path, w.Code, tc.status)
		}
	}
}
