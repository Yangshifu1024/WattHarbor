package adminapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	goredis "github.com/redis/go-redis/v9"
	"go.laravel.com/web"

	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
)

type codedAccountErr struct {
	status  int
	code    int
	message string
}

func (e *codedAccountErr) Error() string { return e.message }

func (s *Service) handleAdminUsersList(r *web.Request) *web.Response {
	rawQuery := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(rawQuery, 20, 1_000_000)
	if err != nil {
		return failInvalid(err.Error())
	}
	kw, _ := paging.QueryFirst(rawQuery, "keyword")
	keyword := strings.TrimSpace(kw)
	status, _ := paging.QueryFirst(rawQuery, "status")
	if utf8.RuneCountInString(keyword) > 128 || (status != "" && status != "active" && status != "disabled" && status != "locked") {
		return failInvalid("关键词过长或状态无效")
	}

	items, total, err := identity.ListAdminUsers(r.Context(), s.db, page, keyword, status)
	if err != nil {
		return respondAccountError(r, err)
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

type createAdminUserRequest struct {
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	Password    string `json:"password"`
	RoleID      uint64 `json:"role_id"`
	Phone       string `json:"phone"`
}

func (s *Service) handleAdminUserCreate(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	req, err := httpx.ValidateStrict[createAdminUserRequest](r, r.Limits().Body, true)
	if err != nil {
		return web.Fail(err)
	}
	if !validAdminUsername(req.Username) ||
		!validAdminPassword(req.Password) ||
		utf8.RuneCountInString(req.DisplayName) > 64 ||
		len(req.Phone) > 32 ||
		req.RoleID == 0 {
		return failInvalid("用户名须为 3–64 位英文/数字，密码须为 12–72 字节，并选择有效角色")
	}

	hash, err := s.passwords.Hash(r.Context(), req.Password)
	if err != nil {
		return respondAccountError(r, err)
	}

	id, err := identity.CreateAdminUser(r.Context(), s.db, profile, identity.CreateAdminUserRequest{
		Username:     req.Username,
		DisplayName:  req.DisplayName,
		PasswordHash: hash,
		Phone:        req.Phone,
		RoleID:       req.RoleID,
		ClientIP:     s.clientIP(r),
		RequestID:    httpx.RequestID(r),
	})
	if err != nil {
		return respondAccountError(r, err)
	}
	return httpx.OK(r, map[string]int64{"id": id})
}

type updateAdminUserRequest struct {
	DisplayName *string `json:"display_name"`
	Phone       *string `json:"phone"`
	Email       *string `json:"email"`
	RoleID      *uint64 `json:"role_id"`
	Status      *string `json:"status"`
}

func (s *Service) handleAdminUserUpdate(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	targetID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}
	req, err := httpx.ValidateStrict[updateAdminUserRequest](r, r.Limits().Body, true)
	if err != nil {
		return web.Fail(err)
	}
	if req.DisplayName != nil && utf8.RuneCountInString(*req.DisplayName) > 128 {
		return failInvalid("显示名称过长")
	}
	if req.Phone != nil && len(*req.Phone) > 32 {
		return failInvalid("手机号过长")
	}
	if req.Email != nil && (len(*req.Email) > 128 || (*req.Email != "" && !strings.Contains(*req.Email, "@"))) {
		return failInvalid("邮箱格式无效")
	}
	if req.Status != nil && *req.Status != "active" && *req.Status != "disabled" {
		return failInvalid("账号状态无效")
	}
	if req.DisplayName == nil && req.Phone == nil && req.Email == nil && req.RoleID == nil && req.Status == nil {
		return failInvalid("没有可更新的字段")
	}

	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return respondAccountError(r, err)
	}
	reply, err := identity.MutateAdminUserCtx(txCtx, profile, targetID, rbac.PermAdminUserUpdate, s.clientIP(r), httpx.RequestID(r),
		func(txCtx context.Context, actor *identity.AdminProfile, before *identity.AdminSnapshotEntity) (string, any, any, error) {
			var newRoleID *uint64
			if req.RoleID != nil && (before.RoleID == nil || *req.RoleID != *before.RoleID) {
				val := *req.RoleID
				newRoleID = &val
			}
			disables := req.Status != nil && *req.Status == "disabled"
			if before.ID == actor.ID && (disables || newRoleID != nil) {
				return "", nil, nil, &codedAccountErr{status: http.StatusConflict, code: 2009, message: identity.ErrAdminUserConflict.Error()}
			}
			var newRoleCode string
			if newRoleID != nil {
				code, err := identity.AssignAdminRoleCtx(txCtx, actor, *newRoleID, false)
				if err != nil {
					return "", nil, nil, err
				}
				newRoleCode = code
			}
			if disables || newRoleID != nil {
				if err := identity.ProtectLastCustomerAdminCtx(txCtx, before); err != nil {
					return "", nil, nil, err
				}
			}
			revoke := newRoleID != nil || (req.Status != nil && *req.Status != before.Status)
			revokeInc := uint8(0)
			if revoke {
				revokeInc = 1
			}
			if err := identity.UpdateAdminUserCtx(txCtx, before.ID, identity.UpdateAdminUserRequest{
				DisplayName: req.DisplayName,
				Phone:       req.Phone,
				Email:       req.Email,
				RoleID:      newRoleID,
				Status:      req.Status,
				RevokeInc:   revokeInc,
			}); err != nil {
				return "", nil, nil, err
			}
			if newRoleID != nil {
				if err := identity.SyncRoleAssignmentsCtx(txCtx, before.ID, newRoleCode); err != nil {
					return "", nil, nil, err
				}
			}
			return "update", map[string]any{
				"id":               before.ID,
				"sessions_revoked": revoke,
			}, req, nil
		})
	if err != nil {
		return respondAccountError(r, err)
	}
	return httpx.OK(r, reply)
}

