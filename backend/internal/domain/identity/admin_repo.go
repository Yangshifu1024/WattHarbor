package identity

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	grant "github.com/shipfastlabs/grant/src/go"
	"go.laravel.com/db"

	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/session"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/mysql"
)

var (
	// ErrCredentials 表示用户名密码错误、账号停用、不存在或会话版本失效。
	ErrCredentials = errors.New("后台凭据无效")
	// ErrLocked 表示账号连续登录失败触发临时锁定。
	ErrLocked = errors.New("账号已锁定")
	// ErrInvalidTotp 表示 6 位 TOTP 验证码错误或过期。
	ErrInvalidTotp = errors.New("动态验证码无效")
	// ErrUsedTotp 表示同一时间步的验证码已被消费。
	ErrUsedTotp = errors.New("动态验证码已消费")
	// ErrChallenge 表示登录 MFA 挑战已过期或被替换。
	ErrChallenge = errors.New("登录挑战无效")
	// ErrSettingsProof 表示安全设置或改密时提供的当前密码/验证码不正确。
	ErrSettingsProof = errors.New("安全设置校验失败")
	// ErrPermission 表示当前管理员缺少目标操作所需权限。
	ErrPermission = errors.New("当前管理员缺少所需权限")
)

// AdminIdentity 保存在 Redis 管理员刷新会话及 MFA 挑战中的精简身份负载。
type AdminIdentity struct {
	UID      session.ExactID `json:"uid"`
	Version  session.ExactID `json:"version"`
	Username string          `json:"username"`
}

// AdminAccount 表示从 `admin_user` 表锁定或读取的管理员凭据行。
type AdminAccount struct {
	ID               uint64
	Username         string
	PasswordHash     string
	AuthVersion      uint64
	Status           string
	LockedUntil      *time.Time
	FailedAttempts   uint32
	MFAEnabled       bool
	MFASecret        *string
	MFASecretVersion uint64
	MFALastStep      *int64
}

// Available 检查账号当前是否允许登录（禁用拒绝，未到期锁定拒绝）。
func (a *AdminAccount) Available(now time.Time) error {
	switch a.Status {
	case "disabled":
		return ErrCredentials
	case "locked":
		if a.LockedUntil == nil || a.LockedUntil.UTC().After(now.UTC()) {
			return ErrLocked
		}
	}
	return nil
}

// Identity 构造用于会话和 MFA 挑战的身份结构。
func (a *AdminAccount) Identity() AdminIdentity {
	return AdminIdentity{
		UID:      session.ExactID(a.ID),
		Version:  session.ExactID(a.AuthVersion),
		Username: a.Username,
	}
}

// AdminLoginReply 表示密码校验成功后的登录状态及是否需要二步验证。
type AdminLoginReply struct {
	Identity    AdminIdentity
	MFARequired bool
}

// AdminProfile 表示已认证管理员的实时资料与生效权限集合。
type AdminProfile struct {
	AuthVersion uint64   `json:"-"`
	ID          uint64   `json:"admin_user_id"`
	Username    string   `json:"username"`
	DisplayName string   `json:"display_name"`
	Role        string   `json:"role"`
	RoleName    string   `json:"role_name"`
	RoleID      uint64   `json:"role_id"`
	MFAEnabled  bool     `json:"mfa_enabled"`
	Permissions []string `json:"permissions"`
}

// Permits 判断资料中是否包含指定权限码。
func (p *AdminProfile) Permits(code string) bool {
	return slices.Contains(p.Permissions, code)
}

// adminAccountEntity 对应 `admin_user` 表凭据行，供 Laravel db/model 查询与加锁扫描。
type adminAccountEntity struct {
	ID               uint64     `db:"id"`
	Username         string     `db:"username"`
	PasswordHash     string     `db:"password_hash"`
	AuthVersion      uint64     `db:"auth_version"`
	Status           string     `db:"status"`
	LockedUntil      *time.Time `db:"locked_until"`
	FailedAttempts   uint32     `db:"failed_login_count"`
	MFAEnabled       bool       `db:"mfa_enabled"`
	MFASecret        *string    `db:"mfa_secret"`
	MFASecretVersion uint64     `db:"mfa_secret_version"`
	MFALastStep      *int64     `db:"mfa_last_step"`
}

// TableName 指定 adminAccountEntity 对应的数据库表名。
func (adminAccountEntity) TableName() string { return "admin_user" }

