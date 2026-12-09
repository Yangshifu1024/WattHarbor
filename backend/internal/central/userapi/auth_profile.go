package userapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"

	"go.laravel.com/web"

	"wattharbor/internal/domain/customer"
	"wattharbor/internal/domain/identity/session"
	"wattharbor/internal/domain/identity/token"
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

type loginCodeInput struct {
	Code string `json:"code"`
}

func (s *Service) handleAuthLogin(r *web.Request) *web.Response {
	in, ok := decodeJSON[loginCodeInput](r, 16<<10)
	codeRunes := utf8.RuneCountInString(in.Code)
	if !ok || codeRunes < 1 || codeRunes > 128 {
		return respondWithCode(r, http.StatusBadRequest, 1005, "invalid login code")
	}
	ident, err := s.login.ExchangeLoginCode(r.Context(), in.Code)
	if err != nil {
		return respondWithCode(r, http.StatusBadGateway, 3001, "WeChat login failed")
	}
	acc, err := customer.Login(r.Context(), s.db, ident.OpenID, ident.UnionID)
	if err != nil {
		if errors.Is(err, customer.ErrFrozen) {
			return respondWithCode(r, http.StatusForbidden, 1003, "account frozen")
		}
		slog.Warn("用户登录写入失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5001, "login storage unavailable")
	}
	sid, refresh, err := customer.UserLayout.Create(r.Context(), s.cache, customer.StoredSession{
		UID:    session.ExactID(acc.ID),
		OpenID: ident.OpenID,
	})
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5001, "session storage unavailable")
	}
	reply, signed := s.signSession(r.Context(), acc.ID, ident.OpenID, sid, refresh)
	if !signed {
		return respondWithCode(r, http.StatusInternalServerError, 5001, "token signing failed")
	}
	return respondOK(r, userLoginReply{
		userSessionReply: reply,
		UserID:           usersIDString(acc.ID),
		IsNewUser:        acc.IsNew,
	})
}

func (s *Service) handleAuthRefresh(r *web.Request) *web.Response {
	rotated, err := session.Rotate[customer.StoredSession](r.Context(), customer.UserLayout, s.cache, bearerHeaderToken(r))
	if err != nil {
		if errors.Is(err, session.ErrInvalid) {
			return respondWithCode(r, http.StatusUnauthorized, 1001, "refresh token invalid")
		}
		return respondWithCode(r, http.StatusServiceUnavailable, 5001, "session storage unavailable")
	}
	uid := uint64(rotated.Record.UID)
	active, err := customer.IsActive(r.Context(), s.db, uid)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5001, "user status unavailable")
	}
	if !active {
		_ = customer.UserLayout.Revoke(r.Context(), s.cache, rotated.Refresh)
		return respondWithCode(r, http.StatusForbidden, 1003, "account frozen")
	}
	reply, signed := s.signSession(r.Context(), uid, rotated.Record.OpenID, rotated.SID, rotated.Refresh)
	if !signed {
		return respondWithCode(r, http.StatusInternalServerError, 5001, "token signing failed")
	}
	return respondOK(r, reply)
}

func (s *Service) handleAuthLogout(r *web.Request) *web.Response {
	if err := customer.UserLayout.Revoke(r.Context(), s.cache, bearerHeaderToken(r)); err != nil {
		if errors.Is(err, session.ErrInvalid) {
			return respondWithCode(r, http.StatusUnauthorized, 1001, "refresh token invalid")
		}
		return respondWithCode(r, http.StatusServiceUnavailable, 5001, "session storage unavailable")
	}
	return respondOK(r, map[string]bool{"logged_out": true})
}

func (s *Service) handleProfileGet(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondProfileAuthFailure(r, authErr)
	}
	profile, err := customer.LoadProfile(r.Context(), s.db, userID)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5001, "profile storage unavailable")
	}
	return respondOK(r, profile)
}

type nicknameInput struct {
	Nickname *string `json:"nickname"`
}

func (s *Service) handleProfileNickname(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	in, ok := decodeStrictJSON[nicknameInput](r, 4<<10)
	if !ok {
		return respondBadRequest(r, "昵称请求无效")
	}
	rawNick := ""
	if in.Nickname != nil {
		rawNick = *in.Nickname
	}
	cleaned, valid := customer.ValidNickname(rawNick)
	if !valid {
		return respondBadRequest(r, "昵称须为 1 至 64 个字符且不能包含控制字符或换行")
	}
	if err := customer.SetNickname(r.Context(), s.db, userID, cleaned); err != nil {
		if errors.Is(err, customer.ErrFrozen) {
			return respondAuthenticatedFailure(r, customer.AuthErrFrozen)
		}
		return respondWithCode(r, http.StatusServiceUnavailable, 5001, "昵称暂时无法保存")
	}
	return respondOK(r, map[string]string{"nickname": cleaned})
}

type phoneBindInput struct {
	Phone *string `json:"phone"`
	Code  *string `json:"code"`
}

func (s *Service) handlePhoneBind(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	in, ok := decodeJSON[phoneBindInput](r, 16<<10)
	if !ok {
		return respondBadRequest(r, "手机号请求无效")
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
			return respondBadRequest(r, "请使用微信手机号授权凭证")
		}
		exchanged, err := s.login.ExchangePhone(r.Context(), code)
		if err != nil {
			return respondWithCode(r, http.StatusBadRequest, 1004, "手机号授权失败，请重新授权")
		}
		phone = exchanged
	}
	phone = strings.TrimSpace(phone)
	if !customer.ValidPhone(phone) {
		return respondBadRequest(r, "请输入有效的中国大陆手机号")
	}
	if err := customer.BindPhone(r.Context(), s.db, userID, &phone); err != nil {
		if errors.Is(err, customer.ErrPhoneTaken) {
			return respondWithCode(r, http.StatusConflict, 2009, "该手机号已绑定其他账号")
		}
		if errors.Is(err, customer.ErrFrozen) {
			return respondAuthenticatedFailure(r, customer.AuthErrFrozen)
		}
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
	}
	return respondOK(r, map[string]any{
		"bound":        true,
		"phone_masked": phone[:3] + "****" + phone[7:],
	})
}

func (s *Service) handlePhoneUnbind(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	if err := customer.BindPhone(r.Context(), s.db, userID, nil); err != nil {
		if errors.Is(err, customer.ErrFrozen) {
			return respondAuthenticatedFailure(r, customer.AuthErrFrozen)
		}
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
	}
	return respondOK(r, map[string]bool{"bound": false, "unbound": true})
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
