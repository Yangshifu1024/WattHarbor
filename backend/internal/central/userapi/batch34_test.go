package userapi

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBatch34UserStationAndChargeRoutesMounted(t *testing.T) {
	app := mountUserApp(t, nil)

	routes := []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodGet, "/api/v1/user/station/nearby", nil},
		{http.MethodGet, "/api/v1/user/station/1", nil},
		{http.MethodPost, "/api/v1/user/charge/stop", []byte(`{}`)},
		{http.MethodGet, "/api/v1/user/charge/ongoing", nil},
		{http.MethodGet, "/api/v1/user/charge/ongoing/curve", nil},
		{http.MethodGet, "/api/v1/user/charge/ongoing/snapshot", nil},
		{http.MethodGet, "/api/v1/user/charge/history", nil},
		{http.MethodGet, "/api/v1/user/charge/C20261201000000DEV01/curve", nil},
		{http.MethodGet, "/api/v1/user/charge/C20261201000000DEV01", nil},
	}
	for _, tc := range routes {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewReader(tc.body))
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code == http.StatusNotFound {
			t.Fatalf("C 端路由 %s %s 返回 404，疑似未挂载或路由匹配冲突", tc.method, tc.path)
		}
	}

	// 验证无效站点 ID 返回 400（而非 503）。
	badStation := httptest.NewRequest(http.MethodGet, "/api/v1/user/station/0", nil)
	badRec := httptest.NewRecorder()
	app.ServeHTTP(badRec, badStation)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("站点 ID 0 期望 400，实际 %d body=%s", badRec.Code, badRec.Body.String())
	}
}