func (e adminAccountEntity) toAccount() *AdminAccount {
	acc := &AdminAccount{
		ID:               e.ID,
		Username:         e.Username,
		PasswordHash:     e.PasswordHash,
		AuthVersion:      e.AuthVersion,
		Status:           e.Status,
		FailedAttempts:   e.FailedAttempts,
		MFAEnabled:       e.MFAEnabled,
		MFASecret:        e.MFASecret,
		MFASecretVersion: e.MFASecretVersion,
		MFALastStep:      e.MFALastStep,
	}
	if e.LockedUntil != nil {
		t := e.LockedUntil.UTC()
		acc.LockedUntil = &t
	}
	return acc
}

// roleRecordEntity 对应 `role` 表行。
type roleRecordEntity struct {
	ID        uint64     `db:"id"`
	Code      string     `db:"code"`
	Name      string     `db:"name"`
	DeletedAt *time.Time `db:"deleted_at"`
}

// TableName 指定 roleRecordEntity 对应的数据库表名。
func (roleRecordEntity) TableName() string { return "role" }

// adminProfileEntity 用于连接查询生效管理员资料与角色字段。
type adminProfileEntity struct {
	AuthVersion uint64  `db:"auth_version"`
	Username    string  `db:"username"`
	DisplayName *string `db:"display_name"`
	RoleCode    string  `db:"role_code"`
	RoleName    string  `db:"role_name"`
	RoleID      uint64  `db:"role_id"`
	MFAEnabled  bool    `db:"mfa_enabled"`
}

// SyncRoleAssignmentsCtx 在上下文携带的 Laravel DB/事务中同步管理员的 `role_assignments` 绑定。
func SyncRoleAssignmentsCtx(ctx context.Context, adminID uint64, roleCode string) error {
	if _, err := db.Table("role_assignments").
		WhereEq("user_id", adminID).
		WhereNull("scopeable_type").
		WhereNull("scopeable_id").
		Delete(ctx); err != nil {
		return err
	}
	if _, ok := rbac.ParseRole(roleCode); !ok {
		return nil
	}
	return db.Table("role_assignments").Insert(ctx, db.Values{
		"user_id": adminID,
		"role":    roleCode,
	})
}

// ClearRoleAssignmentsCtx 在上下文携带的 Laravel DB/事务中清空管理员的全部 `role_assignments` 记录。
func ClearRoleAssignmentsCtx(ctx context.Context, adminID uint64) error {
	_, err := db.Table("role_assignments").WhereEq("user_id", adminID).Delete(ctx)
	return err
}

// BootstrapAdmin 在无未删除账号时创建初始 `customer_admin` 账号，并同步写入 `role_assignments` 与审计。
func BootstrapAdmin(ctx context.Context, sqlDB *sql.DB, passwords *Passwords, username, password string) error {
	if username == "" && password == "" {
		return nil
	}
	if username == "" || len(username) > 64 || len(password) < 12 || len(password) > 72 {
		return errors.New("后台初始化需要用户名和 12 至 72 字节密码")
	}
	hash, err := passwords.Hash(ctx, password)
	if err != nil {
		return err
	}
	if !mysql.HasDB(ctx) && sqlDB != nil {
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return err
		}
	}
	return db.Transaction(ctx, func(txCtx context.Context) error {
		roleID, err := db.Table("role").
			WhereEq("active_code", "customer_admin").
			LockForUpdate().
			Value[uint64](txCtx, "id")
		if err != nil {
			return fmt.Errorf("查询内置客户管理员角色失败: %w", err)
		}
		existing, err := db.Table("admin_user").WhereNull("deleted_at").Count(txCtx)
		if err != nil {
			return err
		}
		if existing == 0 {
			accountID, err := db.Table("admin_user").InsertGetID(txCtx, db.Values{
				"username":      username,
				"password_hash": hash,
				"role_id":       roleID,
			})
			if err != nil {
				return err
			}
			if err := SyncRoleAssignmentsCtx(txCtx, uint64(accountID), string(rbac.CustomerAdmin)); err != nil {
				return err
			}
			if err := insertAuthAuditCtx(txCtx, uint64(accountID), username, "bootstrap", ""); err != nil {
				return err
			}
		}
		return nil
	})
}

type loginOutcomeEntity struct {
	reply  AdminLoginReply
	denial error
}

