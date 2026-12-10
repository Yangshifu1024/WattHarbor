package identity

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/kit/dbtime"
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
	// ErrAdminTargetExceeds 表示目标账号超出操作者的账号管理权限。
	ErrAdminTargetExceeds = errors.New("无权操作该管理员账号")
	// ErrLastCustomerAdmin 表示操作会导致系统不再保留有效的客户管理员账号。
	ErrLastCustomerAdmin = errors.New("必须保留至少一个有效的客户管理员账号")
)

// AdminUserEntity 是后台账号列表中的单个管理员视图，时间均为 UTC，可空列以 nil 表示。
type AdminUserEntity struct {
	ID               uint64     `json:"id" db:"id"`
	Username         string     `json:"username" db:"username"`
	DisplayName      *string    `json:"display_name" db:"display_name"`
	RoleID           *uint64    `json:"role_id" db:"role_id"`
	RoleCode         *string    `json:"role_code" db:"role_code"`
	RoleName         *string    `json:"role_name" db:"role_name"`
	Phone            *string    `json:"phone" db:"phone"`
	Email            *string    `json:"email" db:"email"`
	Status           string     `json:"status" db:"status"`
	MFAEnabled       bool       `json:"mfa_enabled" db:"mfa_enabled"`
	LastLoginAt      *time.Time `json:"last_login_at" db:"last_login_at"`
	LockedUntil      *time.Time `json:"locked_until" db:"locked_until"`
	FailedLoginCount uint32     `json:"failed_login_count" db:"failed_login_count"`
}

// TableName 指定 AdminUserEntity 对应的数据库表名。
func (AdminUserEntity) TableName() string { return "admin_user" }

