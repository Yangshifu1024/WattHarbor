package adminapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"go.laravel.com/web"

	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/session"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
)

const mfaEnrollmentTTL = 300 * time.Second

var (
	errSettingsRate        = errors.New("安全设置请求过于频繁")
	errSettingsBusy        = errors.New("安全设置租锁已占用")
	errSettingsState       = errors.New("安全设置状态已变化")
	errSettingsPending     = errors.New("安全设置待确认记录无效")
	errSettingsUnavailable = errors.New("安全设置暂不可用")
)

type mfaSettingsRequest struct {
	Action       *string `json:"action"`
	Password     *string `json:"password"`
	Code         *string `json:"code"`
	EnrollmentID *string `json:"enrollment_id"`
}

type mfaSettingsReply struct {
	EnrollmentID    *string `json:"enrollment_id,omitempty"`
	Secret          *string `json:"secret,omitempty"`
	OTPAuthURI      *string `json:"otpauth_uri,omitempty"`
	ExpiresIn       *uint64 `json:"expires_in,omitempty"`
	MFAEnabled      bool    `json:"mfa_enabled"`
	SessionsRevoked bool    `json:"sessions_revoked"`
}

type mfaPendingEnrollmentEntity struct {
	ID          string    `json:"id"`
	Secret      string    `json:"secret"`
	AdminID     uint64    `json:"admin_id"`
	AuthVersion uint64    `json:"auth_version"`
	SessionID   string    `json:"session_id"`
	ExpiresAt   time.Time `json:"expires_at"`
}

func (s *Service) handleMFASettings(r *web.Request) *web.Response {
	profile, sid, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	req, err := httpx.ValidateStrict[mfaSettingsRequest](r, r.Limits().Body, false)
	if err != nil {
		return web.Fail(err)
	}

	action, ok := parseMFASettingsAction(req)
	if !ok {
		return failInvalid("请按操作提供当前密码、绑定标识和六位验证码")
	}

	ip := s.clientIP(r)
	// 受理后使用脱离连接取消的有限超时上下文完成事务与租锁清理，避免对端中断导致半提交。
	// 保留外层请求携带的 App 缓存与 DB 作用域，使 rate 与 db.Transaction 复用共享连接池。
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
	defer cancel()

	reply, err := s.applyMFASettings(opCtx, profile, sid, action, ip)
	if err != nil {
		return respondMFASettingsFailure(r, err)
	}
	return httpx.OK(r, reply)
}

type mfaActionRequest struct {
	kind         string
	password     string
	code         string
	enrollmentID string
}

func parseMFASettingsAction(req mfaSettingsRequest) (mfaActionRequest, bool) {
	if req.Action == nil {
		return mfaActionRequest{}, false
	}
	var password, rawCode, enrollID string
	if req.Password != nil {
		password = *req.Password
	}
	if req.Code != nil {
		rawCode = *req.Code
	}
	if req.EnrollmentID != nil {
		enrollID = *req.EnrollmentID
	}
	code := strings.TrimSpace(rawCode)
	hasPassword := len(password) >= 1 && len(password) <= 72
	hasCode := isSixDigits(code)

	switch *req.Action {
	case "enrol":
		if hasPassword && code == "" && enrollID == "" {
			return mfaActionRequest{kind: "enrol", password: password}, true
		}
	case "confirm":
		if password == "" && hasCode && len(enrollID) == 43 {
			return mfaActionRequest{kind: "confirm", enrollmentID: enrollID, code: code}, true
		}
	case "disable":
		if hasPassword && hasCode && enrollID == "" {
			return mfaActionRequest{kind: "disable", password: password, code: code}, true
		}
	}
	return mfaActionRequest{}, false
}

