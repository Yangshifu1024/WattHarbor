package userapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"

	"wattharbor/internal/domain/customer"
	"wattharbor/internal/domain/identity/session"
	"wattharbor/internal/domain/identity/token"
	"wattharbor/internal/platform/httpx"
)

type userSessionReply struct {
	JWT          string `json:"jwt"`
	Token        string `json:"token"`
	RefreshToken string `json:"refresh_token"`
	JWTExpiresIn int64  `json:"jwt_expires_in"`
}

func newUserSessionReply(access, refresh string) userSessionReply {
	return userSessionReply{
		JWT:          access,
		Token:        access,
		RefreshToken: refresh,
		JWTExpiresIn: token.AccessSeconds,
	}
}

type userLoginReply struct {
	userSessionReply
	UserID    string `json:"user_id"`
	IsNewUser bool   `json:"is_new_user"`
}

// userRuntimeConfigReply 描述 C 端运行期登录与支付渠道模式，供 H5 动态识别是否启用开发登录与模拟支付。
type userRuntimeConfigReply struct {
	LoginMode   string `json:"login_mode"`
	PaymentMode string `json:"payment_mode"`
}

func (s *Service) handleRuntimeConfig(r *web.Request) *web.Response {
	loginMode := "development"
	if s.login != nil && !s.login.IsDevelopment() {
		loginMode = "wechat"
	}
	paymentMode := "disabled"
	if s.paymentProvider != nil {
		paymentMode = s.paymentProvider.Name()
	}
	return httpx.OK(r, userRuntimeConfigReply{
		LoginMode:   loginMode,
		PaymentMode: paymentMode,
	})
}

type loginCodeRequest struct {
	Code string `json:"code"`
}

// Rules 声明小程序登录凭证的必填与长度约束。
func (req *loginCodeRequest) Rules() validation.Rules {
	return validation.For(req,
		rule.Field(&req.Code,
			rule.Message(rule.Required, "invalid login code"),
			rule.Message(rule.Max(128), "invalid login code"),
		),
	)
}

func (s *Service) handleAuthLogin(r *web.Request) *web.Response {
	in, err := httpx.Validate[loginCodeRequest](r, 16<<10)
	if err != nil {
		return web.Fail(err)
	}
	ident, err := s.login.ExchangeLoginCode(r.Context(), in.Code)
	if err != nil {
		return web.Fail(httpx.NewError(http.StatusBadGateway, 3001, "WeChat login failed"))
	}
	acc, err := customer.Login(r.Context(), s.db, ident.OpenID, ident.UnionID)
	if err != nil {
		if errors.Is(err, customer.ErrFrozen) {
			return web.Fail(httpx.NewError(http.StatusForbidden, 1003, "account frozen"))
		}
		slog.Warn("用户登录写入失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5001, "login storage unavailable"))
	}
	sid, refresh, err := customer.UserLayout.Create(r.Context(), s.cache, customer.StoredSession{
		UID:    session.ExactID(acc.ID),
		OpenID: ident.OpenID,
	})
	if err != nil {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5001, "session storage unavailable"))
	}
	reply, signed := s.signSession(r.Context(), acc.ID, ident.OpenID, sid, refresh)
	if !signed {
		return web.Fail(httpx.NewError(http.StatusInternalServerError, 5001, "token signing failed"))
	}
	return httpx.OK(r, userLoginReply{
		userSessionReply: reply,
		UserID:           usersIDString(acc.ID),
		IsNewUser:        acc.IsNew,
	})
}

func (s *Service) handleAuthRefresh(r *web.Request) *web.Response {
	rotated, err := session.Rotate[customer.StoredSession](r.Context(), customer.UserLayout, s.cache, bearerHeaderToken(r))
	if err != nil {
		if errors.Is(err, session.ErrInvalid) {
			return web.Fail(httpx.NewError(http.StatusUnauthorized, 1001, "refresh token invalid"))
		}
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5001, "session storage unavailable"))
	}
	uid := uint64(rotated.Record.UID)
	active, err := customer.IsActive(r.Context(), s.db, uid)
	if err != nil {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5001, "user status unavailable"))
	}
	if !active {
		_ = customer.UserLayout.Revoke(r.Context(), s.cache, rotated.Refresh)
		return web.Fail(httpx.NewError(http.StatusForbidden, 1003, "account frozen"))
	}
	reply, signed := s.signSession(r.Context(), uid, rotated.Record.OpenID, rotated.SID, rotated.Refresh)
	if !signed {
		return web.Fail(httpx.NewError(http.StatusInternalServerError, 5001, "token signing failed"))
	}
	return httpx.OK(r, reply)
}

