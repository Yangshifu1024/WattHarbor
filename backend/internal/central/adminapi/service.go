// Package adminapi 负责后台管理接口装配面（/api/v1/admin/*），与 user、central 装配面互不引用。
package adminapi

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"unicode/utf8"

	goredis "github.com/redis/go-redis/v9"
	"go.laravel.com/web"

	"wattharbor/internal/domain/export"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/token"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/serviceclient"
)

// Dependencies 描述管理后台装配面所需的运行期依赖集合。
type Dependencies struct {
	DB           *sql.DB
	Cache        *goredis.Client
	JWT          *token.Service
	Passwords    *identity.Passwords
	TrustedNets  []netip.Prefix
	Gateway      *serviceclient.Client
	Scanners     *diagnostics.Scanners
	ExportDir    *export.Directory
	ServiceToken string
}

// Service 封装管理后台处理器共享的服务依赖与请求校验辅助方法。
type Service struct {
	db          *sql.DB
	cache       *goredis.Client
	jwt         *token.Service
	passwords   *identity.Passwords
	trusted     []netip.Prefix
	gateway     *serviceclient.Client
	scanners    *diagnostics.Scanners
	exportDir   *export.Directory
	sessionRepo *adminSessionStore
}

// NewService 初始化管理后台服务实例。
func NewService(deps Dependencies) (*Service, error) {
	if deps.Passwords == nil {
		deps.Passwords = identity.NewPasswords()
	}
	if deps.Scanners == nil {
		deps.Scanners = diagnostics.NewScanners()
	}
	if deps.ExportDir == nil {
		deps.ExportDir = export.NewDirectory("")
	}
	return &Service{
		db:          deps.DB,
		cache:       deps.Cache,
		jwt:         deps.JWT,
		passwords:   deps.Passwords,
		trusted:     deps.TrustedNets,
		gateway:     deps.Gateway,
		scanners:    deps.Scanners,
		exportDir:   deps.ExportDir,
		sessionRepo: newAdminSessionStore(deps.Cache),
	}, nil
}

// authenticate 校验管理端 Bearer JWT、Redis 会话活跃状态及实时 MySQL 账号与权限资料。
func (s *Service) authenticate(r *web.Request) (*identity.AdminProfile, string, error) {
	if s == nil || s.jwt == nil || s.db == nil || s.cache == nil {
		return nil, "", errors.New("管理认证依赖未初始化")
	}
	authz := strings.TrimSpace(r.Request.Header.Get("Authorization"))
	rawToken, ok := strings.CutPrefix(authz, "Bearer ")
	if !ok || strings.TrimSpace(rawToken) == "" {
		return nil, "", identity.ErrCredentials
	}
	adminID, sid, ok := s.jwt.Verify(strings.TrimSpace(rawToken), token.KindAdmin)
	if !ok {
		return nil, "", identity.ErrCredentials
	}
	exists, err := s.sessionRepo.Exists(r.Context(), sid)
	if err != nil {
		return nil, "", err
	}
	if !exists {
		return nil, "", identity.ErrCredentials
	}
	profile, err := identity.LoadAdminProfile(r.Context(), s.db, adminID)
	if err != nil {
		return nil, "", err
	}
	matched, err := s.sessionRepo.Matches(r.Context(), sid, profile.ID, profile.AuthVersion)
	if err != nil {
		return nil, "", err
	}
	if !matched {
		return nil, "", identity.ErrCredentials
	}
	return profile, sid, nil
}

type adminAuthContextKey struct{}

// adminAuthEntity 保存在请求上下文中的已认证管理员档案与会话编号。
type adminAuthEntity struct {
	profile *identity.AdminProfile
	sid     string
}

// AdminAuthMiddleware 校验管理端 Bearer JWT、Redis 会话与实时账号状态，并将身份写入请求上下文。
type AdminAuthMiddleware struct {
	Service *Service
}

// Handle 执行管理员认证拦截，失败时通过 web.Fail 返回约定错误信封（401/1001、423/2006 或 503/5003）。
func (m AdminAuthMiddleware) Handle(r *web.Request, next web.Next) *web.Response {
	profile, sid, err := m.Service.authenticate(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	ctx := context.WithValue(r.Context(), adminAuthContextKey{}, adminAuthEntity{
		profile: profile,
		sid:     sid,
	})
	return next(r.WithContext(ctx))
}

// RequirePerm 校验已认证管理员是否具备目标 RBAC 权限，未通过时返回 403/1003。
type RequirePerm struct {
	Service *Service
	Perm    rbac.Permission
}

// Handle 检查请求上下文中的管理员权限（若未经过认证中间件则回退执行一次认证）。
func (m RequirePerm) Handle(r *web.Request, next web.Next) *web.Response {
	if _, err := m.Service.requirePermission(r, m.Perm); err != nil {
		return respondAuthFailure(r, err)
	}
	return next(r)
}

// currentAuth 读取当前请求的已认证管理员档案与会话 ID；若上下文尚未写入则回退执行完整认证。
func (s *Service) currentAuth(r *web.Request) (*identity.AdminProfile, string, error) {
	if r != nil {
		if auth, ok := r.Context().Value(adminAuthContextKey{}).(adminAuthEntity); ok && auth.profile != nil {
			return auth.profile, auth.sid, nil
		}
	}
	return s.authenticate(r)
}

// requirePermission 校验管理员登录态并通过 shipfastlabs/grant 检查目标权限码。
func (s *Service) requirePermission(r *web.Request, perm rbac.Permission) (*identity.AdminProfile, error) {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return nil, err
	}
	if err := identity.AuthorizePermission(r.Context(), profile, perm); err != nil {
		return nil, err
	}
	return profile, nil
}

