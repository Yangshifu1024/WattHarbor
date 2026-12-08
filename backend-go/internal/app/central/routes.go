// Package central 负责受控内网装配面（/api/v1/internal/*），与 management、user 互不引用。
package central

import (
	"net/http"

	"go.laravel.com/routing"
	"go.laravel.com/web"

	"wattharbor/internal/platform/httpapi"
)

// RegisterInternalRoutes 在受控内网路由器上注册受服务令牌保护的内部接口骨架。
func RegisterInternalRoutes(route *routing.Router, expectedToken [32]byte) {
	internal := route.Prefix("/api/v1/internal").Middleware(httpapi.LaravelServiceTokenMiddleware{
		Expected: expectedToken,
	})
	internal.Get("/ping", func(r *web.Request) *web.Response {
		return httpapi.WebRespond(httpapi.RequestIDFromContext(r.Context()), http.StatusOK, 0, "ok", map[string]string{
			"surface": "central-internal",
		})
	})
}