func (s *Service) handleAdminUserDelete(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	targetID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}
	if targetID == profile.ID {
		return failAPI(http.StatusConflict, 2009, "不能删除当前登录账号")
	}

	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return respondAccountError(r, err)
	}
	reply, err := identity.MutateAdminUserCtx(txCtx, profile, targetID, rbac.PermAdminUserDelete, s.clientIP(r), httpx.RequestID(r),
		func(txCtx context.Context, actor *identity.AdminProfile, before *identity.AdminSnapshotEntity) (string, any, any, error) {
			if err := identity.ProtectLastCustomerAdminCtx(txCtx, before); err != nil {
				return "", nil, nil, err
			}
			if err := identity.SoftDeleteAdminUserCtx(txCtx, before.ID, actor.ID); err != nil {
				return "", nil, nil, err
			}
			if err := identity.ClearRoleAssignmentsCtx(txCtx, before.ID); err != nil {
				return "", nil, nil, err
			}
			return "delete", map[string]any{"id": before.ID, "deleted": true}, nil, nil
		})
	if err != nil {
		return respondAccountError(r, err)
	}
	return httpx.OK(r, reply)
}

func (s *Service) handleAdminUserUnlock(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	targetID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}

	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return respondAccountError(r, err)
	}
	reply, err := identity.MutateAdminUserCtx(txCtx, profile, targetID, rbac.PermAdminUserUpdate, s.clientIP(r), httpx.RequestID(r),
		func(txCtx context.Context, _ *identity.AdminProfile, before *identity.AdminSnapshotEntity) (string, any, any, error) {
			inc := uint8(0)
			if before.Status != "active" {
				inc = 1
			}
			if err := identity.UnlockAdminUserCtx(txCtx, before.ID, inc); err != nil {
				return "", nil, nil, err
			}
			return "unlock", map[string]any{"id": before.ID, "unlocked": true}, nil, nil
		})
	if err != nil {
		return respondAccountError(r, err)
	}
	return httpx.OK(r, reply)
}

type resetPasswordRequest struct {
	NewPassword string `json:"new_password"`
}