// clientIP 优先使用 Laravel 经 m.Proxies 解析后的 r.IP()；仅在非内核直调场景回退本地解析。
func (s *Service) clientIP(r *web.Request) string {
	if r == nil {
		return ""
	}
	if ip := strings.TrimSpace(r.IP()); ip != "" {
		return ip
	}
	if r.Request == nil {
		return ""
	}
	return identity.ClientIP(
		r.Request.RemoteAddr,
		r.Request.Header.Get("X-Forwarded-For"),
		r.Request.Header.Get("X-Real-IP"),
		s.trusted,
	).String()
}

func rateLimitError(message string) *httpx.APIError {
	apiErr := httpx.NewError(http.StatusTooManyRequests, 4291, message)
	apiErr.Headers = http.Header{"Retry-After": []string{"60"}}
	return apiErr
}

func respondRateLimited(_ *web.Request, message string) *web.Response {
	return web.Fail(rateLimitError(message))
}

func authFailureError(err error) *httpx.APIError {
	switch {
	case errors.Is(err, identity.ErrCredentials):
		return httpx.NewError(http.StatusUnauthorized, 1001, "用户名或密码错误，或登录已失效")
	case errors.Is(err, identity.ErrLocked):
		return httpx.NewError(http.StatusLocked, 2006, "账号已锁定，请在 30 分钟后重试")
	case errors.Is(err, identity.ErrInvalidTotp):
		return httpx.NewError(http.StatusUnauthorized, 1001, "验证码无效或已过期")
	case errors.Is(err, identity.ErrUsedTotp):
		return httpx.NewError(http.StatusUnauthorized, 1001, "该验证码已使用，请等待下一个验证码")
	case errors.Is(err, identity.ErrChallenge):
		return httpx.NewError(http.StatusUnauthorized, 1001, "登录已失效，请重新登录")
	case errors.Is(err, errAuthRateLimited):
		return rateLimitError("登录过于频繁，请稍后重试")
	case errors.Is(err, identity.ErrPermission):
		return httpx.NewError(http.StatusForbidden, 1003, "没有操作权限")
	default:
		slog.Warn("管理端认证或查询失败", "error", err)
		return httpx.NewError(http.StatusServiceUnavailable, 5003, "登录服务暂不可用")
	}
}

func respondAuthFailure(_ *web.Request, err error) *web.Response {
	return web.Fail(authFailureError(err))
}

func failInvalid(message string) *web.Response {
	return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, message))
}

func failAPI(status int, code uint16, message string) *web.Response {
	return web.Fail(httpx.NewError(status, code, message))
}

func storageUnavailableError() *httpx.APIError {
	return httpx.NewError(http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
}

func notFoundError() *httpx.APIError {
	return httpx.NewError(http.StatusNotFound, 1004, "记录不存在或已删除")
}

func lockedProfileError(err error) *httpx.APIError {
	if errors.Is(err, identity.ErrCredentials) || errors.Is(err, identity.ErrPermission) || errors.Is(err, identity.ErrLocked) {
		return authFailureError(err)
	}
	return storageUnavailableError()
}

func fitsRunes(s string, maxRunes int) bool {
	return s != "" && utf8.RuneCountInString(s) <= maxRunes
}

// parseStrictListQuery 严格解析分页参数（page/page_size）与白名单筛选键，拒绝未知、重复或格式无效的查询参数。
func parseStrictListQuery(raw string, defaultSize uint32, allowedKeys ...string) (paging.Page, map[string]string, string) {
	if strings.ContainsRune(raw, ';') {
		return paging.Page{}, nil, "查询参数格式无效"
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] == '%' {
			if i+2 >= len(raw) || !isHexDigit(raw[i+1]) || !isHexDigit(raw[i+2]) {
				return paging.Page{}, nil, "查询参数格式无效"
			}
		}
	}
	allowed := make(map[string]struct{}, len(allowedKeys)+2)
	allowed["page"] = struct{}{}
	allowed["page_size"] = struct{}{}
	for _, k := range allowedKeys {
		allowed[k] = struct{}{}
	}
	seen := make(map[string]struct{}, len(allowed))
	values := make(map[string]string, len(allowedKeys))
	if raw != "" {
		for _, pair := range strings.Split(raw, "&") {
			if pair == "" {
				continue
			}
			rawKey, rawVal, hasEq := strings.Cut(pair, "=")
			key, kErr := url.QueryUnescape(rawKey)
			if kErr != nil || !hasEq {
				return paging.Page{}, nil, "查询参数格式无效"
			}
			if _, ok := allowed[key]; !ok {
				return paging.Page{}, nil, "包含不支持的查询参数"
			}
			if _, dup := seen[key]; dup {
				return paging.Page{}, nil, "查询参数不可重复"
			}
			seen[key] = struct{}{}
			val, vErr := url.QueryUnescape(rawVal)
			if vErr != nil {
				return paging.Page{}, nil, "查询参数格式无效"
			}
			if key != "page" && key != "page_size" {
				values[key] = val
			}
		}
	}
	page, err := paging.ReadLimit(raw, defaultSize, 100_000)
	if err != nil {
		return paging.Page{}, nil, err.Error()
	}
	return page, values, ""
}
