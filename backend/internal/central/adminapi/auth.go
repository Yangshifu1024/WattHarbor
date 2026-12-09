package adminapi

import (
	"context"
	"errors"
	"net/http"
	"unicode/utf8"

	"go.laravel.com/web"

	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/token"
	"wattharbor/internal/platform/httpx"
)

type accessReply struct {
	*identity.AdminProfile
	Token        string `json:"token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (s *Service) handleLogin(r *web.Request) *web.Response {
	ip := s.clientIP(r)
	if err := s.sessionRepo.CheckRate(r.Context(), ip); err != nil {
		return respondAuthFailure(r, err)
	}
	req, ok := httpx.DecodeJSON[loginRequest](r, 0)
	if !ok || !fitsRunes(req.Username, 64) || !fitsRunes(req.Password, 72) {
		return httpx.Invalid(r, "请输入用户名和密码")
	}
	loginRes, err := identity.LoginAdmin(r.Context(), s.db, s.passwords, req.Username, req.Password, ip)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	if loginRes.MFARequired {
		challenge, err := s.sessionRepo.BeginMFA(r.Context(), loginRes.Identity)
		if err != nil {
			return respondAuthFailure(r, err)
		}
		return httpx.OK(r, map[string]any{
			"mfa_required":  true,
			"mfa_challenge": challenge,
		})
	}
	reply, err := s.completeLogin(r.Context(), loginRes.Identity)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	return httpx.OK(r, reply)
}

type mfaRequest struct {
	MFAChallenge string `json:"mfa_challenge"`
	Code         string `json:"code"`
}

func (s *Service) handleVerifyMFA(r *web.Request) *web.Response {
	ip := s.clientIP(r)
	if err := s.sessionRepo.CheckRate(r.Context(), ip); err != nil {
		return respondAuthFailure(r, err)
	}
	req, ok := httpx.DecodeJSON[mfaRequest](r, 0)
	if !ok || !fitsRunes(req.MFAChallenge, 128) || !fitsRunes(req.Code, 16) {
		return httpx.Invalid(r, "请输入验证码")
	}
	ch, err := s.sessionRepo.ResolveMFA(r.Context(), req.MFAChallenge)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	verifiedIdent, err := identity.CompleteAdminMFA(
		r.Context(), s.db, ch.Identity, req.Code, ip,
		func(ctx context.Context) error { return s.sessionRepo.ConsumeMFA(ctx, ch) },
	)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	reply, err := s.completeLogin(r.Context(), verifiedIdent)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	return httpx.OK(r, reply)
}

type refreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

func (s *Service) handleRefresh(r *web.Request) *web.Response {
	ip := s.clientIP(r)
	if err := s.sessionRepo.CheckRate(r.Context(), ip); err != nil {
		return respondAuthFailure(r, err)
	}
	req, ok := httpx.DecodeJSON[refreshRequest](r, 0)
	if !ok || !fitsRunes(req.RefreshToken, 256) {
		return httpx.Invalid(r, "invalid refresh token")
	}
	rotated, err := s.sessionRepo.Rotate(r.Context(), req.RefreshToken)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	profile, err := s.profileFor(r.Context(), rotated.Record)
	if err != nil {
		s.sessionRepo.Revoke(r.Context(), rotated.Refresh)
		return respondAuthFailure(r, err)
	}
	reply, err := s.issueReply(r.Context(), profile, rotated.SID, rotated.Refresh)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	return httpx.OK(r, reply)
}

func (s *Service) handleMe(r *web.Request) *web.Response {
	profile, _, err := s.authenticate(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	return httpx.OK(r, profile)
}

func (s *Service) handleLogout(r *web.Request) *web.Response {
	_, sid, err := s.authenticate(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	if err := s.sessionRepo.Remove(r.Context(), sid); err != nil {
		return respondAuthFailure(r, err)
	}
	return httpx.OK(r, map[string]bool{"revoked": true})
}

type changePasswordRequest struct {
	OldPassword string `json:"old_password"`
	NewPassword string `json:"new_password"`
}

func (s *Service) handleChangePassword(r *web.Request) *web.Response {
	profile, _, err := s.authenticate(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	req, ok := httpx.DecodeJSON[changePasswordRequest](r, 0)
	if !ok ||
		!fitsRunes(req.OldPassword, 72) ||
		utf8.RuneCountInString(req.NewPassword) < 12 ||
		len(req.NewPassword) < 12 || len(req.NewPassword) > 72 ||
		req.OldPassword == req.NewPassword {
		return httpx.Invalid(r, "新密码须与旧密码不同且长度为 12–72 字节")
	}
	ip := s.clientIP(r)
	err = identity.ChangeAdminPassword(r.Context(), s.db, s.passwords, profile, req.OldPassword, req.NewPassword, ip)
	if err == nil {
		return httpx.OK(r, map[string]bool{
			"changed":          true,
			"sessions_revoked": true,
		})
	}
	if detail := changePasswordFailureDetail(err); detail != nil {
		return httpx.Error(r, detail.status, detail.code, detail.message)
	}
	return respondAuthFailure(r, err)
}

type failureDetail struct {
	status  int
	code    int
	message string
}

// changePasswordFailureDetail 将当前密码错误映射为 400/1002，与会话失效的 401/1001 严格区分。
func changePasswordFailureDetail(err error) *failureDetail {
	if errors.Is(err, identity.ErrSettingsProof) {
		return &failureDetail{
			status:  http.StatusBadRequest,
			code:    1002,
			message: "当前密码不正确",
		}
	}
	return nil
}

func (s *Service) profileFor(ctx context.Context, ident identity.AdminIdentity) (*identity.AdminProfile, error) {
	profile, err := identity.LoadAdminProfile(ctx, s.db, uint64(ident.UID))
	if err != nil {
		return nil, err
	}
	if profile.AuthVersion != uint64(ident.Version) {
		return nil, identity.ErrCredentials
	}
	return profile, nil
}

func (s *Service) completeLogin(ctx context.Context, ident identity.AdminIdentity) (*accessReply, error) {
	profile, err := s.profileFor(ctx, ident)
	if err != nil {
		return nil, err
	}
	sid, refresh, err := s.sessionRepo.Create(ctx, ident)
	if err != nil {
		return nil, err
	}
	return s.issueReply(ctx, profile, sid, refresh)
}

func (s *Service) issueReply(ctx context.Context, profile *identity.AdminProfile, sid, refresh string) (*accessReply, error) {
	access, err := s.jwt.SignAdmin(profile.ID, profile.RoleID, sid)
	if err != nil {
		s.sessionRepo.Revoke(ctx, refresh)
		return nil, err
	}
	return &accessReply{
		AdminProfile: profile,
		Token:        access,
		AccessToken:  access,
		RefreshToken: refresh,
		ExpiresIn:    token.AdminAccessSeconds,
	}, nil
}
