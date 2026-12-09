package adminapi

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.laravel.com/web"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

const adminAccountConflictMsg = "当前记录状态不允许此操作，请刷新后重试"

type codedAccountErr struct {
	status  int
	code    int
	message string
}

func (e *codedAccountErr) Error() string { return e.message }

type adminUserItem struct {
	ID               uint64     `json:"id"`
	Username         string     `json:"username"`
	DisplayName      *string    `json:"display_name"`
	RoleID           *uint64    `json:"role_id"`
	RoleCode         *string    `json:"role_code"`
	RoleName         *string    `json:"role_name"`
	Phone            *string    `json:"phone"`
	Email            *string    `json:"email"`
	Status           string     `json:"status"`
	MFAEnabled       bool       `json:"mfa_enabled"`
	LastLoginAt      *time.Time `json:"last_login_at"`
	LockedUntil      *time.Time `json:"locked_until"`
	FailedLoginCount uint32     `json:"failed_login_count"`
}

func (s *Service) handleAdminUsersList(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermAdminUserRead); err != nil {
		return respondAuthFailure(r, err)
	}
	rawQuery := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(rawQuery, 20, 1_000_000)
	if err != nil {
		return respondBadRequest(r, err.Error())
	}
	kw, _ := paging.QueryFirst(rawQuery, "keyword")
	keyword := strings.TrimSpace(kw)
	status, _ := paging.QueryFirst(rawQuery, "status")
	if utf8.RuneCountInString(keyword) > 128 || (status != "" && status != "active" && status != "disabled" && status != "locked") {
		return respondBadRequest(r, "关键词过长或状态无效")
	}

	items, total, err := s.listAdminUsers(r.Context(), page, keyword, status)
	if err != nil {
		return respondAccountError(r, err)
	}
	return respondOK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) listAdminUsers(ctx context.Context, page paging.Page, keyword, status string) ([]adminUserItem, int64, error) {
	where := " WHERE u.deleted_at IS NULL"
	var args []any
	if status != "" {
		where += " AND u.status = ?"
		args = append(args, status)
	}
	if keyword != "" {
		pat := paging.LikePattern(keyword)
		where += " AND (u.username LIKE ? ESCAPE '!' OR u.display_name LIKE ? ESCAPE '!')"
		args = append(args, pat, pat)
	}

	var total int64
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM admin_user u"+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	query := `SELECT u.id, u.username, u.display_name, u.role_id, r.code AS role_code, r.name AS role_name,
		u.phone, u.email, CAST(u.status AS CHAR) AS status, u.mfa_enabled, u.last_login_at, u.locked_until, u.failed_login_count
		FROM admin_user u LEFT JOIN role r ON r.id = u.role_id AND r.deleted_at IS NULL` +
		where + " ORDER BY u.id DESC LIMIT ? OFFSET ?"
	qArgs := append(slices.Clone(args), page.Size, page.Offset())
	rows, err := s.db.QueryContext(ctx, query, qArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]adminUserItem, 0)
	for rows.Next() {
		var item adminUserItem
		var disp, rCode, rName, phone, email sql.NullString
		var roleID sql.NullInt64
		var lastLogin, lockedUntil sql.NullTime
		if err := rows.Scan(
			&item.ID, &item.Username, &disp, &roleID, &rCode, &rName,
			&phone, &email, &item.Status, &item.MFAEnabled, &lastLogin, &lockedUntil, &item.FailedLoginCount,
		); err != nil {
			return nil, 0, err
		}
		if disp.Valid {
			v := disp.String
			item.DisplayName = &v
		}
		if roleID.Valid {
			v := uint64(roleID.Int64)
			item.RoleID = &v
		}
		if rCode.Valid {
			v := rCode.String
			item.RoleCode = &v
		}
		if rName.Valid {
			v := rName.String
			item.RoleName = &v
		}
		if phone.Valid {
			v := phone.String
			item.Phone = &v
		}
		if email.Valid {
			v := email.String
			item.Email = &v
		}
		if lastLogin.Valid {
			t := lastLogin.Time.UTC()
			item.LastLoginAt = &t
		}
		if lockedUntil.Valid {
			t := lockedUntil.Time.UTC()
			item.LockedUntil = &t
		}
		items = append(items, item)
	}
	return items, total, rows.Err()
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
		return respondBadRequest(r, errMsg)
	}
	if !validAdminUsername(req.Username) ||
		!validAdminPassword(req.Password) ||
		utf8.RuneCountInString(req.DisplayName) > 64 ||
		len(req.Phone) > 32 ||
		req.RoleID == 0 {
		return respondBadRequest(r, "用户名须为 3–64 位英文/数字，密码须为 12–72 字节，并选择有效角色")
	}

	hash, err := s.passwords.Hash(r.Context(), req.Password)
	if err != nil {
		return respondAccountError(r, err)
	}

	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return respondAccountError(r, err)
	}
	defer func() { _ = tx.Rollback() }()

	actor, err := identity.LockManagementProfile(r.Context(), tx, profile, rbac.PermAdminUserCreate)
	if err != nil {
		return respondAccountError(r, err)
	}
	roleCode, err := assignRoleToActor(r.Context(), tx, actor, req.RoleID, true)
	if err != nil {
		return respondAccountError(r, err)
	}
	res, err := tx.ExecContext(
		r.Context(),
		`INSERT INTO admin_user (username, display_name, password_hash, phone, role_id, status)
		 VALUES (?, ?, ?, ?, ?, 'active')`,
		req.Username, req.DisplayName, hash, req.Phone, req.RoleID,
	)
	if err != nil {
		return respondAccountError(r, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return respondAccountError(r, err)
	}
	if err := identity.SyncRoleAssignments(r.Context(), tx, uint64(id), roleCode); err != nil {
		return respondAccountError(r, err)
	}
	if err := audit.Append(r.Context(), tx, audit.Actor{
		ID:       actor.ID,
		Username: actor.Username,
		ClientIP: s.clientIP(r),
	}, audit.Change{
		Module:    "admin_user",
		Action:    "create",
		TargetID:  uint64(id),
		RequestID: requestID(r),
		Before:    nil,
		After: map[string]any{
			"username": req.Username,
			"role_id":  req.RoleID,
		},
	}); err != nil {
		return respondAccountError(r, err)
	}
	if err := tx.Commit(); err != nil {
		return respondAccountError(r, err)
	}
	return respondOK(r, map[string]int64{"id": id})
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
	targetID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "ID 必须为正整数")
	}
	req, errMsg := decodeStrictJSON[updateAdminUserRequest](r, true)
	if errMsg != "" {
		return respondBadRequest(r, errMsg)
	}
	if req.DisplayName != nil && utf8.RuneCountInString(*req.DisplayName) > 128 {
		return respondBadRequest(r, "显示名称过长")
	}
	if req.Phone != nil && len(*req.Phone) > 32 {
		return respondBadRequest(r, "手机号过长")
	}
	if req.Email != nil && (len(*req.Email) > 128 || (*req.Email != "" && !strings.Contains(*req.Email, "@"))) {
		return respondBadRequest(r, "邮箱格式无效")
	}
	if req.Status != nil && *req.Status != "active" && *req.Status != "disabled" {
		return respondBadRequest(r, "账号状态无效")
	}
	if req.DisplayName == nil && req.Phone == nil && req.Email == nil && req.RoleID == nil && req.Status == nil {
		return respondBadRequest(r, "没有可更新的字段")
	}

	reply, err := s.applyAdminUserMutation(r.Context(), profile, targetID, rbac.PermAdminUserUpdate, s.clientIP(r), requestID(r),
		func(tx *sql.Tx, actor *identity.AdminProfile, before *adminSnapshot) (string, any, any, error) {
			var newRoleID *uint64
			if req.RoleID != nil && (before.RoleID == nil || *req.RoleID != *before.RoleID) {
				val := *req.RoleID
				newRoleID = &val
			}
			disables := req.Status != nil && *req.Status == "disabled"
			if before.ID == actor.ID && (disables || newRoleID != nil) {
				return "", nil, nil, &codedAccountErr{status: http.StatusConflict, code: 2009, message: adminAccountConflictMsg}
			}
			var newRoleCode string
			if newRoleID != nil {
				code, err := assignRoleToActor(r.Context(), tx, actor, *newRoleID, false)
				if err != nil {
					return "", nil, nil, err
				}
				newRoleCode = code
			}
			if disables || newRoleID != nil {
				if err := protectLastAdmin(r.Context(), tx, before); err != nil {
					return "", nil, nil, err
				}
			}
			revoke := newRoleID != nil || (req.Status != nil && *req.Status != before.Status)
			revokeInc := uint8(0)
			if revoke {
				revokeInc = 1
			}
			if _, err := tx.ExecContext(
				r.Context(),
				`UPDATE admin_user SET display_name = COALESCE(?, display_name), phone = COALESCE(?, phone),
				 email = COALESCE(?, email), role_id = COALESCE(?, role_id), status = COALESCE(?, status),
				 auth_version = auth_version + ? WHERE id = ?`,
				req.DisplayName, req.Phone, req.Email, newRoleID, req.Status, revokeInc, before.ID,
			); err != nil {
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
	return respondOK(r, reply)
}

func (s *Service) handleAdminUserDelete(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermAdminUserDelete)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	targetID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "ID 必须为正整数")
	}
	if targetID == profile.ID {
		return respondWithCode(r, http.StatusConflict, 2009, "不能删除当前登录账号")
	}

	reply, err := s.applyAdminUserMutation(r.Context(), profile, targetID, rbac.PermAdminUserDelete, s.clientIP(r), requestID(r),
		func(tx *sql.Tx, actor *identity.AdminProfile, before *adminSnapshot) (string, any, any, error) {
			if err := protectLastAdmin(r.Context(), tx, before); err != nil {
				return "", nil, nil, err
			}
			if _, err := tx.ExecContext(
				r.Context(),
				`UPDATE admin_user SET deleted_at = UTC_TIMESTAMP(3), deleted_by = ?, status = 'disabled',
				 auth_version = auth_version + 1 WHERE id = ?`,
				actor.ID, before.ID,
			); err != nil {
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
	return respondOK(r, reply)
}

func (s *Service) handleAdminUserUnlock(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermAdminUserUpdate)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	targetID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "ID 必须为正整数")
	}

	reply, err := s.applyAdminUserMutation(r.Context(), profile, targetID, rbac.PermAdminUserUpdate, s.clientIP(r), requestID(r),
		func(tx *sql.Tx, _ *identity.AdminProfile, before *adminSnapshot) (string, any, any, error) {
			inc := uint8(0)
			if before.Status != "active" {
				inc = 1
			}
			if _, err := tx.ExecContext(
				r.Context(),
				`UPDATE admin_user SET status = 'active', locked_until = NULL, failed_login_count = 0,
				 auth_version = auth_version + ? WHERE id = ?`,
				inc, before.ID,
			); err != nil {
				return "", nil, nil, err
			}
			return "unlock", map[string]any{"id": before.ID, "unlocked": true}, nil, nil
		})
	if err != nil {
		return respondAccountError(r, err)
	}
	return respondOK(r, reply)
}

type resetPasswordRequest struct {
	NewPassword string `json:"new_password"`
}

func (s *Service) handleAdminUserResetPassword(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermAdminUserResetPassword)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	targetID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "ID 必须为正整数")
	}
	req, errMsg := decodeStrictJSON[resetPasswordRequest](r, true)
	if errMsg != "" {
		return respondBadRequest(r, errMsg)
	}
	if !validAdminPassword(req.NewPassword) {
		return respondBadRequest(r, "新密码须为 12–72 字节")
	}
	hashed, err := s.passwords.Hash(r.Context(), req.NewPassword)
	if err != nil {
		return respondAccountError(r, err)
	}

	reply, err := s.applyAdminUserMutation(r.Context(), profile, targetID, rbac.PermAdminUserResetPassword, s.clientIP(r), requestID(r),
		func(tx *sql.Tx, _ *identity.AdminProfile, before *adminSnapshot) (string, any, any, error) {
			if _, err := tx.ExecContext(
				r.Context(),
				`UPDATE admin_user SET password_hash = ?, locked_until = NULL, failed_login_count = 0,
				 status = IF(status = 'locked', 'active', status), auth_version = auth_version + 1 WHERE id = ?`,
				hashed, before.ID,
			); err != nil {
				return "", nil, nil, err
			}
			return "reset_password", map[string]any{"id": before.ID, "sessions_revoked": true}, nil, nil
		})
	if err != nil {
		return respondAccountError(r, err)
	}
	return respondOK(r, reply)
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
	targetID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "ID 必须为正整数")
	}
	req, errMsg := decodeStrictJSON[adminMFARequest](r, true)
	if errMsg != "" {
		return respondBadRequest(r, errMsg)
	}
	if targetID == profile.ID {
		return respondWithCode(r, http.StatusConflict, 2009, "请使用本人账号的安全设置修改双因素认证")
	}
	if req.Action == nil {
		return respondBadRequest(r, "请指定 enrol、confirm 或 disable")
	}
	switch *req.Action {
	case "enrol", "disable":
	case "confirm":
		if req.Secret == nil || *req.Secret == "" || req.Code == nil || *req.Code == "" {
			return respondBadRequest(r, "请提供密钥和验证码")
		}
	default:
		return respondBadRequest(r, "请指定 enrol、confirm 或 disable")
	}

	reply, err := s.applyAdminUserMutation(r.Context(), profile, targetID, rbac.PermAdminUserUpdate, s.clientIP(r), requestID(r),
		func(tx *sql.Tx, _ *identity.AdminProfile, before *adminSnapshot) (string, any, any, error) {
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
			if _, err := tx.ExecContext(
				r.Context(),
				`UPDATE admin_user SET mfa_secret = ?, mfa_enabled = ?, mfa_last_step = ?,
				 mfa_secret_version = mfa_secret_version + ?, auth_version = auth_version + ? WHERE id = ?`,
				nextSecret, nextEnabled, lastStepToWrite, genInc, revInc, before.ID,
			); err != nil {
				return "", nil, nil, err
			}
			return action, out, nil, nil
		})
	if err != nil {
		return respondAccountError(r, err)
	}
	return respondOK(r, reply)
}

func (s *Service) applyAdminUserMutation(
	ctx context.Context,
	original *identity.AdminProfile,
	targetID uint64,
	perm rbac.Permission,
	ip, reqID string,
	fn func(tx *sql.Tx, actor *identity.AdminProfile, before *adminSnapshot) (action string, reply any, after any, err error),
) (any, error) {
	tx, err := mysql.BeginReadCommitted(ctx, s.db)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	actor, err := identity.LockManagementProfile(ctx, tx, original, perm)
	if err != nil {
		return nil, err
	}
	before, err := lockAdminSnapshot(ctx, tx, targetID)
	if err != nil {
		return nil, err
	}
	action, reply, after, err := fn(tx, actor, before)
	if err != nil {
		return nil, err
	}
	if err := audit.Append(ctx, tx, audit.Actor{
		ID:       actor.ID,
		Username: actor.Username,
		ClientIP: ip,
	}, audit.Change{
		Module:    "admin_user",
		Action:    action,
		TargetID:  targetID,
		RequestID: reqID,
		Before:    before,
		After:     after,
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return reply, nil
}

type adminSnapshot struct {
	ID               uint64     `json:"id"`
	Username         string     `json:"username"`
	DisplayName      *string    `json:"display_name"`
	RoleID           *uint64    `json:"role_id"`
	Phone            *string    `json:"phone"`
	Email            *string    `json:"email"`
	Status           string     `json:"status"`
	MFAEnabled       bool       `json:"mfa_enabled"`
	LastLoginAt      *time.Time `json:"last_login_at"`
	LockedUntil      *time.Time `json:"locked_until"`
	FailedLoginCount uint32     `json:"failed_login_count"`
	AuthVersion      uint64     `json:"auth_version"`
	DeletedAt        *time.Time `json:"deleted_at"`
	DeletedBy        *uint64    `json:"deleted_by"`
}

func lockAdminSnapshot(ctx context.Context, tx *sql.Tx, id uint64) (*adminSnapshot, error) {
	var snap adminSnapshot
	var disp, phone, email sql.NullString
	var roleID, deletedBy sql.NullInt64
	var lastLogin, lockedUntil, deletedAt sql.NullTime
	err := tx.QueryRowContext(
		ctx,
		`SELECT id, username, display_name, role_id, phone, email, CAST(status AS CHAR) AS status, mfa_enabled,
		 last_login_at, locked_until, failed_login_count, auth_version, deleted_at, deleted_by
		 FROM admin_user WHERE id = ? AND deleted_at IS NULL FOR UPDATE`,
		id,
	).Scan(
		&snap.ID, &snap.Username, &disp, &roleID, &phone, &email, &snap.Status, &snap.MFAEnabled,
		&lastLogin, &lockedUntil, &snap.FailedLoginCount, &snap.AuthVersion, &deletedAt, &deletedBy,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &codedAccountErr{status: http.StatusNotFound, code: 1004, message: "记录不存在或已删除"}
	}
	if err != nil {
		return nil, err
	}
	if disp.Valid {
		v := disp.String
		snap.DisplayName = &v
	}
	if roleID.Valid {
		v := uint64(roleID.Int64)
		snap.RoleID = &v
	}
	if phone.Valid {
		v := phone.String
		snap.Phone = &v
	}
	if email.Valid {
		v := email.String
		snap.Email = &v
	}
	if lastLogin.Valid {
		t := lastLogin.Time.UTC()
		snap.LastLoginAt = &t
	}
	if lockedUntil.Valid {
		t := lockedUntil.Time.UTC()
		snap.LockedUntil = &t
	}
	if deletedAt.Valid {
		t := deletedAt.Time.UTC()
		snap.DeletedAt = &t
	}
	if deletedBy.Valid {
		v := uint64(deletedBy.Int64)
		snap.DeletedBy = &v
	}
	return &snap, nil
}

func assignRoleToActor(ctx context.Context, tx *sql.Tx, actor *identity.AdminProfile, roleID uint64, isCreate bool) (string, error) {
	var roleCode string
	err := tx.QueryRowContext(ctx, "SELECT code FROM role WHERE id = ? AND deleted_at IS NULL FOR UPDATE", roleID).Scan(&roleCode)
	if errors.Is(err, sql.ErrNoRows) {
		roleCode = ""
	} else if err != nil {
		return "", err
	}

	var perms []string
	if staticRole, ok := rbac.ParseRole(roleCode); ok {
		perms = rbac.PermissionCodes(staticRole)
	}
	if len(perms) == 0 {
		if isCreate {
			return "", &codedAccountErr{status: http.StatusBadRequest, code: 1005, message: "角色不存在或没有任何权限"}
		}
		return "", &codedAccountErr{status: http.StatusConflict, code: 2009, message: adminAccountConflictMsg}
	}
	for _, code := range perms {
		if !actor.Permits(code) {
			return "", &codedAccountErr{status: http.StatusForbidden, code: 1003, message: "不能授予自己未拥有的权限"}
		}
	}
	return roleCode, nil
}

func protectLastAdmin(ctx context.Context, tx *sql.Tx, target *adminSnapshot) error {
	if target.RoleID == nil || target.Status != "active" {
		return nil
	}
	var roleCode string
	err := tx.QueryRowContext(ctx, "SELECT code FROM role WHERE id = ? AND deleted_at IS NULL FOR UPDATE", *target.RoleID).Scan(&roleCode)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if roleCode != string(rbac.CustomerAdmin) {
		return nil
	}
	var remaining uint64
	err = tx.QueryRowContext(
		ctx,
		`SELECT id FROM admin_user WHERE role_id = ? AND deleted_at IS NULL AND status = 'active'
		 AND id <> ? LIMIT 1 FOR UPDATE`,
		*target.RoleID, target.ID,
	).Scan(&remaining)
	if errors.Is(err, sql.ErrNoRows) {
		return &codedAccountErr{status: http.StatusConflict, code: 2009, message: "必须保留至少一个有效的客户管理员账号"}
	}
	return err
}

func respondAccountError(r *web.Request, err error) *web.Response {
	if errors.Is(err, identity.ErrCredentials) || errors.Is(err, identity.ErrPermission) {
		return respondAuthFailure(r, err)
	}
	var ce *codedAccountErr
	if errors.As(err, &ce) {
		return respondWithCode(r, ce.status, ce.code, ce.message)
	}
	if mysql.IsUniqueViolation(err) {
		return respondWithCode(r, http.StatusConflict, 2009, "编码已存在，请使用其他编码")
	}
	slog.Warn("后台账号操作未完成", "error", err)
	return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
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
