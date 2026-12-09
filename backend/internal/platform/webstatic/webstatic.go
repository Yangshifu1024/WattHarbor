// Package webstatic 负责后台（/admin/）与用户 H5（/h5/）前端静态资源及 SPA 回退托管。
package webstatic

import (
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"go.laravel.com/routing"
	"go.laravel.com/web"
)

// ValidateRoot 校验已配置 WEB_ROOT 下 admin/index.html 与 h5/index.html 存在且为常规文件。
func ValidateRoot(root string) error {
	trimmed := strings.TrimSpace(root)
	if trimmed == "" {
		return nil
	}
	for _, folder := range []string{"admin", "h5"} {
		indexPath := filepath.Join(trimmed, folder, "index.html")
		info, err := os.Stat(indexPath)
		if err != nil {
			return fmt.Errorf("读取 %s 首页失败: %w", folder, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s 首页不是文件: %s", folder, indexPath)
		}
	}
	return nil
}

// RegisterRoutes 在公开路由器上挂载 `/` 临时重定向及可选的 `/admin/*`、`/h5/*` 静态资源与 SPA 回退路由。
func RegisterRoutes(route *routing.Router, root string) {
	if route == nil {
		return
	}
	route.Get("/", func(_ *web.Request) *web.Response {
		return web.Redirect("/admin/").WithStatus(http.StatusTemporaryRedirect)
	})

	trimmed := strings.TrimSpace(root)
	if trimmed == "" {
		return
	}
	for _, entry := range []struct {
		prefix string
		folder string
	}{
		{prefix: "/admin", folder: "admin"},
		{prefix: "/h5", folder: "h5"},
	} {
		target := entry.prefix + "/"
		dir := filepath.Join(trimmed, entry.folder)
		handler := spaHandler(dir, target)
		rootRedirectOrSPA := func(prefixNoSlash, redirectTarget string, next web.Handler) web.Handler {
			return func(r *web.Request) *web.Response {
				if r.Request != nil && r.Request.URL.Path == prefixNoSlash {
					loc := redirectTarget
					if r.Request.URL.RawQuery != "" {
						loc += "?" + r.Request.URL.RawQuery
					}
					return web.Redirect(loc).WithStatus(http.StatusMovedPermanently)
				}
				return next(r)
			}
		}(entry.prefix, target, handler)
		route.Get(entry.prefix, rootRedirectOrSPA)
		route.Get(target+"{path...}", handler)
	}
}

func spaHandler(dir, prefix string) web.Handler {
	return web.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rootFS, err := os.OpenRoot(dir)
		if err != nil {
			http.NotFound(w, req)
			return
		}
		defer func() { _ = rootFS.Close() }()

		fsView := rootFS.FS()
		rel := strings.TrimPrefix(req.URL.Path, prefix)
		cleaned := strings.TrimPrefix(path.Clean("/"+rel), "/")
		if cleaned != "" && cleaned != "." {
			if info, statErr := rootFS.Stat(cleaned); statErr == nil && !info.IsDir() {
				http.ServeFileFS(w, req, fsView, cleaned) //nolint:gosec // 已通过 os.OpenRoot 与 path.Clean 限定在静态根目录内
				return
			}
		}
		http.ServeFileFS(w, req, fsView, "index.html")
	}))
}
