package prepare

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func writeEnvelope(w http.ResponseWriter, code int, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code":    code,
		"message": "ok",
		"data":    data,
	})
}

func TestRunCreatesAllAndPreservesUint64Precision(t *testing.T) {
	const (
		largeVendorID  uint64 = 9007199254740993 // 2^53 + 1，校验无浮点精度丢失
		largeStationID uint64 = 9007199254740995
		largeTplID     uint64 = 9007199254740997
	)
	var posts []string
	var importedVendorID, importedStationID, appliedStationID, appliedTplID uint64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts = append(posts, r.URL.Path)
		}
		if r.URL.Path != "/api/v1/admin/auth/login" && r.Header.Get("Authorization") != "Bearer test-jwt" {
			t.Fatalf("缺少或错误的 Authorization 头: %q", r.Header.Get("Authorization"))
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/admin/auth/login":
			writeEnvelope(w, 0, map[string]any{"token": "test-jwt"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/vendors":
			writeEnvelope(w, 0, map[string]any{"items": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/admin/vendors":
			writeEnvelope(w, 0, map[string]any{"id": largeVendorID, "vendor_code": localVendorCode})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/stations":
			writeEnvelope(w, 0, map[string]any{"items": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/admin/stations":
			writeEnvelope(w, 0, map[string]any{"id": largeStationID, "name": localStationName})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/devices":
			writeEnvelope(w, 0, map[string]any{"items": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/admin/device-imports":
			var body deviceImportRequest
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("解码 device-imports 失败: %v", err)
			}
			if len(body.Devices) != 2 {
				t.Fatalf("期望导入 2 台设备，实际 %d", len(body.Devices))
			}
			importedVendorID = body.Devices[0].VendorID
			importedStationID = body.Devices[0].StationID
			writeEnvelope(w, 0, map[string]any{"imported": 2})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/settings/charging-schemes":
			writeEnvelope(w, 0, map[string]any{"items": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/admin/settings/charging-schemes":
			writeEnvelope(w, 0, map[string]any{"id": largeTplID})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/stations/9007199254740995/charging-scheme":
			writeEnvelope(w, 0, map[string]any{"scheme": nil})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/admin/settings/charging-schemes/apply":
			var body pricingApplyRequest
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("解码 apply 失败: %v", err)
			}
			appliedStationID = body.StationID
			appliedTplID = body.TemplateID
			if body.TemplateVersion != 1 {
				t.Fatalf("期望默认模板版本为 1，实际 %d", body.TemplateVersion)
			}
			writeEnvelope(w, 0, map[string]any{"version": 1})
		default:
			t.Fatalf("未预期的请求: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	var out bytes.Buffer
	err := Run(context.Background(), Options{
		APIBaseURL: srv.URL + "/api/v1",
		HTTPClient: srv.Client(),
		Stdout:     &out,
	})
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if importedVendorID != largeVendorID || importedStationID != largeStationID {
		t.Fatalf("导入设备 ID 精度丢失: vendor=%d station=%d", importedVendorID, importedStationID)
	}
	if appliedStationID != largeStationID || appliedTplID != largeTplID {
		t.Fatalf("应用方案 ID 精度丢失: station=%d tpl=%d", appliedStationID, appliedTplID)
	}
	wantPosts := strings.Join([]string{
		"/api/v1/admin/auth/login",
		"/api/v1/admin/vendors",
		"/api/v1/admin/stations",
		"/api/v1/admin/device-imports",
		"/api/v1/admin/settings/charging-schemes",
		"/api/v1/admin/settings/charging-schemes/apply",
	}, ",")
	if got := strings.Join(posts, ","); got != wantPosts {
		t.Fatalf("POST 顺序不匹配:\n got: %s\nwant: %s", got, wantPosts)
	}
	if !strings.Contains(out.String(), "ready [5348240514082652, 5348240514082653]") {
		t.Fatalf("缺少就绪输出: %s", out.String())
	}
}

func TestRunIdempotentWhenAlreadyPrepared(t *testing.T) {
	var postCount int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			postCount++
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/admin/auth/login":
			writeEnvelope(w, 0, map[string]any{"access_token": "jwt-2"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/vendors":
			writeEnvelope(w, 0, map[string]any{"items": []any{map[string]any{"id": 10, "vendor_code": localVendorCode}}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/stations":
			writeEnvelope(w, 0, map[string]any{"items": []any{map[string]any{"id": 20, "name": localStationName}}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/devices":
			writeEnvelope(w, 0, map[string]any{"items": []any{
				map[string]any{"device_id": simulatorDevice1},
				map[string]any{"device_id": simulatorDevice2},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/settings/charging-schemes":
			writeEnvelope(w, 0, map[string]any{"items": []any{
				map[string]any{"id": 30, "version": 2, "scheme": map[string]any{"name": localSchemeName}},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/stations/20/charging-scheme":
			writeEnvelope(w, 0, map[string]any{"scheme": map[string]any{"name": localSchemeName}})
		default:
			t.Fatalf("幂等重跑不应发出额外请求: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	var out bytes.Buffer
	err := Run(context.Background(), Options{
		APIBaseURL: srv.URL + "/api/v1",
		HTTPClient: srv.Client(),
		Stdout:     &out,
	})
	if err != nil {
		t.Fatalf("幂等重跑失败: %v", err)
	}
	if postCount != 1 {
		t.Fatalf("幂等重跑应仅发送登录 1 次 POST，实际 %d", postCount)
	}
}

func TestRunReturnsErrorOnBusinessFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeEnvelope(w, 1001, nil)
	}))
	defer srv.Close()

	err := Run(context.Background(), Options{
		APIBaseURL: srv.URL + "/api/v1",
		HTTPClient: srv.Client(),
	})
	if err == nil || !strings.Contains(err.Error(), "code=1001") {
		t.Fatalf("期望返回业务错误码 1001，实际: %v", err)
	}
}