// LoginAdmin 在行锁保护下校验账号口令、更新连续失败次数或临时锁定，并在事务内记录审计日志。
func LoginAdmin(ctx context.Context, sqlDB *sql.DB, passwords *Passwords, username, password, ip string) (AdminLoginReply, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return AdminLoginReply{}, err
		}
	}
	outcome, err := db.TransactionValue(ctx, func(txCtx context.Context) (loginOutcomeEntity, error) {
		account, err := lockAccountByUsernameCtx(txCtx, username)
		if err != nil {
			return loginOutcomeEntity{}, err
		}
		now := time.Now().UTC()
		if err := account.Available(now); err != nil {
			return loginOutcomeEntity{}, err
		}
		ok, err := passwords.Verify(txCtx, password, account.PasswordHash)
		if err != nil {
			return loginOutcomeEntity{}, err
		}
		if !ok {
			// 登录失败需提交失败计数与锁定状态，再向调用方返回业务拒绝错误。
			denial, err := rejectAdminLoginCtx(txCtx, account, now, ip, "login_failed", ErrCredentials)
			if err != nil {
				return loginOutcomeEntity{}, err
			}
			return loginOutcomeEntity{denial: denial}, nil
		}
		if !account.MFAEnabled {
			if err := acceptAdminLoginCtx(txCtx, account, now, ip, "login"); err != nil {
				return loginOutcomeEntity{}, err
			}
		}
		return loginOutcomeEntity{
			reply: AdminLoginReply{
				Identity:    account.Identity(),
				MFARequired: account.MFAEnabled,
			},
		}, nil
	})
	if err != nil {
		return AdminLoginReply{}, err
	}
	if outcome.denial != nil {
		return AdminLoginReply{}, outcome.denial
	}
	return outcome.reply, nil
}

type mfaOutcomeEntity struct {
	identity AdminIdentity
	denial   error
}

// CompleteAdminMFA 锁定账号并校验挑战版本与 TOTP，消费成功挑战与时间步后提交登录态与审计。
func CompleteAdminMFA(ctx context.Context, sqlDB *sql.DB, ident AdminIdentity, code, ip string, consume func(context.Context) error) (AdminIdentity, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return AdminIdentity{}, err
		}
	}
	outcome, err := db.TransactionValue(ctx, func(txCtx context.Context) (mfaOutcomeEntity, error) {
		account, err := LockAdminAccountCtx(txCtx, uint64(ident.UID))
		if err != nil {
			return mfaOutcomeEntity{}, err
		}
		now := time.Now().UTC()
		if account.AuthVersion != uint64(ident.Version) || account.Username != ident.Username {
			return mfaOutcomeEntity{}, ErrChallenge
		}
		if err := account.Available(now); err != nil {
			return mfaOutcomeEntity{}, err
		}
		if !account.MFAEnabled || account.MFASecret == nil || *account.MFASecret == "" {
			return mfaOutcomeEntity{}, ErrCredentials
		}
		step, ok := TOTPStep(*account.MFASecret, code, now)
		if !ok {
			denial, err := rejectAdminLoginCtx(txCtx, account, now, ip, "mfa_failed", ErrInvalidTotp)
			if err != nil {
				return mfaOutcomeEntity{}, err
			}
			return mfaOutcomeEntity{denial: denial}, nil
		}
		if account.MFALastStep != nil && step <= *account.MFALastStep {
			return mfaOutcomeEntity{}, ErrUsedTotp
		}
		if err := consume(txCtx); err != nil {
			return mfaOutcomeEntity{}, err
		}
		affected, err := db.Table("admin_user").
			WhereEq("id", account.ID).
			WhereEq("mfa_secret_version", account.MFASecretVersion).
			WhereGroup(func(q *db.Query) *db.Query {
				return q.WhereNull("mfa_last_step").OrWhereLt("mfa_last_step", step)
			}).
			Update(txCtx, db.Values{"mfa_last_step": step})
		if err != nil {
			return mfaOutcomeEntity{}, err
		}
		if affected != 1 {
			return mfaOutcomeEntity{}, ErrInvalidTotp
		}
		if err := acceptAdminLoginCtx(txCtx, account, now, ip, "login_mfa"); err != nil {
			return mfaOutcomeEntity{}, err
		}
		return mfaOutcomeEntity{identity: account.Identity()}, nil
	})
	if err != nil {
		return AdminIdentity{}, err
	}
	if outcome.denial != nil {
		return AdminIdentity{}, outcome.denial
	}
	return outcome.identity, nil
}