func (s *Service) handleAdminUserResetPassword(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	targetID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}
	req, err := httpx.ValidateStrict[resetPasswordRequest](r, r.Limits().Body, true)
	if err != nil {
		return web.Fail(err)
	}
	if !validAdminPassword(req.NewPassword) {
		return failInvalid("新密码须为 12–72 字节")
	}
	hashed, err := s.passwords.Hash(r.Context(), req.NewPassword)
	if err != nil {
		return respondAccountError(r, err)
	}

	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return respondAccountError(r, err)
	}
	reply, err := identity.MutateAdminUserCtx(txCtx, profile, targetID, rbac.PermAdminUserResetPassword, s.clientIP(r), httpx.RequestID(r),
		func(txCtx context.Context, _ *identity.AdminProfile, before *identity.AdminSnapshotEntity) (string, any, any, error) {
			if err := identity.ResetAdminUserPasswordCtx(txCtx, before.ID, hashed); err != nil {
				return "", nil, nil, err
			}
			return "reset_password", map[string]any{"id": before.ID, "sessions_revoked": true}, nil, nil
		})
	if err != nil {
		return respondAccountError(r, err)
	}
	return httpx.OK(r, reply)
}

type adminMFARequest struct {
	Action *string `json:"action"`
	Secret *string `json:"secret"`
	Code   *string `json:"code"`
}

func (s *Service) handleAdminUserMFA(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	targetID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}
	req, err := httpx.ValidateStrict[adminMFARequest](r, r.Limits().Body, true)
	if err != nil {
		return web.Fail(err)
	}
	if targetID == profile.ID {
		return failAPI(http.StatusConflict, 2009, "请使用本人账号的安全设置修改双因素认证")
	}
	if req.Action == nil {
		return failInvalid("请指定 enrol、confirm 或 disable")
	}
	switch *req.Action {
	case "enrol", "disable":
	case "confirm":
		if req.Secret == nil || *req.Secret == "" || req.Code == nil || *req.Code == "" {
			return failInvalid("请提供密钥和验证码")
		}
	default:
		return failInvalid("请指定 enrol、confirm 或 disable")
	}

	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return respondAccountError(r, err)
	}
	reply, err := identity.MutateAdminUserCtx(txCtx, profile, targetID, rbac.PermAdminUserUpdate, s.clientIP(r), httpx.RequestID(r),
		func(txCtx context.Context, _ *identity.AdminProfile, before *identity.AdminSnapshotEntity) (string, any, any, error) {
			account, err := identity.LockAdminAccountCtx(txCtx, before.ID)
			if err != nil {
				return "", nil, nil, err
			}
			if *req.Action == "disable" {
				genInc := uint8(0)
				if account.MFASecret != nil {
					genInc = 1
				}
				// 提升认证版本，同时使尚未确认的管理端绑定失效。
				if err := identity.WriteAdminUserMFACtx(txCtx, before.ID, nil, false, nil, genInc, 1); err != nil {
					return "", nil, nil, err
				}
				return "mfa_disable", map[string]any{"id": before.ID, "mfa_enabled": false}, nil, nil
			}
			if s.cache == nil {
				return "", nil, nil, errSettingsUnavailable
			}
			pendingKey := "admin:mfa-managed:pending:" + strconv.FormatUint(account.ID, 10)
			if *req.Action == "enrol" {
				secret, err := identity.NewTOTPSecret()
				if err != nil {
					return "", nil, nil, err
				}
				secretVersion := account.MFASecretVersion
				if !account.MFAEnabled && account.MFASecret != nil {
					// 新登记替代升级前尚未确认的密钥，避免候选记录到期后恢复旧密钥。
					if err := identity.WriteAdminUserMFACtx(txCtx, before.ID, nil, false, nil, 1, 0); err != nil {
						return "", nil, nil, err
					}
					secretVersion++
				}
				pending, err := json.Marshal(managedMFAPendingEntity{ //nolint:gosec // 仅写入受控 Redis 的短期绑定记录。
					Secret: secret, AuthVersion: account.AuthVersion, SecretVersion: secretVersion,
				})
				if err != nil {
					return "", nil, nil, err
				}
				// 先保存短期候选密钥，原验证器继续使用到确认事务提交。
				if err := s.cache.Set(txCtx, pendingKey, pending, mfaEnrollmentTTL).Err(); err != nil {
					return "", nil, nil, errSettingsUnavailable
				}
				return "mfa_enrol", map[string]any{
					"secret": secret, "otpauth_uri": identity.OTPAuthURI(account.Username, secret), "enabled": account.MFAEnabled,
				}, nil, nil
			}
			secret, err := s.pendingManagedMFASecret(txCtx, pendingKey, account)
			if err != nil {
				return "", nil, nil, err
			}
			matchedStep, ok := identity.TOTPStep(secret, *req.Code, time.Now().UTC())
			sameSecret := account.MFASecret != nil && subtle.ConstantTimeCompare([]byte(*account.MFASecret), []byte(secret)) == 1
			if !ok || subtle.ConstantTimeCompare([]byte(secret), []byte(*req.Secret)) != 1 ||
				(sameSecret && account.MFALastStep != nil && matchedStep <= *account.MFALastStep) {
				return "", nil, nil, invalidManagedMFAProof()
			}
			genInc := uint8(1)
			if sameSecret {
				genInc = 0
			}
			// 同事务启用新密钥，记住确认已消耗的步长，并撤销旧会话及候选绑定。
			if err := identity.WriteAdminUserMFACtx(txCtx, before.ID, &secret, true, matchedStep, genInc, 1); err != nil {
				return "", nil, nil, err
			}
			return "mfa_enable", map[string]any{"id": before.ID, "mfa_enabled": true}, nil, nil
		})
	if err != nil {
		return respondAccountError(r, err)
	}
	return httpx.OK(r, reply)
}

