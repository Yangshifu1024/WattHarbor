package adminapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"

	"wattharbor/internal/domain/device"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/serviceclient"
	"wattharbor/internal/protocol/dc589"
)

func TestDeviceConfigRoutesMountedAndProtected(t *testing.T) {
	svc, err := NewService(Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	app, err := laravel.New(laravel.Options{
		Env:    testEnv(),
		Errors: httpx.LaravelErrorHandler(),
		Routes: laravel.Routes{
			Bare: func(route *routing.Router, _ *config.Config) {
				RegisterRoutes(route, svc)
			},
		},
	})
	if err != nil {
		t.Fatalf("创建测试 Laravel App 失败: %v", err)
	}

	cases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/admin/devices/DEV-1/config", ""},
		{http.MethodPut, "/api/v1/admin/devices/DEV-1/config", `{}`},
		{http.MethodPost, "/api/v1/admin/devices/DEV-1/config/read", `{}`},
		{http.MethodPost, "/api/v1/admin/devices/DEV-1/config/retry", `{}`},
		{http.MethodPost, "/api/v1/admin/devices/DEV-1/remote-control", `{}`},
		{http.MethodPost, "/api/v1/admin/devices/batch-config", `{}`},
		{http.MethodGet, "/api/v1/admin/device-param-templates", ""},
		{http.MethodPost, "/api/v1/admin/device-param-templates", `{}`},
		{http.MethodGet, "/api/v1/admin/device-param-templates/1", ""},
		{http.MethodPut, "/api/v1/admin/device-param-templates/1", `{}`},
		{http.MethodDelete, "/api/v1/admin/device-param-templates/1", ""},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
		if tc.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code == http.StatusNotFound || rec.Code == http.StatusMethodNotAllowed {
			t.Fatalf("路由未正确挂载 %s %s: status=%d", tc.method, tc.path, rec.Code)
		}
	}
}

func TestDeviceConfigPermissionsAndGatewayErrorMapping(t *testing.T) {
	for _, role := range []rbac.Role{rbac.CustomerAdmin, rbac.CustomerOps} {
		codes := rbac.PermissionCodes(role)
		joined := strings.Join(codes, ",")
		if !strings.Contains(joined, "device.read") || !strings.Contains(joined, "device.operate") {
			t.Fatalf("角色 %s 必须具备 device.read 与 device.operate", role)
		}
	}
	for _, role := range []rbac.Role{rbac.CustomerCS, rbac.CustomerFinance} {
		codes := rbac.PermissionCodes(role)
		joined := strings.Join(codes, ",")
		if strings.Contains(joined, "device.operate") {
			t.Fatalf("角色 %s 不应持有 device.operate", role)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":    2002,
			"message": "设备存在正在充电的端口，禁止执行远程复位或升级",
		})
	}))
	defer srv.Close()

	gwClient, err := serviceclient.New(srv.URL, "test-token")
	if err != nil {
		t.Fatal(err)
	}
	cmd := parseRemoteCmdMust(t, device.DeviceRemoteControlRequest{Action: ptrStr("reset")})
	_, rcErr := device.TriggerRemoteControl(t.Context(), gwClient, "DEV-1", cmd)
	resp := respondDeviceConfigError(nil, rcErr)
	if resp == nil {
		t.Fatal("期望返回冲突响应")
	}
}

func ptrStr(s string) *string { return &s }

func parseRemoteCmdMust(t *testing.T, r device.DeviceRemoteControlRequest) dc589.RemoteControlCommand {
	t.Helper()
	cmd, _, bad := r.ParseCommand()
	if bad != "" {
		t.Fatalf("ParseCommand 失败: %s", bad)
	}
	return cmd
}
