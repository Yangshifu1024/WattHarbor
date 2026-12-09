// Package userapi 负责 C 端用户接口装配面（/api/v1/user/*），与 management、central 装配面互不引用。
package userapi

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	goredis "github.com/redis/go-redis/v9"
	"go.laravel.com/web"

	"wattharbor/internal/domain/customer"
	"wattharbor/internal/domain/identity/token"
	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/integration/wechat"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/serviceclient"
)

const defaultMaxBodyBytes int64 = 64 << 10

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

func requestID(r *web.Request) string {
	return httpx.RequestIDFromContext(r.Context())
}

func respondOK(r *web.Request, data any) *web.Response {
	return httpx.WebRespond(requestID(r), http.StatusOK, 0, "ok", data)
}

func respondBadRequest(r *web.Request, message string) *web.Response {
	return httpx.WebRespond(requestID(r), http.StatusBadRequest, 1005, message, nil)
}

func respondWithCode(r *web.Request, status, code int, message string) *web.Response {
	return httpx.WebRespond(requestID(r), status, uint16(code), message, nil)
}

func (s *Service) authenticate(r *web.Request) (uint64, customer.AuthErrKind) {
	if s == nil {
		return 0, customer.AuthErrUserUnavailable
	}
	return customer.RequireUser(r.Context(), s.db, s.cache, s.jwt, r.Request.Header.Get("Authorization"))
}

func respondProfileAuthFailure(r *web.Request, kind customer.AuthErrKind) *web.Response {
	switch kind {
	case customer.AuthErrInvalidToken:
		return respondWithCode(r, http.StatusUnauthorized, 1001, "access token invalid")
	case customer.AuthErrExpired:
		return respondWithCode(r, http.StatusUnauthorized, 1001, "session expired")
	case customer.AuthErrSessionUnavailable:
		return respondWithCode(r, http.StatusServiceUnavailable, 5001, "session storage unavailable")
	case customer.AuthErrFrozen:
		return respondWithCode(r, http.StatusForbidden, 1003, "account frozen")
	default:
		return respondWithCode(r, http.StatusServiceUnavailable, 5001, "user status unavailable")
	}
}

func respondAuthenticatedFailure(r *web.Request, kind customer.AuthErrKind) *web.Response {
	switch kind {
	case customer.AuthErrInvalidToken, customer.AuthErrExpired:
		return respondWithCode(r, http.StatusUnauthorized, 1001, "登录已失效，请重新登录")
	case customer.AuthErrFrozen:
		return respondWithCode(r, http.StatusForbidden, 1003, "账号已冻结")
	default:
		return respondWithCode(r, http.StatusServiceUnavailable, 5001, "认证服务暂时不可用，请稍后重试")
	}
}

func readBoundedBody(r *web.Request, limit int64) ([]byte, error) {
	if limit <= 0 {
		limit = defaultMaxBodyBytes
	}
	req := r.Request
	if req == nil || req.Body == nil {
		return nil, errors.New("请求体为空")
	}
	raw, err := io.ReadAll(io.LimitReader(req.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, errors.New("请求体过大")
	}
	return raw, nil
}

func decodeJSON[T any](r *web.Request, limit int64) (T, bool) {
	var zero T
	raw, err := readBoundedBody(r, limit)
	if err != nil {
		return zero, false
	}
	if err := json.Unmarshal(raw, &zero); err != nil {
		return zero, false
	}
	return zero, true
}

func decodeStrictJSON[T any](r *web.Request, limit int64) (T, bool) {
	var zero T
	raw, err := readBoundedBody(r, limit)
	if err != nil {
		return zero, false
	}
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimSpace(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&zero); err != nil {
		return zero, false
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return zero, false
	}
	return zero, true
}

func pathPositiveUint64(r *web.Request, param string) (uint64, bool) {
	raw := r.PathValue(param)
	if raw == "" {
		return 0, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || v == 0 {
		return 0, false
	}
	return v, true
}

func bearerHeaderToken(r *web.Request) string {
	return customer.BearerToken(r.Request.Header.Get("Authorization"))
}

func trimDecimalString(raw string) string {
	if !strings.ContainsRune(raw, '.') {
		return raw
	}
	raw = strings.TrimRight(raw, "0")
	return strings.TrimRight(raw, ".")
}
