// Package adminapi 负责后台管理接口装配面（/api/v1/admin/*），与 user、central 装配面互不引用。
package adminapi

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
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

// requirePermission 校验管理员登录态并通过 shipfastlabs/grant 检查目标权限码。
func (s *Service) requirePermission(r *web.Request, perm rbac.Permission) (*identity.AdminProfile, error) {
	profile, _, err := s.authenticate(r)
	if err != nil {
		return nil, err
	}
	if err := identity.AuthorizePermission(r.Context(), profile, perm); err != nil {
		return nil, err
	}
	return profile, nil
}

// clientIP 解析受可信代理列表约束的客户端源 IP 字符串。
func (s *Service) clientIP(r *web.Request) string {
	return identity.ClientIP(
		r.Request.RemoteAddr,
		r.Request.Header.Get("X-Forwarded-For"),
		r.Request.Header.Get("X-Real-IP"),
		s.trusted,
	).String()
}

func respondRateLimited(r *web.Request, message string) *web.Response {
	return httpx.WebRespond(httpx.RequestID(r), http.StatusTooManyRequests, 4291, message, nil).
		WithHeader("Retry-After", "60")
}

func respondAuthFailure(r *web.Request, err error) *web.Response {
	switch {
	case errors.Is(err, identity.ErrCredentials):
		return httpx.Error(r, http.StatusUnauthorized, 1001, "用户名或密码错误，或登录已失效")
	case errors.Is(err, identity.ErrLocked):
		return httpx.Error(r, http.StatusLocked, 2006, "账号已锁定，请在 30 分钟后重试")
	case errors.Is(err, identity.ErrInvalidTotp):
		return httpx.Error(r, http.StatusUnauthorized, 1001, "验证码无效或已过期")
	case errors.Is(err, identity.ErrUsedTotp):
		return httpx.Error(r, http.StatusUnauthorized, 1001, "该验证码已使用，请等待下一个验证码")
	case errors.Is(err, identity.ErrChallenge):
		return httpx.Error(r, http.StatusUnauthorized, 1001, "登录已失效，请重新登录")
	case errors.Is(err, errAuthRateLimited):
		return respondRateLimited(r, "登录过于频繁，请稍后重试")
	case errors.Is(err, identity.ErrPermission):
		return httpx.Error(r, http.StatusForbidden, 1003, "没有操作权限")
	default:
		slog.Warn("管理端认证或查询失败", "error", err)
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "登录服务暂不可用")
	}
}

// decodeStrictJSON 按未知字段拒绝且仅允许单一 JSON 对象或 null（对应空请求体返回零值）。
func decodeStrictJSON[T any](r *web.Request, allowEmptyNull bool) (T, string) {
	var zero T
	raw, err := httpx.ReadBoundedBody(r, httpx.DefaultMaxBodyBytes)
	if err != nil {
		return zero, "请求内容无效或包含未知字段"
	}
	trimmed := bytes.TrimSpace(raw)
	if allowEmptyNull && bytes.Equal(trimmed, []byte("null")) {
		return zero, ""
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&zero); err != nil {
		return zero, "请求内容无效或包含未知字段"
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return zero, "请求只能包含一个 JSON 对象"
	}
	return zero, ""
}

// decodeJSON 解析允许宽松扩展字段的单一 JSON 对象。
func decodeJSON[T any](r *web.Request) (T, bool) {
	var zero T
	raw, err := httpx.ReadBoundedBody(r, httpx.DefaultMaxBodyBytes)
	if err != nil {
		return zero, false
	}
	if err := json.Unmarshal(raw, &zero); err != nil {
		return zero, false
	}
	return zero, true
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
