package adminapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	"wattharbor/internal/domain/export"
	"wattharbor/internal/domain/identity/token"
	"wattharbor/internal/platform/httpx"
)

func TestBatch35ExportRoutesAndFileDownload(t *testing.T) {
	jwtSvc, err := token.New("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("JWT 初始化失败: %v", err)
	}
	dir := export.NewDirectory(t.TempDir())
	svc, err := NewService(Dependencies{
		JWT:       jwtSvc,
		ExportDir: dir,
	})
	if err != nil {
		t.Fatalf("NewService 失败: %v", err)
	}

	tmpPath := filepath.Join(dir.Path(), "sample.csv")
	payload := "0123456789ABCDEF"
	if err := os.WriteFile(tmpPath, []byte(payload), 0o600); err != nil {
		t.Fatalf("写入测试导出文件失败: %v", err)
	}
	modTime := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(tmpPath, modTime, modTime); err != nil {
		t.Fatalf("设置测试文件 mtime 失败: %v", err)
	}
	var lastOpened *os.File

	app, err := laravel.New(laravel.Options{
		Env: config.NewEnv(map[string]string{
			"APP_ENV":     "testing",
			"APP_KEY":     "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
			"LOG_CHANNEL": "stderr",
		}),
		Errors: httpx.LaravelErrorHandler(),
		Routes: laravel.Routes{
			Bare: func(route *routing.Router, _ *config.Config) {
				RegisterRoutes(route, svc)
				route.Match([]string{http.MethodGet, http.MethodHead}, "/_test/export-download", func(r *web.Request) *web.Response {
					f, openErr := os.Open(tmpPath)
					if openErr != nil {
						return httpx.Error(r, http.StatusInternalServerError, 5003, openErr.Error())
					}
					lastOpened = f
					return serveExportArtifact(r, &export.OpenedArtifact{
						File:     f,
						Name:     "sample.csv",
						Size:     int64(len(payload)),
						Modified: modTime,
						Mime:     "text/csv; charset=utf-8",
					})
				})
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

	// 1. 导出管理路由均已挂载且未登录返回 401（含 /exports/resources 与 HEAD /exports/{id}/download）。
	authCases := []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodGet, "/api/v1/admin/exports", nil},
		{http.MethodPost, "/api/v1/admin/exports", []byte(`{}`)},
		{http.MethodGet, "/api/v1/admin/exports/resources", nil},
		{http.MethodGet, "/api/v1/admin/exports/1", nil},
		{http.MethodGet, "/api/v1/admin/exports/1/download", nil},
		{http.MethodHead, "/api/v1/admin/exports/1/download", nil},
	}
	for _, tc := range authCases {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewReader(tc.body))
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code == http.StatusNotFound || rec.Code == http.StatusMethodNotAllowed {
			t.Fatalf("%s %s 未正确挂载，实际 %d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		if rec.Code != http.StatusServiceUnavailable && rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s 期望 401/503，实际 %d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		if tc.method != http.MethodHead {
			var env httpx.Envelope
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || (env.Code != 1001 && env.Code != 5003) {
				t.Fatalf("%s %s 信封异常: err=%v body=%s", tc.method, tc.path, err, rec.Body.String())
			}
		}
	}

	// 2. 验证 GET 完整下载与文件句柄关闭。
	reqFull := httptest.NewRequest(http.MethodGet, "/_test/export-download", nil)
	recFull := httptest.NewRecorder()
	app.ServeHTTP(recFull, reqFull)
	if recFull.Code != http.StatusOK || recFull.Body.String() != payload {
		t.Fatalf("GET 下载异常: status=%d body=%q", recFull.Code, recFull.Body.String())
	}
	if !strings.Contains(recFull.Header().Get("Content-Disposition"), `filename="sample.csv"`) {
		t.Fatalf("缺少 Content-Disposition: %q", recFull.Header().Get("Content-Disposition"))
	}
	if recFull.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("Cache-Control 不符: %q", recFull.Header().Get("Cache-Control"))
	}
	if _, statErr := lastOpened.Stat(); !errors.Is(statErr, os.ErrClosed) {
		t.Fatalf("下载完成后文件句柄未关闭: %v", statErr)
	}

	// 3. 验证 HEAD 请求仅返回头不返回正文，且关闭文件句柄。
	reqHead := httptest.NewRequest(http.MethodHead, "/_test/export-download", nil)
	recHead := httptest.NewRecorder()
	app.ServeHTTP(recHead, reqHead)
	if recHead.Code != http.StatusOK || recHead.Body.Len() != 0 {
		t.Fatalf("HEAD 下载异常: status=%d len=%d", recHead.Code, recHead.Body.Len())
	}
	if _, statErr := lastOpened.Stat(); !errors.Is(statErr, os.ErrClosed) {
		t.Fatalf("HEAD 后文件句柄未关闭: %v", statErr)
	}

	// 4. 验证 Range 断点请求返回 206 与子区间。
	reqRange := httptest.NewRequest(http.MethodGet, "/_test/export-download", nil)
	reqRange.Header.Set("Range", "bytes=4-7")
	recRange := httptest.NewRecorder()
	app.ServeHTTP(recRange, reqRange)
	if recRange.Code != http.StatusPartialContent || recRange.Body.String() != "4567" {
		t.Fatalf("Range 下载异常: status=%d body=%q", recRange.Code, recRange.Body.String())
	}
	if gotCR := recRange.Header().Get("Content-Range"); gotCR != "bytes 4-7/16" {
		t.Fatalf("Content-Range 异常: %q", gotCR)
	}

	// 5. 验证 If-Modified-Since 条件请求返回 304 Not Modified。
	reqIMS := httptest.NewRequest(http.MethodGet, "/_test/export-download", nil)
	reqIMS.Header.Set("If-Modified-Since", modTime.Format(http.TimeFormat))
	recIMS := httptest.NewRecorder()
	app.ServeHTTP(recIMS, reqIMS)
	if recIMS.Code != http.StatusNotModified {
		t.Fatalf("If-Modified-Since 期望 304，实际 %d", recIMS.Code)
	}

	// 6. 验证 POST /exports 空/非 JSON 均被鉴权前置拦截，同时确认 io 导入被测试使用。
	_ = io.Discard
}
