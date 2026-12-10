package adminapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"

	"wattharbor/internal/domain/device"
	"wattharbor/internal/domain/identity/token"
	"wattharbor/internal/platform/httpx"
)

func TestBatch32InputValidatorsAndParsers(t *testing.T) {
	// 1. 站点必须拒绝已移除的 code 字段。
	lon, lat := 121.47, 31.23
	name, status := "陆家嘴站", "active"
	code := "ST001"
	_, msg := (stationRequest{Code: &code, Name: &name, Longitude: &lon, Latitude: &lat, Status: &status}).validate(0)
	if msg == "" || msg == "站点参数无效：请检查名称、经纬度和状态" {
		t.Fatalf("期望拒绝 code 字段并返回专属提示，实际 %q", msg)
	}
	st, msg := (stationRequest{Name: &name, Longitude: &lon, Latitude: &lat, Status: &status}).validate(0)
	if msg != "" || st.Name != "陆家嘴站" {
		t.Fatalf("合法站点校验失败: msg=%q, item=%+v", msg, st)
	}

	// 2. 设备导入 dc589 超过 20 路端口必须被拦截。
	badDev := device.ImportDeviceRequest{ProtocolAdapter: "dc589", DeviceID: "dev12345", VendorID: 1, StationID: 1, PortCount: 21}
	if err := badDev.ValidatePorts(); err == nil {
		t.Fatalf("dc589 超过 20 路端口必须拒绝")
	}
	okDev := device.ImportDeviceRequest{ProtocolAdapter: "dc589", DeviceID: "dev12345", VendorID: 1, StationID: 1, PortCount: 20}
	if err := okDev.ValidatePorts(); err != nil {
		t.Fatalf("dc589 20 路端口应允许: %v", err)
	}

	// 3. 优惠券折扣解析（字符串/数字，最多两位小数，范围 (0, 100)）。
	for _, valid := range []string{`"85"`, `85.5`, `"9.95"`} {
		if pct, ok := parseCouponPercent(json.RawMessage(valid)); !ok || pct == nil {
			t.Fatalf("期望 %s 为合法折扣", valid)
		}
	}
	for _, invalid := range []string{`"0"`, `"100"`, `"85.123"`, `"abc"`} {
		if _, ok := parseCouponPercent(json.RawMessage(invalid)); ok {
			t.Fatalf("期望 %s 为非法折扣", invalid)
		}
	}

	// 4. 营销活动规则边界校验。
	now := time.Now().UTC()
	act := activityRequest{
		Name:        "首充赠券",
		TriggerType: "first_recharge",
		CouponID:    10,
		StartAt:     now.Add(-time.Hour).Format(time.RFC3339),
		EndAt:       now.Add(24 * time.Hour).Format(time.RFC3339),
	}
	if _, _, ok := act.parse(now); !ok {
		t.Fatalf("合法首充活动应通过校验")
	}
	act.TriggerType = "threshold_redeem"
	act.ThresholdCents = 0
	if _, _, ok := act.parse(now); ok {
		t.Fatalf("threshold_redeem 门槛为 0 时必须拒绝")
	}
	// 只有历史邀请活动的显式停用请求可以通过写入前的类型与状态校验。
	invite := activityRequest{TriggerType: "invite_reward", Status: "disabled"}
	if invite.allowsWrite(false) || !invite.allowsWrite(true) {
		t.Fatal("邀请活动不可新建，但历史记录可以停用")
	}
	invite.Status = ""
	if invite.allowsWrite(true) {
		t.Fatal("未明确提供停用状态的邀请规则更新应拒绝")
	}
	invite.Status = "active"
	if invite.allowsWrite(false) || invite.allowsWrite(true) {
		t.Fatal("邀请活动不可创建为启用或通过更新启用")
	}

	// 5. 充值记录严格分页参数校验。
	if _, bad := parseStrictPageOnly("page=1&foo=bar"); bad == "" {
		t.Fatalf("期望拒绝未知查询参数 foo")
	}
	if pg, bad := parseStrictPageOnly("page=2&page_size=50"); bad != "" || pg.Number != 2 || pg.Size != 50 {
		t.Fatalf("合法分页解析失败: %+v bad=%q", pg, bad)
	}
}