// LockAdminAccountCtx 在上下文携带的 Laravel DB/事务中按主键加写锁读取未删除管理员账号。
func LockAdminAccountCtx(ctx context.Context, id uint64) (*AdminAccount, error) {
	rec, err := db.Table("admin_user").
		SelectRaw(`id, username, password_hash, auth_version, CAST(status AS CHAR) AS status,
		 locked_until, failed_login_count, mfa_enabled, mfa_secret, mfa_secret_version, mfa_last_step`).
		WhereEq("id", id).
		WhereNull("deleted_at").
		LockForUpdate().
		First[adminAccountEntity](ctx)
	if db.IsNotFound(err) {
		return nil, ErrCredentials
	}
	if err != nil {
		return nil, err
	}
	return rec.toAccount(), nil
}

func lockAccountByUsernameCtx(ctx context.Context, username string) (*AdminAccount, error) {
	rec, err := db.Table("admin_user").
		SelectRaw(`id, username, password_hash, auth_version, CAST(status AS CHAR) AS status,
		 locked_until, failed_login_count, mfa_enabled, mfa_secret, mfa_secret_version, mfa_last_step`).
		WhereEq("username", username).
		WhereNull("deleted_at").
		LockForUpdate().
		First[adminAccountEntity](ctx)
	if db.IsNotFound(err) {
		return nil, ErrCredentials
	}
	if err != nil {
		return nil, err
	}
	return rec.toAccount(), nil
}

func rejectAdminLoginCtx(ctx context.Context, account *AdminAccount, now time.Time, ip, action string, failure error) (error, error) {
	attempts := account.FailedAttempts + 1
	if account.LockedUntil != nil && !account.LockedUntil.UTC().After(now.UTC()) {
		attempts = 1
	}
	locked := attempts >= 5
	status := "active"
	var until any
	if locked {
		status = "locked"
		until = dbtime.FormatMySQLParam(now.UTC().Add(30 * time.Minute))
	}
	if _, err := db.Table("admin_user").WhereEq("id", account.ID).Update(ctx, db.Values{
		"failed_login_count": attempts,
		"status":             status,
		"locked_until":       until,
	}); err != nil {
		return nil, err
	}
	if err := insertAuthAuditCtx(ctx, account.ID, account.Username, action, ip); err != nil {
		return nil, err
	}
	if locked {
		return ErrLocked, nil
	}
	return failure, nil
}

func acceptAdminLoginCtx(ctx context.Context, account *AdminAccount, now time.Time, ip, action string) error {
	if _, err := db.Table("admin_user").WhereEq("id", account.ID).Update(ctx, db.Values{
		"failed_login_count": 0,
		"status":             "active",
		"locked_until":       nil,
		"last_login_at":      dbtime.FormatMySQLParam(now.UTC()),
	}); err != nil {
		return err
	}
	return insertAuthAuditCtx(ctx, account.ID, account.Username, action, ip)
}

func insertAuthAuditCtx(ctx context.Context, accountID uint64, username, action, ip string) error {
	return db.Table("audit_log").Insert(ctx, db.Values{
		"actor_id":    accountID,
		"actor_name":  username,
		"module":      "auth",
		"action":      action,
		"target_type": "admin_user",
		"target_id":   strconv.FormatUint(accountID, 10),
		"client_ip":   ip,
	})
}

// SetAdminMFACtx 在上下文携带的 Laravel DB/事务中启用或停用管理员 MFA 并写审计。
func SetAdminMFACtx(ctx context.Context, account *AdminAccount, secret *string, step *int64, ip string) error {
	enabled := secret != nil
	advanceGen := uint8(0)
	if !equalStringPtr(account.MFASecret, secret) {
		advanceGen = 1
	}
	if _, err := db.Table("admin_user").WhereEq("id", account.ID).Update(ctx, db.Values{
		"mfa_enabled":        enabled,
		"mfa_secret":         secret,
		"mfa_last_step":      step,
		"mfa_secret_version": db.Raw("mfa_secret_version + ?", advanceGen),
		"auth_version":       db.Raw("auth_version + 1"),
	}); err != nil {
		return err
	}
	action := "mfa_disable"
	if enabled {
		action = "mfa_enable"
	}
	return insertAuthAuditCtx(ctx, account.ID, account.Username, action, ip)
}

