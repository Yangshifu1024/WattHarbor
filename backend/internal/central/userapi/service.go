// Package userapi 负责 C 端用户接口装配面（/api/v1/user/*），与 management、central 装配面互不引用。
package userapi

import (
	"context"
	"database/sql"
	"net/http"

	goredis "github.com/redis/go-redis/v9"
	"go.laravel.com/web"

	"wattharbor/internal/domain/customer"
	"wattharbor/internal/domain/identity/token"
	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/integration/wechat"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/serviceclient"
)

type userIDContextKey struct{}

// UserAuthMiddleware 校验 C 端用户 Bearer JWT、Redis 活跃会话与账号启用状态。
// 认证通过后将用户 ID 写入请求上下文；失败时通过 web.Fail 返回约定错误信封。
type UserAuthMiddleware struct {
	// Service 为提供认证依赖的 C 端用户服务实例。
	Service *Service
	// EnglishErrors 为 true 时使用历史英文认证错误提示（用于 /profile 与 /charge/stop）。
	EnglishErrors bool
}

// Handle 执行 C 端用户认证并将用户 ID 注入请求上下文。
func (m UserAuthMiddleware) Handle(r *web.Request, next web.Next) *web.Response {
	userID, authErr := m.Service.authenticate(r)
	if authErr != customer.AuthErrNone {
		return web.Fail(authFailureError(authErr, m.EnglishErrors))
	}
	return next(r.WithContext(withUserID(r.Context(), userID)))
}

// Dependencies 描述 C 端用户装配面所需的运行期依赖集合。
type Dependencies struct {
	DB              *sql.DB
	Cache           *goredis.Client
	JWT             *token.Service
	LoginChannel    *wechat.LoginChannel
	Gateway         *serviceclient.Client
	PaymentProvider *paychannel.Provider
	AppID           string
}

// Service 封装 C 端用户路由共享依赖与通用响应辅助逻辑。
type Service struct {
	db              *sql.DB
	cache           *goredis.Client
	jwt             *token.Service
	login           *wechat.LoginChannel
	gateway         *serviceclient.Client
	paymentProvider *paychannel.Provider
	appID           string
}

// NewService 初始化 C 端用户服务实例。
func NewService(deps Dependencies) (*Service, error) {
	if deps.LoginChannel == nil {
		ch, err := wechat.NewLoginChannel(wechat.LoginModeDevelopment, "", "")
		if err != nil {
			return nil, err
		}
		deps.LoginChannel = ch
	}
	return &Service{
		db:              deps.DB,
		cache:           deps.Cache,
		jwt:             deps.JWT,
		login:           deps.LoginChannel,
		gateway:         deps.Gateway,
		paymentProvider: deps.PaymentProvider,
		appID:           deps.AppID,
	}, nil
}

func (s *Service) authenticate(r *web.Request) (uint64, customer.AuthErrKind) {
	if s == nil {
		return 0, customer.AuthErrUserUnavailable
	}
	return customer.RequireUser(r.Context(), s.db, s.cache, s.jwt, r.Request.Header.Get("Authorization"))
}

func withUserID(ctx context.Context, userID uint64) context.Context {
	return context.WithValue(ctx, userIDContextKey{}, userID)
}

func userIDFromContext(ctx context.Context) (uint64, bool) {
	if ctx == nil {
		return 0, false
	}
	uid, ok := ctx.Value(userIDContextKey{}).(uint64)
	return uid, ok && uid > 0
}

// currentUserID 优先读取 UserAuthMiddleware 注入的用户 ID，缺失时回退执行认证以兼容直接调用场景。
func (s *Service) currentUserID(r *web.Request) (uint64, error) {
	if uid, ok := userIDFromContext(r.Context()); ok {
		return uid, nil
	}
	uid, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return 0, authFailureError(authErr, false)
	}
	return uid, nil
}

func authFailureError(kind customer.AuthErrKind, english bool) error {
	if english {
		switch kind {
		case customer.AuthErrInvalidToken:
			return httpx.NewError(http.StatusUnauthorized, 1001, "access token invalid")
		case customer.AuthErrExpired:
			return httpx.NewError(http.StatusUnauthorized, 1001, "session expired")
		case customer.AuthErrSessionUnavailable:
			return httpx.NewError(http.StatusServiceUnavailable, 5001, "session storage unavailable")
		case customer.AuthErrFrozen:
			return httpx.NewError(http.StatusForbidden, 1003, "account frozen")
		default:
			return httpx.NewError(http.StatusServiceUnavailable, 5001, "user status unavailable")
		}
	}
	switch kind {
	case customer.AuthErrInvalidToken, customer.AuthErrExpired:
		return httpx.NewError(http.StatusUnauthorized, 1001, "登录已失效，请重新登录")
	case customer.AuthErrFrozen:
		return httpx.NewError(http.StatusForbidden, 1003, "账号已冻结")
	default:
		return httpx.NewError(http.StatusServiceUnavailable, 5001, "认证服务暂时不可用，请稍后重试")
	}
}

func bearerHeaderToken(r *web.Request) string {
	return customer.BearerToken(r.Request.Header.Get("Authorization"))
}