func isSixDigits(s string) bool {
	if len(s) != 6 {
		return false
	}
	for i := 0; i < 6; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func (s *Service) applyMFASettings(
	ctx context.Context,
	profile *identity.AdminProfile,
	sid string,
	action mfaActionRequest,
	ip string,
) (mfaSettingsReply, error) {
	owner, err := session.RandomToken(16)
	if err != nil {
		return mfaSettingsReply{}, errSettingsUnavailable
	}
	lockKey := fmt.Sprintf("admin:mfa-settings:lock:%d", profile.ID)

	if err := s.sessionRepo.AttemptSettingsRate(ctx, profile.ID); err != nil {
		return mfaSettingsReply{}, err
	}
	acquired, err := s.cache.SetNX(ctx, lockKey, owner, 30*time.Second).Result()
	if err != nil {
		return mfaSettingsReply{}, errSettingsUnavailable
	}
	if !acquired {
		return mfaSettingsReply{}, errSettingsBusy
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, _ = s.sessionRepo.CompareDelete(releaseCtx, lockKey, owner)
	}()

	return s.runMFASettingsTx(ctx, profile, sid, action, ip)
}

func (s *Service) runMFASettingsTx(
	ctx context.Context,
	profile *identity.AdminProfile,
	sid string,
	action mfaActionRequest,
	ip string,
) (mfaSettingsReply, error) {
	txCtx, err := mysql.EnsureContext(ctx, s.db)
	if err != nil {
		return mfaSettingsReply{}, errSettingsUnavailable
	}
	var reply mfaSettingsReply
	err = identity.RunAdminSettingsTxCtx(txCtx, profile, func(txCtx context.Context, account *identity.AdminAccount) error {
		pendingKey := fmt.Sprintf("admin:mfa-settings:pending:%d", account.ID)

		switch action.kind {
		case "enrol":
			ok, err := s.passwords.Verify(txCtx, action.password, account.PasswordHash)
			if err != nil {
				return err
			}
			if !ok {
				return identity.ErrSettingsProof
			}
			if account.MFAEnabled {
				return errSettingsState
			}
			secret, err := identity.NewTOTPSecret()
			if err != nil {
				return errSettingsUnavailable
			}
			enrollID, err := session.RandomToken(32)
			if err != nil {
				return errSettingsUnavailable
			}
			uri := identity.OTPAuthURI(account.Username, secret)
			pendingBytes, err := json.Marshal(mfaPendingEnrollmentEntity{ //nolint:gosec // 仅序列化写入受控 Redis 短期 MFA 绑定缓存
				ID:          enrollID,
				Secret:      secret,
				AdminID:     account.ID,
				AuthVersion: account.AuthVersion,
				SessionID:   sid,
				ExpiresAt:   time.Now().UTC().Add(mfaEnrollmentTTL),
			})
			if err != nil {
				return err
			}
			if err := s.cache.Set(txCtx, pendingKey, string(pendingBytes), mfaEnrollmentTTL).Err(); err != nil {
				return errSettingsUnavailable
			}
			expiresSec := uint64(mfaEnrollmentTTL.Seconds())
			reply = mfaSettingsReply{
				EnrollmentID: &enrollID,
				Secret:       &secret,
				OTPAuthURI:   &uri,
				ExpiresIn:    &expiresSec,
			}

		case "confirm":
			if account.MFAEnabled {
				return errSettingsState
			}
			raw, err := s.cache.Get(txCtx, pendingKey).Result()
			if errors.Is(err, goredis.Nil) {
				return errSettingsPending
			}
			if err != nil {
				return errSettingsUnavailable
			}
			var pending mfaPendingEnrollmentEntity
			if err := json.Unmarshal([]byte(raw), &pending); err != nil {
				return errSettingsPending
			}
			now := time.Now().UTC()
			if pending.AdminID != account.ID ||
				pending.AuthVersion != account.AuthVersion ||
				pending.SessionID != sid ||
				!now.Before(pending.ExpiresAt) ||
				subtle.ConstantTimeCompare([]byte(pending.ID), []byte(action.enrollmentID)) != 1 {
				return errSettingsPending
			}
			step, ok := identity.TOTPStep(pending.Secret, action.code, now)
			if !ok {
				return identity.ErrSettingsProof
			}
			if account.MFASecret != nil && *account.MFASecret == pending.Secret &&
				account.MFALastStep != nil && step <= *account.MFALastStep {
				return identity.ErrUsedTotp
			}
			deleted, err := s.sessionRepo.CompareDelete(txCtx, pendingKey, raw)
			if err != nil {
				return errSettingsUnavailable
			}
			if !deleted {
				return errSettingsPending
			}
			if err := identity.SetAdminMFACtx(txCtx, account, &pending.Secret, &step, ip); err != nil {
				return err
			}
			reply = mfaSettingsReply{MFAEnabled: true, SessionsRevoked: true}

		case "disable":
			ok, err := s.passwords.Verify(txCtx, action.password, account.PasswordHash)
			if err != nil {
				return err
			}
			if !ok {
				return identity.ErrSettingsProof
			}
			if !account.MFAEnabled || account.MFASecret == nil {
				return errSettingsState
			}
			step, ok := identity.TOTPStep(*account.MFASecret, action.code, time.Now().UTC())
			if !ok {
				return identity.ErrSettingsProof
			}
			if account.MFALastStep != nil && step <= *account.MFALastStep {
				return identity.ErrUsedTotp
			}
			_ = s.cache.Del(txCtx, pendingKey).Err()
			if err := identity.SetAdminMFACtx(txCtx, account, nil, nil, ip); err != nil {
				return err
			}
			reply = mfaSettingsReply{MFAEnabled: false, SessionsRevoked: true}
		}

		return nil
	})
	if err != nil {
		return mfaSettingsReply{}, err
	}
	return reply, nil
}

func respondMFASettingsFailure(r *web.Request, err error) *web.Response {
	switch {
	case errors.Is(err, identity.ErrSettingsProof), errors.Is(err, identity.ErrInvalidTotp):
		return failAPI(http.StatusBadRequest, 1002, "密码或验证码校验失败")
	case errors.Is(err, identity.ErrUsedTotp):
		return failAPI(http.StatusBadRequest, 1002, "该验证码已使用，请等待下一个验证码")
	case errors.Is(err, errSettingsPending):
		return failAPI(http.StatusConflict, 2009, "绑定已过期或已被替换，请重新开始")
	case errors.Is(err, errSettingsState):
		return failAPI(http.StatusConflict, 2009, "双因素认证状态已改变，请刷新后重试")
	case errors.Is(err, errSettingsBusy):
		return failAPI(http.StatusConflict, 2009, "账号安全设置正在处理中，请稍后重试")
	case errors.Is(err, errSettingsRate):
		return respondRateLimited(r, "安全验证过于频繁，请稍后重试")
	default:
		return respondAuthFailure(r, err)
	}
}