type managedMFAPendingEntity struct {
	Secret        string `json:"secret"`
	AuthVersion   uint64 `json:"auth_version"`
	SecretVersion uint64 `json:"secret_version"`
}

func invalidManagedMFAProof() error {
	return &codedAccountErr{status: http.StatusBadRequest, code: 1005, message: "绑定申请已失效或验证码校验失败"}
}

func (s *Service) pendingManagedMFASecret(ctx context.Context, key string, account *identity.AdminAccount) (string, error) {
	raw, err := s.cache.Get(ctx, key).Bytes()
	if errors.Is(err, goredis.Nil) {
		// 兼容升级前已登记、从未启用且尚未确认的密钥。
		if !account.MFAEnabled && account.MFASecret != nil && *account.MFASecret != "" {
			return *account.MFASecret, nil
		}
		return "", invalidManagedMFAProof()
	}
	if err != nil {
		return "", errSettingsUnavailable
	}
	var pending managedMFAPendingEntity
	if err := json.Unmarshal(raw, &pending); err != nil || pending.Secret == "" ||
		pending.AuthVersion != account.AuthVersion || pending.SecretVersion != account.MFASecretVersion {
		return "", invalidManagedMFAProof()
	}
	return pending.Secret, nil
}

func respondAccountError(r *web.Request, err error) *web.Response {
	if errors.Is(err, identity.ErrCredentials) || errors.Is(err, identity.ErrPermission) {
		return respondAuthFailure(r, err)
	}
	var ce *codedAccountErr
	if errors.As(err, &ce) {
		return failAPI(ce.status, uint16(ce.code), ce.message)
	}
	switch {
	case errors.Is(err, identity.ErrAdminUserNotFound):
		return failAPI(http.StatusNotFound, 1004, err.Error())
	case errors.Is(err, identity.ErrAdminRoleInvalid):
		return failInvalid(err.Error())
	case errors.Is(err, identity.ErrAdminGrantExceeds), errors.Is(err, identity.ErrAdminTargetExceeds):
		return failAPI(http.StatusForbidden, 1003, err.Error())
	case errors.Is(err, identity.ErrAdminUserConflict), errors.Is(err, identity.ErrLastCustomerAdmin):
		return failAPI(http.StatusConflict, 2009, err.Error())
	}
	if mysql.IsUniqueViolation(err) {
		return failAPI(http.StatusConflict, 2009, "编码已存在，请使用其他编码")
	}
	slog.Warn("后台账号操作未完成", "error", err)
	return web.Fail(storageUnavailableError())
}

func validAdminUsername(u string) bool {
	if len(u) < 3 || len(u) > 64 {
		return false
	}
	for i := 0; i < len(u); i++ {
		b := u[i]
		if !((b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '.' || b == '-') {
			return false
		}
	}
	return true
}

func validAdminPassword(p string) bool {
	return len(p) >= 12 && len(p) <= 72
}