func TestBatch32RoutesMountedWithoutAmbiguity(t *testing.T) {
	jwtSvc, err := token.New("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("JWT 初始化失败: %v", err)
	}
	svc, err := NewService(Dependencies{JWT: jwtSvc})
	if err != nil {
		t.Fatalf("NewService 失败: %v", err)
	}

	env := config.NewEnv(map[string]string{
		"APP_ENV":     "testing",
		"APP_KEY":     "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"LOG_CHANNEL": "stderr",
	})
	app, err := laravel.New(laravel.Options{
		Env:    env,
		Errors: httpx.LaravelErrorHandler(),
		Routes: laravel.Routes{
			Bare: func(route *routing.Router, _ *config.Config) {
				RegisterRoutes(route, svc)
			},
		},
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Global.Append(
				httpx.LaravelRequestIDMiddleware{},
				httpx.LaravelMethodNotAllowedMiddleware{},
			)
		},
	})
	if err != nil {
		t.Fatalf("创建 Laravel App 失败: %v", err)
	}
	defer func() { _ = app.Close() }()

	// 未携带凭据访问新挂载的接口，验证全部路由已注册且返回 JSON 401/1001 或 503（而非 404）。
	cases := []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodGet, "/api/v1/admin/vendors", nil},
		{http.MethodGet, "/api/v1/admin/vendor-options", nil},
		{http.MethodGet, "/api/v1/admin/stations", nil},
		{http.MethodGet, "/api/v1/admin/devices", nil},
		{http.MethodGet, "/api/v1/admin/device-imports", nil},
		{http.MethodGet, "/api/v1/admin/settings/charging-schemes", nil},
		{http.MethodPost, "/api/v1/admin/settings/charging-schemes/preview", []byte(`{}`)},
		{http.MethodPost, "/api/v1/admin/settings/charging-schemes/apply", []byte(`{}`)},
		{http.MethodGet, "/api/v1/admin/announcements", nil},
		{http.MethodGet, "/api/v1/admin/alerts", nil},
		{http.MethodGet, "/api/v1/admin/device-fault-reports", nil},
		{http.MethodGet, "/api/v1/admin/device-fault-reports/1/assignees", nil},
		{http.MethodGet, "/api/v1/admin/feedback", nil},
		{http.MethodGet, "/api/v1/admin/coupons", nil},
		{http.MethodGet, "/api/v1/admin/coupon-activities", nil},
		{http.MethodGet, "/api/v1/admin/users", nil},
		{http.MethodGet, "/api/v1/admin/users/1", nil},
		{http.MethodGet, "/api/v1/admin/users/1/recharges", nil},
		{http.MethodGet, "/api/v1/admin/online-cards", nil},
		{http.MethodPost, "/api/v1/admin/online-cards/bind", []byte(`{}`)},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewReader(tc.body))
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code == http.StatusNotFound {
			t.Fatalf("路由 %s %s 返回 404，疑似未挂载", tc.method, tc.path)
		}
		if rec.Code != http.StatusServiceUnavailable && rec.Code != http.StatusUnauthorized {
			t.Fatalf("路由 %s %s 无依赖/无凭据返回意外状态码: %d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

func TestParseOptionalBoolQuery(t *testing.T) {
	if val, ok := parseOptionalBoolQuery("page=1", "online"); !ok || val != nil {
		t.Fatalf("缺失参数应返回 (nil, true)，实际 (%v, %v)", val, ok)
	}
	if val, ok := parseOptionalBoolQuery("online=", "online"); !ok || val != nil {
		t.Fatalf("空参数应返回 (nil, true)，实际 (%v, %v)", val, ok)
	}
	if val, ok := parseOptionalBoolQuery("online=true", "online"); !ok || val == nil || !*val {
		t.Fatalf("online=true 解析失败: (%v, %v)", val, ok)
	}
	if val, ok := parseOptionalBoolQuery("online=false", "online"); !ok || val == nil || *val {
		t.Fatalf("online=false 解析失败: (%v, %v)", val, ok)
	}
	for _, bad := range []string{"online=1", "online=yes", "online=true&online=false"} {
		if val, ok := parseOptionalBoolQuery(bad, "online"); ok || val != nil {
			t.Fatalf("非法参数 %q 必须拒绝，实际 (%v, %v)", bad, val, ok)
		}
	}
}
