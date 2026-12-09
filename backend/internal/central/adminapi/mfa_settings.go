package adminapi

import (
	"context"
	"crypto/subtle"
	"database/sql"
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

type mfaPendingEnrollment struct {
	ID          string    `json:"id"`
	Secret      string    `json:"secret"`
	AdminID     uint64    `json:"admin_id"`
	AuthVersion uint64    `json:"auth_version"`
	SessionID   string    `json:"session_id"`
	ExpiresAt   time.Time `json:"expires_at"`
}

func (s *Service) handleMFASettings(r *web.Request) *web.Response {
	profile, sid, err := s.authenticate(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	req, errMsg := decodeStrictJSON[mfaSettingsRequest](r, false)
	if errMsg != "" {
		return httpx.Invalid(r, errMsg)
	}

	action, ok := parseMFASettingsAction(req)
	if !ok {
		return httpx.Invalid(r, "请按操作提供当前密码、绑定标识和六位验证码")
	}

	ip := s.clientIP(r)
	// 受理后使用脱离连接取消的有限超时上下文完成事务与租锁清理，避免对端中断导致半提交。
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
	defer cancel()

	reply, err := s.applyMFASettings(opCtx, profile, sid, action, ip)
	if err != nil {
		return respondMFASettingsFailure(r, err)
	}
	return httpx.OK(r, reply)
}

type parsedMFAAction struct {
	kind         string
	password     string
	code         string
	enrollmentID string
}

func parseMFASettingsAction(req mfaSettingsRequest) (parsedMFAAction, bool) {
	if req.Action == nil {
		return parsedMFAAction{}, false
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
			return parsedMFAAction{kind: "enrol", password: password}, true
		}
	case "confirm":
		if password == "" && hasCode && len(enrollID) == 43 {
			return parsedMFAAction{kind: "confirm", enrollmentID: enrollID, code: code}, true
		}
	case "disable":
		if hasPassword && hasCode && enrollID == "" {
			return parsedMFAAction{kind: "disable", password: password, code: code}, true
		}
	}
	return parsedMFAAction{}, false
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
	action parsedMFAAction,
	ip string,
) (mfaSettingsReply, error) {
	owner, err := session.RandomToken(16)
	if err != nil {
		return mfaSettingsReply{}, errSettingsUnavailable
	}
	lockKey := fmt.Sprintf("admin:mfa-settings:lock:%d", profile.ID)
	rateKey := fmt.Sprintf("admin:mfa-settings:rate:%d", profile.ID)

	attempts, err := s.sessionRepo.CountAttempt(ctx, rateKey)
	if err != nil {
		return mfaSettingsReply{}, errSettingsUnavailable
	}
	if attempts > 5 {
		return mfaSettingsReply{}, errSettingsRate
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
	action parsedMFAAction,
	ip string,
) (mfaSettingsReply, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return mfaSettingsReply{}, err
	}
	defer func() { _ = tx.Rollback() }()

	account, err := identity.LockAdminAccount(ctx, tx, profile.ID)
	if err != nil {
		return mfaSettingsReply{}, err
	}
	if account.Status != "active" || account.AuthVersion != profile.AuthVersion {
		return mfaSettingsReply{}, identity.ErrCredentials
	}

	pendingKey := fmt.Sprintf("admin:mfa-settings:pending:%d", account.ID)
	var reply mfaSettingsReply

	switch action.kind {
	case "enrol":
		ok, err := s.passwords.Verify(ctx, action.password, account.PasswordHash)
		if err != nil {
			return mfaSettingsReply{}, err
		}
		if !ok {
			return mfaSettingsReply{}, identity.ErrSettingsProof
		}
		if account.MFAEnabled {
			return mfaSettingsReply{}, errSettingsState
		}
		secret, err := identity.NewTOTPSecret()
		if err != nil {
			return mfaSettingsReply{}, errSettingsUnavailable
		}
		enrollID, err := session.RandomToken(32)
		if err != nil {
			return mfaSettingsReply{}, errSettingsUnavailable
		}
		uri := identity.OTPAuthURI(account.Username, secret)
		pendingBytes, err := json.Marshal(mfaPendingEnrollment{
			ID:          enrollID,
			Secret:      secret,
			AdminID:     account.ID,
			AuthVersion: account.AuthVersion,
			SessionID:   sid,
			ExpiresAt:   time.Now().UTC().Add(mfaEnrollmentTTL),
		})
		if err != nil {
			return mfaSettingsReply{}, err
		}
		if err := s.cache.Set(ctx, pendingKey, string(pendingBytes), mfaEnrollmentTTL).Err(); err != nil {
			return mfaSettingsReply{}, errSettingsUnavailable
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
			return mfaSettingsReply{}, errSettingsState
		}
		raw, err := s.cache.Get(ctx, pendingKey).Result()
		if errors.Is(err, goredis.Nil) {
			return mfaSettingsReply{}, errSettingsPending
		}
		if err != nil {
			return mfaSettingsReply{}, errSettingsUnavailable
		}
		var pending mfaPendingEnrollment
		if err := json.Unmarshal([]byte(raw), &pending); err != nil {
			return mfaSettingsReply{}, errSettingsPending
		}
		now := time.Now().UTC()
		if pending.AdminID != account.ID ||
			pending.AuthVersion != account.AuthVersion ||
			pending.SessionID != sid ||
			!now.Before(pending.ExpiresAt) ||
			subtle.ConstantTimeCompare([]byte(pending.ID), []byte(action.enrollmentID)) != 1 {
			return mfaSettingsReply{}, errSettingsPending
		}
		step, ok := identity.TOTPStep(pending.Secret, action.code, now)
		if !ok {
			return mfaSettingsReply{}, identity.ErrSettingsProof
		}
		if account.MFASecret != nil && *account.MFASecret == pending.Secret &&
			account.MFALastStep != nil && step <= *account.MFALastStep {
			return mfaSettingsReply{}, identity.ErrUsedTotp
		}
		deleted, err := s.sessionRepo.CompareDelete(ctx, pendingKey, raw)
		if err != nil {
			return mfaSettingsReply{}, errSettingsUnavailable
		}
		if !deleted {
			return mfaSettingsReply{}, errSettingsPending
		}
		if err := identity.SetAdminMFA(ctx, tx, account, &pending.Secret, &step, ip); err != nil {
			return mfaSettingsReply{}, err
		}
		reply = mfaSettingsReply{MFAEnabled: true, SessionsRevoked: true}

	case "disable":
		ok, err := s.passwords.Verify(ctx, action.password, account.PasswordHash)
		if err != nil {
			return mfaSettingsReply{}, err
		}
		if !ok {
			return mfaSettingsReply{}, identity.ErrSettingsProof
		}
		if !account.MFAEnabled || account.MFASecret == nil {
			return mfaSettingsReply{}, errSettingsState
		}
		step, ok := identity.TOTPStep(*account.MFASecret, action.code, time.Now().UTC())
		if !ok {
			return mfaSettingsReply{}, identity.ErrSettingsProof
		}
		if account.MFALastStep != nil && step <= *account.MFALastStep {
			return mfaSettingsReply{}, identity.ErrUsedTotp
		}
		_ = s.cache.Del(ctx, pendingKey).Err()
		if err := identity.SetAdminMFA(ctx, tx, account, nil, nil, ip); err != nil {
			return mfaSettingsReply{}, err
		}
		reply = mfaSettingsReply{MFAEnabled: false, SessionsRevoked: true}
	}

	if err := tx.Commit(); err != nil {
		return mfaSettingsReply{}, err
	}
	return reply, nil
}

func respondMFASettingsFailure(r *web.Request, err error) *web.Response {
	switch {
	case errors.Is(err, identity.ErrSettingsProof), errors.Is(err, identity.ErrInvalidTotp):
		return httpx.Error(r, http.StatusBadRequest, 1002, "密码或验证码校验失败")
	case errors.Is(err, identity.ErrUsedTotp):
		return httpx.Error(r, http.StatusBadRequest, 1002, "该验证码已使用，请等待下一个验证码")
	case errors.Is(err, errSettingsPending):
		return httpx.Error(r, http.StatusConflict, 2009, "绑定已过期或已被替换，请重新开始")
	case errors.Is(err, errSettingsState):
		return httpx.Error(r, http.StatusConflict, 2009, "双因素认证状态已改变，请刷新后重试")
	case errors.Is(err, errSettingsBusy):
		return httpx.Error(r, http.StatusConflict, 2009, "账号安全设置正在处理中，请稍后重试")
	case errors.Is(err, errSettingsRate):
		return respondRateLimited(r, "安全验证过于频繁，请稍后重试")
	default:
		return respondAuthFailure(r, err)
	}
}
