// Package management 负责后台管理接口装配面（/api/v1/admin/*），与 user、central 装配面互不引用。
package management

import (
	"net/http"

	"go.laravel.com/routing"
	"go.laravel.com/web"

	"wattharbor/internal/platform/httpapi"
)

// RegisterRoutes 在公开路由器上注册管理后台 API 路由骨架。
// 后续阶段将在此挂载后台 JWT/MFA 中间件、shipfastlabs/grant Policy 与 DataScope 校验。
func RegisterRoutes(route *routing.Router) {
	admin := route.Prefix("/api/v1/admin")
	admin.Get("/ping", func(r *web.Request) *web.Response {
		return httpapi.WebRespond(httpapi.RequestIDFromContext(r.Context()), http.StatusOK, 0, "ok", map[string]string{
			"surface": "management",
		})
	})
}
