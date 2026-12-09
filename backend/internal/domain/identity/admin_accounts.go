package identity

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

// 后台账号管理用例的业务错误，由接口层映射为 HTTP 状态与业务码；错误文本即对外提示文案。
var (
	// ErrAdminUserNotFound 表示目标管理员不存在或已软删除。
	ErrAdminUserNotFound = errors.New("记录不存在或已删除")
	// ErrAdminUserConflict 表示目标记录当前状态不允许此操作（如修改本人角色、角色已无权限）。
	ErrAdminUserConflict = errors.New("当前记录状态不允许此操作，请刷新后重试")
	// ErrAdminRoleInvalid 表示创建账号时所选角色不存在或没有任何权限。
	ErrAdminRoleInvalid = errors.New("角色不存在或没有任何权限")
	// ErrAdminGrantExceeds 表示操作者试图授予自己未拥有的权限。
	ErrAdminGrantExceeds = errors.New("不能授予自己未拥有的权限")
	// ErrLastCustomerAdmin 表示操作会导致系统不再保留有效的客户管理员账号。
	ErrLastCustomerAdmin = errors.New("必须保留至少一个有效的客户管理员账号")
)

// AdminUserEntity 是后台账号列表中的单个管理员视图，时间均为 UTC，可空列以 nil 表示。
type AdminUserEntity struct {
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

// ListAdminUsers 分页查询未删除管理员，按 ID 倒序；status 为空不过滤，keyword 非空时按用户名或显示名模糊匹配。
// 返回当前页列表（空页为非 nil 空切片）与满足条件的总数。
func ListAdminUsers(ctx context.Context, db *sql.DB, page paging.Page, keyword, status string) ([]AdminUserEntity, int64, error) {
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
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM admin_user u"+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	query := `SELECT u.id, u.username, u.display_name, u.role_id, r.code AS role_code, r.name AS role_name,
		u.phone, u.email, CAST(u.status AS CHAR) AS status, u.mfa_enabled, u.last_login_at, u.locked_until, u.failed_login_count
		FROM admin_user u LEFT JOIN role r ON r.id = u.role_id AND r.deleted_at IS NULL` +
		where + " ORDER BY u.id DESC LIMIT ? OFFSET ?"
	qArgs := append(slices.Clone(args), page.Size, page.Offset())
	rows, err := db.QueryContext(ctx, query, qArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]AdminUserEntity, 0)
	for rows.Next() {
		var item AdminUserEntity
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

// CreateAdminUserRequest 描述新建管理员所需的已校验入参；PasswordHash 为已计算的口令哈希。
type CreateAdminUserRequest struct {
	Username     string
	DisplayName  string
	PasswordHash string
	Phone        string
	RoleID       uint64
	ClientIP     string
	RequestID    string
}

// CreateAdminUser 在 READ COMMITTED 事务内按固定锁序锁定操作者与目标角色、插入 `admin_user`、
// 同步 `role_assignments` 并写入审计，成功返回新账号 ID。
// 错误：操作者失效或缺权限返回 ErrCredentials/ErrPermission，角色无效返回 ErrAdminRoleInvalid，
// 越权授予返回 ErrAdminGrantExceeds，用户名重复返回底层唯一键冲突错误。
func CreateAdminUser(ctx context.Context, db *sql.DB, original *AdminProfile, req CreateAdminUserRequest) (int64, error) {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	actor, err := LockManagementProfile(ctx, tx, original, rbac.PermAdminUserCreate)
	if err != nil {
		return 0, err
	}
	roleCode, err := AssignAdminRole(ctx, tx, actor, req.RoleID, true)
	if err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(
		ctx,
		`INSERT INTO admin_user (username, display_name, password_hash, phone, role_id, status)
		 VALUES (?, ?, ?, ?, ?, 'active')`,
		req.Username, req.DisplayName, req.PasswordHash, req.Phone, req.RoleID,
	)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if err := SyncRoleAssignments(ctx, tx, uint64(id), roleCode); err != nil {
		return 0, err
	}
	if err := audit.Append(ctx, tx, audit.Actor{
		ID:       actor.ID,
		Username: actor.Username,
		ClientIP: req.ClientIP,
	}, audit.Change{
		Module:    "admin_user",
		Action:    "create",
		TargetID:  uint64(id),
		RequestID: req.RequestID,
		Before:    nil,
		After: map[string]any{
			"username": req.Username,
			"role_id":  req.RoleID,
		},
	}); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

// AdminSnapshotEntity 是变更前加锁读取的管理员快照，同时作为审计 before_json；时间均为 UTC。
type AdminSnapshotEntity struct {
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

// AdminUserMutation 在事务内对已锁定的目标账号执行具体变更，返回审计动作、响应体与审计 after 快照。
type AdminUserMutation func(tx *sql.Tx, actor *AdminProfile, before *AdminSnapshotEntity) (action string, reply any, after any, err error)

// MutateAdminUser 在 READ COMMITTED 事务内依次锁定操作者（LockManagementProfile 固定锁序）与目标账号，
// 执行 fn 后以 `admin_user` 模块写入审计并提交，返回 fn 给出的响应体。
// 目标不存在返回 ErrAdminUserNotFound；fn 返回错误时整体回滚。
func MutateAdminUser(
	ctx context.Context,
	db *sql.DB,
	original *AdminProfile,
	targetID uint64,
	perm rbac.Permission,
	ip, reqID string,
	fn AdminUserMutation,
) (any, error) {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	actor, err := LockManagementProfile(ctx, tx, original, perm)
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

func lockAdminSnapshot(ctx context.Context, tx *sql.Tx, id uint64) (*AdminSnapshotEntity, error) {
	var snap AdminSnapshotEntity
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
		return nil, ErrAdminUserNotFound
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

// AssignAdminRole 以 FOR UPDATE 锁定目标角色并返回其编码，同时校验该角色权限非空且不超出操作者权限。
// 角色无权限时：创建场景返回 ErrAdminRoleInvalid，更新场景返回 ErrAdminUserConflict；越权返回 ErrAdminGrantExceeds。
func AssignAdminRole(ctx context.Context, tx *sql.Tx, actor *AdminProfile, roleID uint64, isCreate bool) (string, error) {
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
			return "", ErrAdminRoleInvalid
		}
		return "", ErrAdminUserConflict
	}
	for _, code := range perms {
		if !actor.Permits(code) {
			return "", ErrAdminGrantExceeds
		}
	}
	return roleCode, nil
}

// ProtectLastCustomerAdmin 在目标为有效客户管理员时，以 FOR UPDATE 锁定其角色并确认仍有其他有效客户管理员；
// 否则返回 ErrLastCustomerAdmin。目标无角色或非 active 时直接放行。
func ProtectLastCustomerAdmin(ctx context.Context, tx *sql.Tx, target *AdminSnapshotEntity) error {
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
		return ErrLastCustomerAdmin
	}
	return err
}

// UpdateAdminUserRequest 描述账号资料更新；nil 字段保持原值（SQL COALESCE），RevokeInc 为 1 时推进 auth_version 使会话失效。
type UpdateAdminUserRequest struct {
	DisplayName *string
	Phone       *string
	Email       *string
	RoleID      *uint64
	Status      *string
	RevokeInc   uint8
}

// UpdateAdminUser 在调用方事务内按 COALESCE 语义更新管理员资料、角色与状态。
func UpdateAdminUser(ctx context.Context, tx *sql.Tx, id uint64, req UpdateAdminUserRequest) error {
	_, err := tx.ExecContext(
		ctx,
		`UPDATE admin_user SET display_name = COALESCE(?, display_name), phone = COALESCE(?, phone),
		 email = COALESCE(?, email), role_id = COALESCE(?, role_id), status = COALESCE(?, status),
		 auth_version = auth_version + ? WHERE id = ?`,
		req.DisplayName, req.Phone, req.Email, req.RoleID, req.Status, req.RevokeInc, id,
	)
	return err
}

// SoftDeleteAdminUser 在调用方事务内软删除管理员（记录删除人、置为 disabled 并推进 auth_version）。
func SoftDeleteAdminUser(ctx context.Context, tx *sql.Tx, id, deletedBy uint64) error {
	_, err := tx.ExecContext(
		ctx,
		`UPDATE admin_user SET deleted_at = UTC_TIMESTAMP(3), deleted_by = ?, status = 'disabled',
		 auth_version = auth_version + 1 WHERE id = ?`,
		deletedBy, id,
	)
	return err
}

// UnlockAdminUser 在调用方事务内解锁管理员并清零失败次数；authInc 为 1 时推进 auth_version。
func UnlockAdminUser(ctx context.Context, tx *sql.Tx, id uint64, authInc uint8) error {
	_, err := tx.ExecContext(
		ctx,
		`UPDATE admin_user SET status = 'active', locked_until = NULL, failed_login_count = 0,
		 auth_version = auth_version + ? WHERE id = ?`,
		authInc, id,
	)
	return err
}

// ResetAdminUserPassword 在调用方事务内写入新口令哈希、解除锁定（locked 转 active）并推进 auth_version。
func ResetAdminUserPassword(ctx context.Context, tx *sql.Tx, id uint64, passwordHash string) error {
	_, err := tx.ExecContext(
		ctx,
		`UPDATE admin_user SET password_hash = ?, locked_until = NULL, failed_login_count = 0,
		 status = IF(status = 'locked', 'active', status), auth_version = auth_version + 1 WHERE id = ?`,
		passwordHash, id,
	)
	return err
}

// WriteAdminUserMFA 在调用方事务内覆盖管理员 MFA 状态；lastStep 为 nil 时写入 NULL，
// genInc/revInc 分别推进 mfa_secret_version 与 auth_version（取值 0 或 1）。
func WriteAdminUserMFA(ctx context.Context, tx *sql.Tx, id uint64, secret *string, enabled bool, lastStep any, genInc, revInc uint8) error {
	_, err := tx.ExecContext(
		ctx,
		`UPDATE admin_user SET mfa_secret = ?, mfa_enabled = ?, mfa_last_step = ?,
		 mfa_secret_version = mfa_secret_version + ?, auth_version = auth_version + ? WHERE id = ?`,
		secret, enabled, lastStep, genInc, revInc, id,
	)
	return err
}

// RunAdminSettingsTx 在 REPEATABLE READ 事务内锁定当前管理员账号，确认其仍为 active 且认证版本未变
// （否则返回 ErrCredentials），再执行 fn 并提交；fn 返回错误时整体回滚。
func RunAdminSettingsTx(ctx context.Context, db *sql.DB, profile *AdminProfile, fn func(tx *sql.Tx, account *AdminAccount) error) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	account, err := LockAdminAccount(ctx, tx, profile.ID)
	if err != nil {
		return err
	}
	if account.Status != "active" || account.AuthVersion != profile.AuthVersion {
		return ErrCredentials
	}
	if err := fn(tx, account); err != nil {
		return err
	}
	return tx.Commit()
}

// RoleUsageEntity 是数据库中未删除角色的主键与绑定的未删除管理员人数。
type RoleUsageEntity struct {
	ID        uint64
	UserCount int64
}

// LoadRoleUsage 读取全部未删除角色的主键及绑定人数，按角色编码索引。
func LoadRoleUsage(ctx context.Context, db *sql.DB) (map[string]RoleUsageEntity, error) {
	usage := make(map[string]RoleUsageEntity)
	rows, err := db.QueryContext(
		ctx,
		`SELECT r.id, r.code,
		 (SELECT COUNT(*) FROM admin_user a WHERE a.role_id = r.id AND a.deleted_at IS NULL) AS user_count
		 FROM role r WHERE r.deleted_at IS NULL ORDER BY r.id`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var id uint64
		var code string
		var cnt int64
		if err := rows.Scan(&id, &code, &cnt); err != nil {
			return nil, err
		}
		usage[code] = RoleUsageEntity{ID: id, UserCount: cnt}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return usage, nil
}
