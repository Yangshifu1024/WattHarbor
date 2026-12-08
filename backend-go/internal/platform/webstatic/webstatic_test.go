package webstatic

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"

	"wattharbor/internal/platform/httpapi"
)

func TestValidateRootAndSPAServing(t *testing.T) {
	if err := ValidateRoot(""); err != nil {
		t.Fatalf("空 WEB_ROOT 不应报错: %v", err)
	}

	tmp := t.TempDir()
	if err := ValidateRoot(tmp); err == nil {
		t.Fatal("缺少 admin/h5 index.html 时应报错")
	}

	adminDir := filepath.Join(tmp, "admin")
	h5Dir := filepath.Join(tmp, "h5")
	if err := os.MkdirAll(filepath.Join(adminDir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(h5Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adminDir, "index.html"), []byte("<html>admin-index</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adminDir, "assets", "app.js"), []byte("console.log('ok');"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h5Dir, "index.html"), []byte("<html>h5-index</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ValidateRoot(tmp); err != nil {
		t.Fatalf("合法 WEB_ROOT 校验失败: %v", err)
	}

	app, err := laravel.New(laravel.Options{
		Env: config.NewEnv(map[string]string{
			"APP_ENV":     "testing",
			"APP_KEY":     "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
			"LOG_CHANNEL": "stderr",
		}),
		Routes: laravel.Routes{
			Bare: func(route *routing.Router, _ *config.Config) {
				RegisterRoutes(route, tmp)
			},
		},
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Global.Append(httpapi.LaravelRequestIDMiddleware{})
		},
	})
	if err != nil {
		t.Fatalf("创建测试应用失败: %v", err)
	}
	defer func() { _ = app.Close() }()

	// `/` -> 307 /admin/
	recRoot := httptest.NewRecorder()
	app.ServeHTTP(recRoot, httptest.NewRequest(http.MethodGet, "/", nil))
	if recRoot.Code != http.StatusTemporaryRedirect || recRoot.Header().Get("Location") != "/admin/" {
		t.Fatalf("GET / 期望 307 -> /admin/，实际 %d location=%q", recRoot.Code, recRoot.Header().Get("Location"))
	}

	// `/admin?tab=1` -> 301 /admin/?tab=1
	recAdminSlash := httptest.NewRecorder()
	app.ServeHTTP(recAdminSlash, httptest.NewRequest(http.MethodGet, "/admin?tab=1", nil))
	if recAdminSlash.Code != http.StatusMovedPermanently || recAdminSlash.Header().Get("Location") != "/admin/?tab=1" {
		t.Fatalf("GET /admin?tab=1 期望 301 -> /admin/?tab=1，实际 %d location=%q", recAdminSlash.Code, recAdminSlash.Header().Get("Location"))
	}

	// `/admin/assets/app.js` -> 静态文件直出
	recAsset := httptest.NewRecorder()
	app.ServeHTTP(recAsset, httptest.NewRequest(http.MethodGet, "/admin/assets/app.js", nil))
	if recAsset.Code != http.StatusOK || recAsset.Body.String() != "console.log('ok');" {
		t.Fatalf("静态资产响应异常: %d body=%q", recAsset.Code, recAsset.Body.String())
	}

	// `/admin/orders/123` -> SPA 回退到 admin/index.html
	recSPA := httptest.NewRecorder()
	app.ServeHTTP(recSPA, httptest.NewRequest(http.MethodGet, "/admin/orders/123", nil))
	if recSPA.Code != http.StatusOK || recSPA.Body.String() != "<html>admin-index</html>" {
		t.Fatalf("SPA 回退响应异常: %d body=%q", recSPA.Code, recSPA.Body.String())
	}

	// `/h5/user/wallet` -> SPA 回退到 h5/index.html
	recH5 := httptest.NewRecorder()
	app.ServeHTTP(recH5, httptest.NewRequest(http.MethodGet, "/h5/user/wallet", nil))
	if recH5.Code != http.StatusOK || recH5.Body.String() != "<html>h5-index</html>" {
		t.Fatalf("H5 SPA 回退响应异常: %d body=%q", recH5.Code, recH5.Body.String())
	}
}