func equalStringPtr(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// LoadAdminProfile 实时读取有效管理员资料，并结合 shipfastlabs/grant 静态角色解析其生效权限集合。
func LoadAdminProfile(ctx context.Context, sqlDB *sql.DB, id uint64) (*AdminProfile, error) {
	if mysql.HasDB(ctx) {
		return LoadAdminProfileCtx(ctx, id)
	}
	// 独立单测仅传入 *sql.DB 且无 Laravel App/grant 作用域时，只桥接 queryCtx 做只读查询，
	// 保留入参 ctx 原态以跳过无作用域时的 grant.For 调用。
	queryCtx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	row, err := queryAdminProfileEntity(queryCtx, id)
	if err != nil {
		return nil, err
	}
	return buildAdminProfile(ctx, id, row)
}

// LoadAdminProfileCtx 在上下文携带的 Laravel DB 中实时读取管理员资料并结合 shipfastlabs/grant 解析权限。
func LoadAdminProfileCtx(ctx context.Context, id uint64) (*AdminProfile, error) {
	row, err := queryAdminProfileEntity(ctx, id)
	if err != nil {
		return nil, err
	}
	return buildAdminProfile(ctx, id, row)
}

func queryAdminProfileEntity(ctx context.Context, id uint64) (adminProfileEntity, error) {
	row, err := db.Table("admin_user as a").
		SelectRaw("a.auth_version, a.username, a.display_name, r.code AS role_code, r.name AS role_name, r.id AS role_id, a.mfa_enabled").
		JoinOn("role as r", func(q *db.Query) *db.Query {
			return q.WhereColumn("r.id", "=", "a.role_id").WhereNull("r.deleted_at")
		}).
		WhereEq("a.id", id).
		WhereEq("a.status", "active").
		WhereNull("a.deleted_at").
		First[adminProfileEntity](ctx)
	if db.IsNotFound(err) {
		return adminProfileEntity{}, ErrCredentials
	}
	return row, err
}

func buildAdminProfile(ctx context.Context, id uint64, row adminProfileEntity) (*AdminProfile, error) {
	staticRole, isStatic := rbac.ParseRole(row.RoleCode)
	if !isStatic {
		return nil, ErrCredentials
	}
	var perms []string
	// 优先通过 grant.For 读取 role_assignments；无作用域或无绑定记录时回退使用静态角色权限集。
	if g := safeGrantee(ctx, id); g != nil {
		if grantedRoles, rErr := grant.RolesOf[rbac.Role](g); rErr == nil && len(grantedRoles) > 0 {
			permSet := make(map[string]struct{})
			for _, gr := range grantedRoles {
				for _, p := range rbac.PermissionCodes(gr) {
					permSet[p] = struct{}{}
				}
			}
			for p := range permSet {
				perms = append(perms, p)
			}
			slices.Sort(perms)
		}
	}
	if len(perms) == 0 {
		perms = rbac.PermissionCodes(staticRole)
	}
	displayName := ""
	if row.DisplayName != nil {
		displayName = *row.DisplayName
	}

	return &AdminProfile{
		AuthVersion: row.AuthVersion,
		ID:          id,
		Username:    row.Username,
		DisplayName: displayName,
		Role:        row.RoleCode,
		RoleName:    row.RoleName,
		RoleID:      row.RoleID,
		MFAEnabled:  row.MFAEnabled,
		Permissions: perms,
	}, nil
}

// AuthorizePermission 优先通过 `shipfastlabs/grant` 执行角色权限校验；若运行在无 grant/DB 上下文的独立测试中，回退校验 profile 权限集。
func AuthorizePermission(ctx context.Context, profile *AdminProfile, perm rbac.Permission) error {
	if g := safeGrantee(ctx, profile.ID); g != nil {
		if err := g.Authorize(perm); err != nil {
			return ErrPermission
		}
		return nil
	}
	if !profile.Permits(string(perm)) {
		return ErrPermission
	}
	return nil
}

func safeGrantee(ctx context.Context, adminID uint64) *grant.Grantee {
	if ctx == nil || !mysql.HasDB(ctx) {
		return nil
	}
	return grant.For(ctx, int64(adminID))
}

// LockManagementProfileCtx 在上下文携带的 Laravel 事务中按固定锁序锁定内置客户管理员角色、操作者账号与当前角色并校验权限。
func LockManagementProfileCtx(ctx context.Context, original *AdminProfile, perm rbac.Permission) (*AdminProfile, error) {
	if _, err := db.Table("role").
		WhereEq("active_code", "customer_admin").
		LockForUpdate().
		Value[uint64](ctx, "id"); err != nil {
		return nil, err
	}
	type lockedAdminRowEntity struct {
		AuthVersion uint64  `db:"auth_version"`
		Username    string  `db:"username"`
		DisplayName *string `db:"display_name"`
		RoleID      *int64  `db:"role_id"`
		MFAEnabled  bool    `db:"mfa_enabled"`
	}
	adminRow, err := db.Table("admin_user").
		SelectRaw("auth_version, username, display_name, role_id, mfa_enabled").
		WhereEq("id", original.ID).
		WhereEq("status", "active").
		WhereNull("deleted_at").
		LockForUpdate().
		First[lockedAdminRowEntity](ctx)
	if db.IsNotFound(err) {
		return nil, ErrCredentials
	}
	if err != nil {
		return nil, err
	}
	if adminRow.AuthVersion != original.AuthVersion || adminRow.RoleID == nil || *adminRow.RoleID <= 0 {
		return nil, ErrCredentials
	}
	roleID := uint64(*adminRow.RoleID)
	roleRow, err := db.Table("role").
		SelectRaw("code, name").
		WhereEq("id", roleID).
		WhereNull("deleted_at").
		LockForUpdate().
		First[roleRecordEntity](ctx)
	if db.IsNotFound(err) {
		return nil, ErrCredentials
	}
	if err != nil {
		return nil, err
	}
	disp := ""
	if adminRow.DisplayName != nil {
		disp = *adminRow.DisplayName
	}
	return validateLockedProfile(original.ID, adminRow.AuthVersion, roleID, roleRow.Code, roleRow.Name, adminRow.Username, disp, adminRow.MFAEnabled, perm)
}

func validateLockedProfile(id, authVersion, roleID uint64, roleCode, roleName, username, displayName string, mfaEnabled bool, perm rbac.Permission) (*AdminProfile, error) {
	staticRole, ok := rbac.ParseRole(roleCode)
	if !ok {
		return nil, ErrCredentials
	}
	perms := rbac.PermissionCodes(staticRole)

	profile := &AdminProfile{
		ID:          id,
		AuthVersion: authVersion,
		RoleID:      roleID,
		Role:        roleCode,
		RoleName:    roleName,
		Permissions: perms,
		Username:    username,
		DisplayName: displayName,
		MFAEnabled:  mfaEnabled,
	}
	if !profile.Permits(string(perm)) {
		return nil, ErrPermission
	}
	return profile, nil
}

// HasFinancePermissionCtx 在上下文携带的 Laravel 事务中以共享锁实时核对双签审核人的财务权限。
func HasFinancePermissionCtx(ctx context.Context, adminID uint64, perm rbac.Permission) (bool, error) {
	_, err := db.Table("admin_user as a").
		SelectRaw("a.id").
		JoinOn("role as r", func(q *db.Query) *db.Query {
			return q.WhereColumn("r.id", "=", "a.role_id").WhereNull("r.deleted_at")
		}).
		WhereEq("a.id", adminID).
		WhereEq("a.status", "active").
		WhereNull("a.deleted_at").
		WhereEq("r.code", string(rbac.CustomerFinance)).
		SharedLock().
		First[uint64](ctx)
	if db.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return slices.Contains(rbac.PermissionCodes(rbac.CustomerFinance), string(perm)), nil
}

// ChangeAdminPassword 校验旧口令与会话版本后更新密码哈希、递增认证版本并记录审计（旧密码错误返回 ErrSettingsProof）。
func ChangeAdminPassword(ctx context.Context, sqlDB *sql.DB, passwords *Passwords, profile *AdminProfile, oldPassword, newPassword, ip string) error {
	newHash, err := passwords.Hash(ctx, newPassword)
	if err != nil {
		return err
	}
	if !mysql.HasDB(ctx) && sqlDB != nil {
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return err
		}
	}
	var proofFailed bool
	err = db.Transaction(ctx, func(txCtx context.Context) error {
		account, err := LockAdminAccountCtx(txCtx, profile.ID)
		if err != nil {
			return err
		}
		if account.Status != "active" || account.AuthVersion != profile.AuthVersion {
			return ErrCredentials
		}
		ok, err := passwords.Verify(txCtx, oldPassword, account.PasswordHash)
		if err != nil {
			return err
		}
		if !ok {
			proofFailed = true
			return insertAuthAuditCtx(txCtx, account.ID, account.Username, "change_password_failed", ip)
		}
		if _, err := db.Table("admin_user").WhereEq("id", account.ID).Update(txCtx, db.Values{
			"password_hash": newHash,
			"auth_version":  db.Raw("auth_version + 1"),
		}); err != nil {
			return err
		}
		return insertAuthAuditCtx(txCtx, account.ID, account.Username, "change_password", ip)
	})
	if err == nil && proofFailed {
		return ErrSettingsProof
	}
	return err
}
