package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRequestIDValidationAndGeneration(t *testing.T) {
	if got := ResolveRequestID("  req_123-ABC  "); got != "req_123-ABC" {
		t.Fatalf("合法请求编号应原样透传，实际为 %q", got)
	}
	for _, bad := range []string{"", "bad space", "中文", strings.Repeat("a", 129)} {
		got := ResolveRequestID(bad)
		if len(got) != 32 || got == bad {
			t.Fatalf("非法请求编号 %q 应生成 32 位随机 hex，实际为 %q", bad, got)
		}
	}
}

func TestServiceTokenMiddlewareAndEnvelope(t *testing.T) {
	expected := TokenDigest("top-secret-token")
	protected := RequestIDMiddleware(ServiceTokenMiddleware(expected)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Respond(w, RequestIDFromContext(r.Context()), http.StatusOK, 0, "ok", map[string]bool{"ok": true})
	})))

	// 1. 缺少或错误令牌：返回 401、code=1001、no-store 与回传 X-Request-Id。
	req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/ping", nil)
	req.Header.Set("X-Request-Id", "trace-unauth-1")
	req.Header.Set("X-Service-Token", "wrong")
	rec := httptest.NewRecorder()
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("期望 401，实际 %d", rec.Code)
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("X-Request-Id") != "trace-unauth-1" {
		t.Fatalf("响应头不符合预期: %+v", rec.Header())
	}
	var env Envelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("响应解码失败: %v", err)
	}
	if env.Code != 1001 || env.Message != "service token invalid" || env.RequestID != "trace-unauth-1" || env.TraceID != "trace-unauth-1" {
		t.Fatalf("信封内容不符合预期: %+v", env)
	}

	// 2. 正确令牌：返回 200 与业务数据。
	reqOK := httptest.NewRequest(http.MethodGet, "/api/v1/internal/ping", nil)
	reqOK.Header.Set("X-Service-Token", "top-secret-token")
	recOK := httptest.NewRecorder()
	protected.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", recOK.Code)
	}
	if err := json.Unmarshal(recOK.Body.Bytes(), &env); err != nil {
		t.Fatalf("响应解码失败: %v", err)
	}
	if env.Code != 0 || env.RequestID == "" || env.RequestID != recOK.Header().Get("X-Request-Id") {
		t.Fatalf("成功响应信封异常: %+v", env)
	}
}
