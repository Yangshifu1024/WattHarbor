package metrics

import (
	"strings"
	"testing"
	"time"
)

func TestRouteLabelAndRender(t *testing.T) {
	if got := RouteLabel("/api/v1/user/charge/{order_no}"); got != "/api/v1/user/charge/:order_no" {
		t.Fatalf("路由标签转换不符: %q", got)
	}
	if got := RouteLabel(""); got != "unmatched" {
		t.Fatalf("空路由应标记为 unmatched，实际为 %q", got)
	}

	c, err := New("central", "0.1.0-test", nil)
	if err != nil {
		t.Fatalf("创建收集器失败: %v", err)
	}
	c.Observe("GET", "/api/v1/admin/roles/{id}", 200, 12*time.Millisecond)
	out, err := c.Render("gateway_tcp_connections 2\n")
	if err != nil {
		t.Fatalf("渲染指标失败: %v", err)
	}
	for _, want := range []string{
		`wattharbor_http_requests_total{method="GET",route="/api/v1/admin/roles/:id",status="200"} 1`,
		`wattharbor_service_info{service="central"} 1`,
		`wattharbor_build_info{service="central",runtime="go",version="0.1.0-test"} 1`,
		`wattharbor_uptime_seconds{service="central"}`,
		`gateway_tcp_connections 2`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("指标输出缺少 %q:\n%s", want, out)
		}
	}
}
