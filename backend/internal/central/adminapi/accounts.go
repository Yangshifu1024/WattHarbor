package adminapi

import (
	"crypto/subtle"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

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
	if _, err := s.requirePermission(r, rbac.PermAdminUserRead); err != nil {
		return respondAuthFailure(r, err)
	}
	rawQuery := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(rawQuery, 20, 1_000_000)
	if err != nil {
		return httpx.Invalid(r, err.Error())
	}
	kw, _ := paging.QueryFirst(rawQuery, "keyword")
	keyword := strings.TrimSpace(kw)
	status, _ := paging.QueryFirst(rawQuery, "status")
	if utf8.RuneCountInString(keyword) > 128 || (status != "" && status != "active" && status != "disabled" && status != "locked") {
		return httpx.Invalid(r, "关键词过长或状态无效")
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
	profile, err := s.requirePermission(r, rbac.PermAdminUserCreate)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	req, errMsg := decodeStrictJSON[createAdminUserRequest](r, true)
	if errMsg != "" {
		return httpx.Invalid(r, errMsg)
	}
	if !validAdminUsername(req.Username) ||
		!validAdminPassword(req.Password) ||
		utf8.RuneCountInString(req.DisplayName) > 64 ||
		len(req.Phone) > 32 ||
		req.RoleID == 0 {
		return httpx.Invalid(r, "用户名须为 3–64 位英文/数字，密码须为 12–72 字节，并选择有效角色")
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
	profile, err := s.requirePermission(r, rbac.PermAdminUserUpdate)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	targetID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}
	req, errMsg := decodeStrictJSON[updateAdminUserRequest](r, true)
	if errMsg != "" {
		return httpx.Invalid(r, errMsg)
	}
	if req.DisplayName != nil && utf8.RuneCountInString(*req.DisplayName) > 128 {
		return httpx.Invalid(r, "显示名称过长")
	}
	if req.Phone != nil && len(*req.Phone) > 32 {
		return httpx.Invalid(r, "手机号过长")
	}
	if req.Email != nil && (len(*req.Email) > 128 || (*req.Email != "" && !strings.Contains(*req.Email, "@"))) {
		return httpx.Invalid(r, "邮箱格式无效")
	}
	if req.Status != nil && *req.Status != "active" && *req.Status != "disabled" {
		return httpx.Invalid(r, "账号状态无效")
	}
	if req.DisplayName == nil && req.Phone == nil && req.Email == nil && req.RoleID == nil && req.Status == nil {
		return httpx.Invalid(r, "没有可更新的字段")
	}

	reply, err := identity.MutateAdminUser(r.Context(), s.db, profile, targetID, rbac.PermAdminUserUpdate, s.clientIP(r), httpx.RequestID(r),
		func(tx *sql.Tx, actor *identity.AdminProfile, before *identity.AdminSnapshotEntity) (string, any, any, error) {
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
				code, err := identity.AssignAdminRole(r.Context(), tx, actor, *newRoleID, false)
				if err != nil {
					return "", nil, nil, err
				}
				newRoleCode = code
			}
			if disables || newRoleID != nil {
				if err := identity.ProtectLastCustomerAdmin(r.Context(), tx, before); err != nil {
					return "", nil, nil, err
				}
			}
			revoke := newRoleID != nil || (req.Status != nil && *req.Status != before.Status)
			revokeInc := uint8(0)
			if revoke {
				revokeInc = 1
			}
			if err := identity.UpdateAdminUser(r.Context(), tx, before.ID, identity.UpdateAdminUserRequest{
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
				if err := identity.SyncRoleAssignments(r.Context(), tx, before.ID, newRoleCode); err != nil {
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
	profile, err := s.requirePermission(r, rbac.PermAdminUserDelete)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	targetID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}
	if targetID == profile.ID {
		return httpx.Error(r, http.StatusConflict, 2009, "不能删除当前登录账号")
	}

	reply, err := identity.MutateAdminUser(r.Context(), s.db, profile, targetID, rbac.PermAdminUserDelete, s.clientIP(r), httpx.RequestID(r),
		func(tx *sql.Tx, actor *identity.AdminProfile, before *identity.AdminSnapshotEntity) (string, any, any, error) {
			if err := identity.ProtectLastCustomerAdmin(r.Context(), tx, before); err != nil {
				return "", nil, nil, err
			}
			if err := identity.SoftDeleteAdminUser(r.Context(), tx, before.ID, actor.ID); err != nil {
				return "", nil, nil, err
			}
			if err := identity.ClearRoleAssignments(r.Context(), tx, before.ID); err != nil {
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
	profile, err := s.requirePermission(r, rbac.PermAdminUserUpdate)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	targetID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}

	reply, err := identity.MutateAdminUser(r.Context(), s.db, profile, targetID, rbac.PermAdminUserUpdate, s.clientIP(r), httpx.RequestID(r),
		func(tx *sql.Tx, _ *identity.AdminProfile, before *identity.AdminSnapshotEntity) (string, any, any, error) {
			inc := uint8(0)
			if before.Status != "active" {
				inc = 1
			}
			if err := identity.UnlockAdminUser(r.Context(), tx, before.ID, inc); err != nil {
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
	profile, err := s.requirePermission(r, rbac.PermAdminUserResetPassword)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	targetID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}
	req, errMsg := decodeStrictJSON[resetPasswordRequest](r, true)
	if errMsg != "" {
		return httpx.Invalid(r, errMsg)
	}
	if !validAdminPassword(req.NewPassword) {
		return httpx.Invalid(r, "新密码须为 12–72 字节")
	}
	hashed, err := s.passwords.Hash(r.Context(), req.NewPassword)
	if err != nil {
		return respondAccountError(r, err)
	}

	reply, err := identity.MutateAdminUser(r.Context(), s.db, profile, targetID, rbac.PermAdminUserResetPassword, s.clientIP(r), httpx.RequestID(r),
		func(tx *sql.Tx, _ *identity.AdminProfile, before *identity.AdminSnapshotEntity) (string, any, any, error) {
			if err := identity.ResetAdminUserPassword(r.Context(), tx, before.ID, hashed); err != nil {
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
	profile, err := s.requirePermission(r, rbac.PermAdminUserUpdate)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	targetID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}
	req, errMsg := decodeStrictJSON[adminMFARequest](r, true)
	if errMsg != "" {
		return httpx.Invalid(r, errMsg)
	}
	if targetID == profile.ID {
		return httpx.Error(r, http.StatusConflict, 2009, "请使用本人账号的安全设置修改双因素认证")
	}
	if req.Action == nil {
		return httpx.Invalid(r, "请指定 enrol、confirm 或 disable")
	}
	switch *req.Action {
	case "enrol", "disable":
	case "confirm":
		if req.Secret == nil || *req.Secret == "" || req.Code == nil || *req.Code == "" {
			return httpx.Invalid(r, "请提供密钥和验证码")
		}
	default:
		return httpx.Invalid(r, "请指定 enrol、confirm 或 disable")
	}

	reply, err := identity.MutateAdminUser(r.Context(), s.db, profile, targetID, rbac.PermAdminUserUpdate, s.clientIP(r), httpx.RequestID(r),
		func(tx *sql.Tx, _ *identity.AdminProfile, before *identity.AdminSnapshotEntity) (string, any, any, error) {
			account, err := identity.LockAdminAccount(r.Context(), tx, before.ID)
			if err != nil {
				return "", nil, nil, err
			}
			now := time.Now().UTC()
			var action string
			var out any
			var nextSecret *string
			var nextEnabled bool
			var step *int64
			var revoke bool

			switch *req.Action {
			case "enrol":
				secret, err := identity.NewTOTPSecret()
				if err != nil {
					return "", nil, nil, err
				}
				uri := identity.OTPAuthURI(account.Username, secret)
				code, ok := identity.TOTPCode(secret, now)
				if !ok {
					return "", nil, nil, errors.New("生成验证码失败")
				}
				action = "mfa_enrol"
				out = map[string]any{
					"secret":      secret,
					"otpauth_uri": uri,
					"code":        code,
					"enabled":     false,
				}
				nextSecret = &secret
				nextEnabled = false
				step = nil
				revoke = account.MFAEnabled

			case "confirm":
				stored := ""
				if account.MFASecret != nil {
					stored = *account.MFASecret
				}
				proof := *req.Secret
				matchedStep, ok := identity.TOTPStep(proof, *req.Code, now)
				if !ok ||
					(account.MFALastStep != nil && matchedStep <= *account.MFALastStep) ||
					subtle.ConstantTimeCompare([]byte(stored), []byte(proof)) != 1 {
					return "", nil, nil, &codedAccountErr{status: http.StatusBadRequest, code: 1005, message: "验证码校验失败"}
				}
				action = "mfa_enable"
				out = map[string]any{"id": before.ID, "mfa_enabled": true}
				nextSecret = account.MFASecret
				nextEnabled = true
				step = &matchedStep
				revoke = !account.MFAEnabled

			case "disable":
				action = "mfa_disable"
				out = map[string]any{"id": before.ID, "mfa_enabled": false}
				nextSecret = nil
				nextEnabled = false
				step = nil
				revoke = account.MFAEnabled || account.MFASecret != nil
			}

			genChanged := !equalOptionalStr(nextSecret, account.MFASecret)
			var lastStepToWrite any
			if genChanged {
				lastStepToWrite = nil
			} else if step != nil {
				lastStepToWrite = *step
			} else if account.MFALastStep != nil {
				lastStepToWrite = *account.MFALastStep
			}
			genInc := uint8(0)
			if genChanged {
				genInc = 1
			}
			revInc := uint8(0)
			if revoke {
				revInc = 1
			}
			if err := identity.WriteAdminUserMFA(r.Context(), tx, before.ID, nextSecret, nextEnabled, lastStepToWrite, genInc, revInc); err != nil {
				return "", nil, nil, err
			}
			return action, out, nil, nil
		})
	if err != nil {
		return respondAccountError(r, err)
	}
	return httpx.OK(r, reply)
}

func respondAccountError(r *web.Request, err error) *web.Response {
	if errors.Is(err, identity.ErrCredentials) || errors.Is(err, identity.ErrPermission) {
		return respondAuthFailure(r, err)
	}
	var ce *codedAccountErr
	if errors.As(err, &ce) {
		return httpx.Error(r, ce.status, ce.code, ce.message)
	}
	switch {
	case errors.Is(err, identity.ErrAdminUserNotFound):
		return httpx.Error(r, http.StatusNotFound, 1004, err.Error())
	case errors.Is(err, identity.ErrAdminRoleInvalid):
		return httpx.Error(r, http.StatusBadRequest, 1005, err.Error())
	case errors.Is(err, identity.ErrAdminGrantExceeds):
		return httpx.Error(r, http.StatusForbidden, 1003, err.Error())
	case errors.Is(err, identity.ErrAdminUserConflict), errors.Is(err, identity.ErrLastCustomerAdmin):
		return httpx.Error(r, http.StatusConflict, 2009, err.Error())
	}
	if mysql.IsUniqueViolation(err) {
		return httpx.Error(r, http.StatusConflict, 2009, "编码已存在，请使用其他编码")
	}
	slog.Warn("后台账号操作未完成", "error", err)
	return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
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

func equalOptionalStr(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}
