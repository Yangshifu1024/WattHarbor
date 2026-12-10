package adminapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"unicode/utf8"

	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/token"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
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

// Rules 声明登录表单字段必填与长度规则（密码同时受 bcrypt 72 字节上限约束）。
func (req *loginRequest) Rules() validation.Rules {
	return validation.For(req,
		rule.Field(&req.Username, rule.Required.Message("请输入用户名和密码"), rule.Max(64).Message("请输入用户名和密码")),
		rule.Field(&req.Password, rule.Required.Message("请输入用户名和密码"), rule.Max(72).Message("请输入用户名和密码")),
	)
}

func (s *Service) handleLogin(r *web.Request) *web.Response {
	ip := s.clientIP(r)
	if err := s.sessionRepo.CheckRate(r, ip); err != nil {
		return respondAuthFailure(r, err)
	}
	req, err := httpx.ValidateStrict[loginRequest](r, r.Limits().Body, false)
	if err != nil {
		s.sessionRepo.HitRate(r, ip)
		return web.Fail(err)
	}
	if !fitsRunes(req.Username, 64) || !fitsRunes(req.Password, 72) {
		s.sessionRepo.HitRate(r, ip)
		return failInvalid("请输入用户名和密码")
	}
	loginRes, err := identity.LoginAdmin(r.Context(), s.db, s.passwords, req.Username, req.Password, ip)
	if err != nil {
		s.sessionRepo.HitRate(r, ip)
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
	s.sessionRepo.ClearRate(r, ip)
	return httpx.OK(r, reply)
}

type mfaRequest struct {
	MFAChallenge string `json:"mfa_challenge"`
	Code         string `json:"code"`
}

// Rules 声明 MFA 二次验证请求的必填与长度约束。
func (req *mfaRequest) Rules() validation.Rules {
	return validation.For(req,
		rule.Field(&req.MFAChallenge, rule.Required.Message("请输入验证码"), rule.Max(128).Message("请输入验证码")),
		rule.Field(&req.Code, rule.Required.Message("请输入验证码"), rule.Max(16).Message("请输入验证码")),
	)
}

func (s *Service) handleVerifyMFA(r *web.Request) *web.Response {
	ip := s.clientIP(r)
	if err := s.sessionRepo.CheckRate(r, ip); err != nil {
		return respondAuthFailure(r, err)
	}
	req, err := httpx.ValidateStrict[mfaRequest](r, r.Limits().Body, false)
	if err != nil {
		s.sessionRepo.HitRate(r, ip)
		return web.Fail(err)
	}
	ch, err := s.sessionRepo.ResolveMFA(r.Context(), req.MFAChallenge)
	if err != nil {
		s.sessionRepo.HitRate(r, ip)
		return respondAuthFailure(r, err)
	}
	verifiedIdent, err := identity.CompleteAdminMFA(
		r.Context(), s.db, ch.Identity, req.Code, ip,
		func(ctx context.Context) error { return s.sessionRepo.ConsumeMFA(ctx, ch) },
	)
	if err != nil {
		s.sessionRepo.HitRate(r, ip)
		return respondAuthFailure(r, err)
	}
	reply, err := s.completeLogin(r.Context(), verifiedIdent)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	s.sessionRepo.ClearRate(r, ip)
	return httpx.OK(r, reply)
}

type refreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

// Rules 声明刷新令牌必填与长度约束。
func (req *refreshRequest) Rules() validation.Rules {
	return validation.For(req,
		rule.Field(&req.RefreshToken, rule.Required.Message("invalid refresh token"), rule.Max(256).Message("invalid refresh token")),
	)
}

func (s *Service) handleRefresh(r *web.Request) *web.Response {
	ip := s.clientIP(r)
	if err := s.sessionRepo.CheckRate(r, ip); err != nil {
		return respondAuthFailure(r, err)
	}
	req, err := httpx.ValidateStrict[refreshRequest](r, r.Limits().Body, false)
	if err != nil {
		s.sessionRepo.HitRate(r, ip)
		return web.Fail(err)
	}
	rotated, err := s.sessionRepo.Rotate(r.Context(), req.RefreshToken)
	if err != nil {
		s.sessionRepo.HitRate(r, ip)
		return respondAuthFailure(r, err)
	}
	profile, err := s.profileFor(r.Context(), rotated.Record)
	if err != nil {
		s.sessionRepo.HitRate(r, ip)
		s.sessionRepo.Revoke(r.Context(), rotated.Refresh)
		return respondAuthFailure(r, err)
	}
	reply, err := s.issueReply(r.Context(), profile, rotated.SID, rotated.Refresh)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	s.sessionRepo.ClearRate(r, ip)
	return httpx.OK(r, reply)
}

func (s *Service) handleMe(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	return httpx.OK(r, profile)
}

func (s *Service) handleLogout(r *web.Request) *web.Response {
	_, sid, err := s.currentAuth(r)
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

// Rules 声明修改密码的基础非空与不同密码校验（字节长度由处理函数按 bcrypt 上限检查）。
func (req *changePasswordRequest) Rules() validation.Rules {
	return validation.For(req,
		rule.Field(&req.OldPassword, rule.Required.Message("新密码须与旧密码不同且长度为 12–72 字节")),
		rule.Field(&req.NewPassword, rule.Required.Message("新密码须与旧密码不同且长度为 12–72 字节"), rule.Different(&req.OldPassword).Message("新密码须与旧密码不同且长度为 12–72 字节")),
	)
}

func (s *Service) handleChangePassword(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	req, err := httpx.ValidateStrict[changePasswordRequest](r, r.Limits().Body, false)
	if err != nil {
		return web.Fail(err)
	}
	if !fitsRunes(req.OldPassword, 72) ||
		utf8.RuneCountInString(req.NewPassword) < 12 ||
		len(req.NewPassword) < 12 || len(req.NewPassword) > 72 ||
		req.OldPassword == req.NewPassword {
		return failInvalid("新密码须与旧密码不同且长度为 12–72 字节")
	}
	if err := s.sessionRepo.attemptAccountRate(r.Context(), fmt.Sprintf("admin:change-password:rate:%d", profile.ID)); err != nil {
		if errors.Is(err, errSettingsRate) {
			ctx, auditErr := mysql.EnsureContext(r, s.db)
			if auditErr == nil {
				auditErr = audit.AppendCtx(ctx, audit.Actor{ID: profile.ID, Username: profile.Username, ClientIP: s.clientIP(r)}, audit.Change{
					Module: "auth", Action: "change_password_rate_limited", TargetID: profile.ID,
					RequestID: httpx.RequestID(r),
				})
			}
			if auditErr != nil {
				slog.Warn("管理员改密限流审计未写入")
			}
		}
		return respondMFASettingsFailure(r, err)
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
		return failAPI(detail.status, uint16(detail.code), detail.message)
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