// ListAdminUsers 分页查询未删除管理员，按 ID 倒序；status 为空不过滤，keyword 非空时按用户名或显示名模糊匹配。
// 返回当前页列表（空页为非 nil 空切片）与满足条件的总数。
func ListAdminUsers(ctx context.Context, sqlDB *sql.DB, page paging.Page, keyword, status string) ([]AdminUserEntity, int64, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	base := db.Table("admin_user as u").
		WhereNull("u.deleted_at").
		When(status != "", func(q *db.Query) *db.Query {
			return q.WhereEq("u.status", status)
		}).
		When(keyword != "", func(q *db.Query) *db.Query {
			pat := paging.LikePattern(keyword)
			return q.WhereRaw("(u.username LIKE ? ESCAPE '!' OR u.display_name LIKE ? ESCAPE '!')", pat, pat)
		})

	totalInt, err := base.Count(ctx)
	if err != nil {
		return nil, 0, err
	}

	items, err := base.
		LeftJoinOn("role as r", func(q *db.Query) *db.Query {
			return q.WhereColumn("r.id", "=", "u.role_id").WhereNull("r.deleted_at")
		}).
		SelectRaw(`u.id, u.username, u.display_name, u.role_id, r.code AS role_code, r.name AS role_name,
		 u.phone, u.email, CAST(u.status AS CHAR) AS status, u.mfa_enabled, u.last_login_at, u.locked_until, u.failed_login_count`).
		OrderByDesc("u.id").
		Limit(int(page.Size)).
		Offset(int(page.Offset())).
		Get[AdminUserEntity](ctx)
	if err != nil {
		return nil, 0, err
	}
	if items == nil {
		items = make([]AdminUserEntity, 0)
	}
	for i := range items {
		if items[i].LastLoginAt != nil {
			t := items[i].LastLoginAt.UTC()
			items[i].LastLoginAt = &t
		}
		if items[i].LockedUntil != nil {
			t := items[i].LockedUntil.UTC()
			items[i].LockedUntil = &t
		}
	}
	return items, int64(totalInt), nil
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
func CreateAdminUser(ctx context.Context, sqlDB *sql.DB, original *AdminProfile, req CreateAdminUserRequest) (int64, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return 0, err
		}
	}
	return db.TransactionValue(mysql.ReadCommitted(ctx), func(txCtx context.Context) (int64, error) {
		actor, err := LockManagementProfileCtx(txCtx, original, rbac.PermAdminUserCreate)
		if err != nil {
			return 0, err
		}
		roleCode, err := AssignAdminRoleCtx(txCtx, actor, req.RoleID, true)
		if err != nil {
			return 0, err
		}
		id, err := db.Table("admin_user").InsertGetID(txCtx, db.Values{
			"username":      req.Username,
			"display_name":  req.DisplayName,
			"password_hash": req.PasswordHash,
			"phone":         req.Phone,
			"role_id":       req.RoleID,
			"status":        "active",
		})
		if err != nil {
			return 0, err
		}
		if err := SyncRoleAssignmentsCtx(txCtx, uint64(id), roleCode); err != nil {
			return 0, err
		}
		if err := audit.AppendCtx(txCtx, audit.Actor{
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
		return id, nil
	})
}

// AdminSnapshotEntity 是变更前加锁读取的管理员快照，同时作为审计 before_json；时间均为 UTC。
type AdminSnapshotEntity struct {
	ID               uint64     `json:"id" db:"id"`
	Username         string     `json:"username" db:"username"`
	DisplayName      *string    `json:"display_name" db:"display_name"`
	RoleID           *uint64    `json:"role_id" db:"role_id"`
	Phone            *string    `json:"phone" db:"phone"`
	Email            *string    `json:"email" db:"email"`
	Status           string     `json:"status" db:"status"`
	MFAEnabled       bool       `json:"mfa_enabled" db:"mfa_enabled"`
	LastLoginAt      *time.Time `json:"last_login_at" db:"last_login_at"`
	LockedUntil      *time.Time `json:"locked_until" db:"locked_until"`
	FailedLoginCount uint32     `json:"failed_login_count" db:"failed_login_count"`
	AuthVersion      uint64     `json:"auth_version" db:"auth_version"`
	DeletedAt        *time.Time `json:"deleted_at" db:"deleted_at"`
	DeletedBy        *uint64    `json:"deleted_by" db:"deleted_by"`
}

// TableName 指定 AdminSnapshotEntity 对应的数据库表名。
func (AdminSnapshotEntity) TableName() string { return "admin_user" }

// AdminUserMutationCtx 在 Laravel 事务上下文内对已锁定的目标账号执行具体变更，返回审计动作、响应体与审计 after 快照。
type AdminUserMutationCtx func(ctx context.Context, actor *AdminProfile, before *AdminSnapshotEntity) (action string, reply any, after any, err error)

// MutateAdminUserCtx 在 Laravel READ COMMITTED 事务内依次锁定操作者（LockManagementProfileCtx 固定锁序）与目标账号，
// 执行 fn 后以 `admin_user` 模块写入审计并提交，返回 fn 给出的响应体。
// 目标不存在返回 ErrAdminUserNotFound；fn 返回错误时整体回滚。
func MutateAdminUserCtx(
	ctx context.Context,
	original *AdminProfile,
	targetID uint64,
	perm rbac.Permission,
	ip, reqID string,
	fn AdminUserMutationCtx,
) (any, error) {
	return db.TransactionValue(mysql.ReadCommitted(ctx), func(txCtx context.Context) (any, error) {
		actor, err := LockManagementProfileCtx(txCtx, original, perm)
		if err != nil {
			return nil, err
		}
		before, err := lockAdminSnapshotCtx(txCtx, targetID)
		if err != nil {
			return nil, err
		}
		if err := authorizeAdminTargetCtx(txCtx, actor, before); err != nil {
			return nil, err
		}
		action, reply, after, err := fn(txCtx, actor, before)
		if err != nil {
			return nil, err
		}
		if err := audit.AppendCtx(txCtx, audit.Actor{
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
		return reply, nil
	})
}

// authorizeAdminTargetCtx 在目标账号已锁定后检查其当前角色。客户管理员可修复角色缺失的账号。
func authorizeAdminTargetCtx(ctx context.Context, actor *AdminProfile, target *AdminSnapshotEntity) error {
	if actor.Role == string(rbac.CustomerAdmin) {
		return nil
	}
	if target.RoleID == nil {
		return ErrAdminTargetExceeds
	}
	code, err := db.Table("role").WhereEq("id", *target.RoleID).WhereNull("deleted_at").SharedLock().Value[string](ctx, "code")
	if db.IsNotFound(err) {
		return ErrAdminTargetExceeds
	}
	if err != nil {
		return err
	}
	if code == string(rbac.CustomerAdmin) {
		return ErrAdminTargetExceeds
	}
	if _, err := validateAssignedRole(actor, code, false); err != nil {
		return ErrAdminTargetExceeds
	}
	return nil
}

func lockAdminSnapshotCtx(ctx context.Context, id uint64) (*AdminSnapshotEntity, error) {
	snap, err := db.Table("admin_user").
		SelectRaw(`id, username, display_name, role_id, phone, email, CAST(status AS CHAR) AS status, mfa_enabled,
		 last_login_at, locked_until, failed_login_count, auth_version, deleted_at, deleted_by`).
		WhereEq("id", id).
		WhereNull("deleted_at").
		LockForUpdate().
		First[AdminSnapshotEntity](ctx)
	if db.IsNotFound(err) {
		return nil, ErrAdminUserNotFound
	}
	if err != nil {
		return nil, err
	}
	if snap.LastLoginAt != nil {
		t := snap.LastLoginAt.UTC()
		snap.LastLoginAt = &t
	}
	if snap.LockedUntil != nil {
		t := snap.LockedUntil.UTC()
		snap.LockedUntil = &t
	}
	if snap.DeletedAt != nil {
		t := snap.DeletedAt.UTC()
		snap.DeletedAt = &t
	}
	return &snap, nil
}

// AssignAdminRoleCtx 在 Laravel 事务上下文中以 FOR UPDATE 锁定目标角色并校验权限边界。
// 角色无权限时：创建场景返回 ErrAdminRoleInvalid，更新场景返回 ErrAdminUserConflict；越权返回 ErrAdminGrantExceeds。
func AssignAdminRoleCtx(ctx context.Context, actor *AdminProfile, roleID uint64, isCreate bool) (string, error) {
	roleCode, err := db.Table("role").
		WhereEq("id", roleID).
		WhereNull("deleted_at").
		LockForUpdate().
		Value[string](ctx, "code")
	if db.IsNotFound(err) {
		roleCode = ""
	} else if err != nil {
		return "", err
	}
	return validateAssignedRole(actor, roleCode, isCreate)
}

func validateAssignedRole(actor *AdminProfile, roleCode string, isCreate bool) (string, error) {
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

// ProtectLastCustomerAdminCtx 在 Laravel 事务上下文中保护最后一个有效客户管理员不被降权、停用或删除；
// 若目标为有效客户管理员且无其他有效客户管理员，返回 ErrLastCustomerAdmin；目标无角色或非 active 时直接放行。
func ProtectLastCustomerAdminCtx(ctx context.Context, target *AdminSnapshotEntity) error {
	if target.RoleID == nil || target.Status != "active" {
		return nil
	}
	roleCode, err := db.Table("role").
		WhereEq("id", *target.RoleID).
		WhereNull("deleted_at").
		LockForUpdate().
		Value[string](ctx, "code")
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if roleCode != string(rbac.CustomerAdmin) {
		return nil
	}
	_, err = db.Table("admin_user").
		WhereEq("role_id", *target.RoleID).
		WhereNull("deleted_at").
		WhereEq("status", "active").
		WhereNe("id", target.ID).
		LockForUpdate().
		Value[uint64](ctx, "id")
	if db.IsNotFound(err) {
		return ErrLastCustomerAdmin
	}
	return err
}

// UpdateAdminUserRequest 描述账号资料更新；nil 字段保持原值，RevokeInc 为 1 时推进 auth_version 使会话失效。
type UpdateAdminUserRequest struct {
	DisplayName *string
	Phone       *string
	Email       *string
	RoleID      *uint64
	Status      *string
	RevokeInc   uint8
}

// UpdateAdminUserCtx 在 Laravel 事务上下文内按非 nil 字段更新管理员资料、角色与状态。
func UpdateAdminUserCtx(ctx context.Context, id uint64, req UpdateAdminUserRequest) error {
	values := db.Values{
		"auth_version": db.Raw("auth_version + ?", req.RevokeInc),
	}
	if req.DisplayName != nil {
		values["display_name"] = *req.DisplayName
	}
	if req.Phone != nil {
		values["phone"] = *req.Phone
	}
	if req.Email != nil {
		values["email"] = *req.Email
	}
	if req.RoleID != nil {
		values["role_id"] = *req.RoleID
	}
	if req.Status != nil {
		values["status"] = *req.Status
	}
	_, err := db.Table("admin_user").WhereEq("id", id).Update(ctx, values)
	return err
}

// SoftDeleteAdminUserCtx 在 Laravel 事务上下文内软删除管理员（记录删除人、置为 disabled 并推进 auth_version）。
func SoftDeleteAdminUserCtx(ctx context.Context, id, deletedBy uint64) error {
	_, err := db.Table("admin_user").WhereEq("id", id).Update(ctx, db.Values{
		"deleted_at":   dbtime.FormatMySQLParam(dbtime.UTCMillis(time.Now())),
		"deleted_by":   deletedBy,
		"status":       "disabled",
		"auth_version": db.Raw("auth_version + 1"),
	})
	return err
}

// UnlockAdminUserCtx 在 Laravel 事务上下文内解锁管理员并清零失败次数；authInc 为 1 时推进 auth_version。
func UnlockAdminUserCtx(ctx context.Context, id uint64, authInc uint8) error {
	_, err := db.Table("admin_user").WhereEq("id", id).Update(ctx, db.Values{
		"status":             "active",
		"locked_until":       nil,
		"failed_login_count": 0,
		"auth_version":       db.Raw("auth_version + ?", authInc),
	})
	return err
}

// ResetAdminUserPasswordCtx 在 Laravel 事务上下文内写入新口令哈希、解除锁定并推进 auth_version。
func ResetAdminUserPasswordCtx(ctx context.Context, id uint64, passwordHash string) error {
	_, err := db.Table("admin_user").WhereEq("id", id).Update(ctx, db.Values{
		"password_hash":      passwordHash,
		"locked_until":       nil,
		"failed_login_count": 0,
		"status":             db.Raw("CASE WHEN status = 'locked' THEN 'active' ELSE status END"),
		"auth_version":       db.Raw("auth_version + 1"),
	})
	return err
}

// WriteAdminUserMFACtx 在 Laravel 事务上下文内覆盖管理员 MFA 状态并推进版本号；lastStep 为 nil 时写入 NULL。
func WriteAdminUserMFACtx(ctx context.Context, id uint64, secret *string, enabled bool, lastStep any, genInc, revInc uint8) error {
	_, err := db.Table("admin_user").WhereEq("id", id).Update(ctx, db.Values{
		"mfa_secret":         secret,
		"mfa_enabled":        enabled,
		"mfa_last_step":      lastStep,
		"mfa_secret_version": db.Raw("mfa_secret_version + ?", genInc),
		"auth_version":       db.Raw("auth_version + ?", revInc),
	})
	return err
}

// RunAdminSettingsTxCtx 在 Laravel REPEATABLE READ 事务内锁定当前管理员账号，校验版本后执行 fn。
func RunAdminSettingsTxCtx(ctx context.Context, profile *AdminProfile, fn func(ctx context.Context, account *AdminAccount) error) error {
	return db.Transaction(ctx, func(txCtx context.Context) error {
		account, err := LockAdminAccountCtx(txCtx, profile.ID)
		if err != nil {
			return err
		}
		if account.Status != "active" || account.AuthVersion != profile.AuthVersion {
			return ErrCredentials
		}
		return fn(txCtx, account)
	})
}

// RoleUsageEntity 是数据库中未删除角色的主键与绑定的未删除管理员人数。
type RoleUsageEntity struct {
	ID        uint64
	UserCount int64
}

type roleUsageRowEntity struct {
	ID        uint64 `db:"id"`
	Code      string `db:"code"`
	UserCount int64  `db:"user_count"`
}

// LoadRoleUsage 读取全部未删除角色的主键及绑定人数，按角色编码索引。
func LoadRoleUsage(ctx context.Context, sqlDB *sql.DB) (map[string]RoleUsageEntity, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, err
		}
	}
	rows, err := db.Select[roleUsageRowEntity](
		ctx,
		`SELECT r.id, r.code,
		 (SELECT COUNT(*) FROM admin_user a WHERE a.role_id = r.id AND a.deleted_at IS NULL) AS user_count
		 FROM role r WHERE r.deleted_at IS NULL ORDER BY r.id`,
	)
	if err != nil {
		return nil, err
	}
	usage := make(map[string]RoleUsageEntity, len(rows))
	for _, r := range rows {
		usage[r.Code] = RoleUsageEntity{ID: r.ID, UserCount: r.UserCount}
	}
	return usage, nil
}
