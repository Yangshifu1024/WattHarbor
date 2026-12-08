// Package user 负责面向 C 端与支付回调的公开接口装配面（/api/v1/user/*、/api/v1/public/*），与 management、central 互不引用。
package user

import (
	"net/http"

	"go.laravel.com/routing"
	"go.laravel.com/web"

	"wattharbor/internal/platform/httpapi"
)

// RegisterRoutes 在公开路由器上注册用户端与公开查询接口路由骨架。
func RegisterRoutes(route *routing.Router) {
	u := route.Prefix("/api/v1/user")
	u.Get("/ping", func(r *web.Request) *web.Response {
		return httpapi.WebRespond(httpapi.RequestIDFromContext(r.Context()), http.StatusOK, 0, "ok", map[string]string{
			"surface": "user",
		})
	})
}