func (s *Service) handleAuthLogout(r *web.Request) *web.Response {
	if err := customer.UserLayout.Revoke(r.Context(), s.cache, bearerHeaderToken(r)); err != nil {
		if errors.Is(err, session.ErrInvalid) {
			return web.Fail(httpx.NewError(http.StatusUnauthorized, 1001, "refresh token invalid"))
		}
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5001, "session storage unavailable"))
	}
	return httpx.OK(r, map[string]bool{"logged_out": true})
}

func (s *Service) handleProfileGet(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	profile, err := customer.LoadProfile(r.Context(), s.db, userID)
	if err != nil {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5001, "profile storage unavailable"))
	}
	return httpx.OK(r, profile)
}

type nicknameRequest struct {
	Nickname *string `json:"nickname"`
}

// Rules 声明昵称字段为必填。
func (req *nicknameRequest) Rules() validation.Rules {
	return validation.For(req,
		rule.Field(&req.Nickname, rule.Message(rule.Required, "昵称须为 1 至 64 个字符且不能包含控制字符或换行")),
	)
}

func (s *Service) handleProfileNickname(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	in, err := httpx.ValidateStrict[nicknameRequest](r, 4<<10, false)
	if err != nil {
		return web.Fail(err)
	}
	cleaned, valid := customer.ValidNickname(*in.Nickname)
	if !valid {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "昵称须为 1 至 64 个字符且不能包含控制字符或换行"))
	}
	if err := customer.SetNickname(r.Context(), s.db, userID, cleaned); err != nil {
		if errors.Is(err, customer.ErrFrozen) {
			return web.Fail(authFailureError(customer.AuthErrFrozen, false))
		}
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5001, "昵称暂时无法保存"))
	}
	return httpx.OK(r, map[string]string{"nickname": cleaned})
}

type phoneBindRequest struct {
	Phone *string `json:"phone"`
	Code  *string `json:"code"`
}

func (s *Service) handlePhoneBind(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	in, err := httpx.Validate[phoneBindRequest](r, 16<<10)
	if err != nil {
		return web.Fail(err)
	}
	phone := ""
	if in.Phone != nil {
		phone = *in.Phone
	}
	if !s.login.IsDevelopment() {
		code := ""
		if in.Code != nil {
			code = *in.Code
		}
		if code == "" || phone != "" {
			return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "请使用微信手机号授权凭证"))
		}
		exchanged, err := s.login.ExchangePhone(r.Context(), code)
		if err != nil {
			return web.Fail(httpx.NewError(http.StatusBadRequest, 1004, "手机号授权失败，请重新授权"))
		}
		phone = exchanged
	}
	phone = strings.TrimSpace(phone)
	if !customer.ValidPhone(phone) {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "请输入有效的中国大陆手机号"))
	}
	if err := customer.BindPhone(r.Context(), s.db, userID, &phone); err != nil {
		if errors.Is(err, customer.ErrPhoneTaken) {
			return web.Fail(httpx.NewError(http.StatusConflict, 2009, "该手机号已绑定其他账号"))
		}
		if errors.Is(err, customer.ErrFrozen) {
			return web.Fail(authFailureError(customer.AuthErrFrozen, false))
		}
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试"))
	}
	return httpx.OK(r, map[string]any{
		"bound":        true,
		"phone_masked": phone[:3] + "****" + phone[7:],
	})
}

func (s *Service) handlePhoneUnbind(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	if err := customer.BindPhone(r.Context(), s.db, userID, nil); err != nil {
		if errors.Is(err, customer.ErrFrozen) {
			return web.Fail(authFailureError(customer.AuthErrFrozen, false))
		}
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试"))
	}
	return httpx.OK(r, map[string]bool{"bound": false, "unbound": true})
}

func (s *Service) signSession(ctx context.Context, userID uint64, openID, sid, refresh string) (userSessionReply, bool) {
	access, err := s.jwt.SignUser(userID, openID, sid)
	if err != nil {
		_ = customer.UserLayout.Revoke(ctx, s.cache, refresh)
		return userSessionReply{}, false
	}
	return newUserSessionReply(access, refresh), true
}

func usersIDString(id uint64) string {
	if id == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for id > 0 {
		i--
		buf[i] = byte('0' + id%10)
		id /= 10
	}
	return string(buf[i:])
}
