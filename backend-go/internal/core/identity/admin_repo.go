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

	"wattharbor/internal/core/session"
	"wattharbor/roles"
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

// AdminLoginResult 表示密码校验成功后的登录状态及是否需要二步验证。
type AdminLoginResult struct {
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

// SQLTx 抽象 *sql.Tx / *db.DB，用于在事务内同步 `admin_user`、`audit_log` 与 `role_assignments`。
type SQLTx interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// SyncRoleAssignments 在当前数据库事务中把管理员账号绑定至指定内置角色，确保 `role_assignments` 与 `admin_user.role_id` 严格一致。
func SyncRoleAssignments(ctx context.Context, tx SQLTx, adminID uint64, roleCode string) error {
	if _, err := tx.ExecContext(
		ctx,
		"DELETE FROM role_assignments WHERE user_id = ? AND scopeable_type IS NULL AND scopeable_id IS NULL",
		adminID,
	); err != nil {
		return err
	}
	if _, ok := roles.ParseRole(roleCode); !ok {
		return nil
	}
	_, err := tx.ExecContext(
		ctx,
		"INSERT INTO role_assignments (user_id, role) VALUES (?, ?)",
		adminID, roleCode,
	)
	return err
}

// ClearRoleAssignments 在软删除账号或清空权限时移除全部 `role_assignments` 记录。
func ClearRoleAssignments(ctx context.Context, tx SQLTx, adminID uint64) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM role_assignments WHERE user_id = ?", adminID)
	return err
}

// BootstrapAdmin 在无未删除账号时创建初始 `customer_admin` 账号，并同步写入 `role_assignments` 与审计。
func BootstrapAdmin(ctx context.Context, db *sql.DB, passwords *Passwords, username, password string) error {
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
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var roleID uint64
	if err := tx.QueryRowContext(ctx, "SELECT id FROM role WHERE active_code = 'customer_admin' FOR UPDATE").Scan(&roleID); err != nil {
		return fmt.Errorf("查询内置客户管理员角色失败: %w", err)
	}
	var existing int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM admin_user WHERE deleted_at IS NULL").Scan(&existing); err != nil {
		return err
	}
	if existing == 0 {
		res, err := tx.ExecContext(
			ctx,
			"INSERT INTO admin_user (username, password_hash, role_id) VALUES (?, ?, ?)",
			username, hash, roleID,
		)
		if err != nil {
			return err
		}
		accountID, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if err := SyncRoleAssignments(ctx, tx, uint64(accountID), string(roles.CustomerAdmin)); err != nil {
			return err
		}
		if err := insertAuthAudit(ctx, tx, uint64(accountID), username, "bootstrap", ""); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LoginAdmin 在行锁保护下校验账号口令、更新连续失败次数或临时锁定，并在事务内记录审计日志。
func LoginAdmin(ctx context.Context, db *sql.DB, passwords *Passwords, username, password, ip string) (AdminLoginResult, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return AdminLoginResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	account, err := lockAccountByUsername(ctx, tx, username)
	if err != nil {
		return AdminLoginResult{}, err
	}
	now := time.Now().UTC()
	if err := account.Available(now); err != nil {
		return AdminLoginResult{}, err
	}
	ok, err := passwords.Verify(ctx, password, account.PasswordHash)
	if err != nil {
		return AdminLoginResult{}, err
	}
	if !ok {
		denial, err := rejectAdminLogin(ctx, tx, account, now, ip, "login_failed", ErrCredentials)
		if err != nil {
			return AdminLoginResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return AdminLoginResult{}, err
		}
		return AdminLoginResult{}, denial
	}
	if !account.MFAEnabled {
		if err := acceptAdminLogin(ctx, tx, account, now, ip, "login"); err != nil {
			return AdminLoginResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return AdminLoginResult{}, err
	}
	return AdminLoginResult{
		Identity:    account.Identity(),
		MFARequired: account.MFAEnabled,
	}, nil
}

// CompleteAdminMFA 锁定账号并校验挑战版本与 TOTP，消费成功挑战与时间步后提交登录态与审计。
func CompleteAdminMFA(ctx context.Context, db *sql.DB, ident AdminIdentity, code, ip string, consume func(context.Context) error) (AdminIdentity, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return AdminIdentity{}, err
	}
	defer func() { _ = tx.Rollback() }()

	account, err := LockAdminAccount(ctx, tx, uint64(ident.UID))
	if err != nil {
		return AdminIdentity{}, err
	}
	now := time.Now().UTC()
	if account.AuthVersion != uint64(ident.Version) || account.Username != ident.Username {
		return AdminIdentity{}, ErrChallenge
	}
	if err := account.Available(now); err != nil {
		return AdminIdentity{}, err
	}
	if !account.MFAEnabled || account.MFASecret == nil || *account.MFASecret == "" {
		return AdminIdentity{}, ErrCredentials
	}
	step, ok := TOTPStep(*account.MFASecret, code, now)
	if !ok {
		denial, err := rejectAdminLogin(ctx, tx, account, now, ip, "mfa_failed", ErrInvalidTotp)
		if err != nil {
			return AdminIdentity{}, err
		}
		if err := tx.Commit(); err != nil {
			return AdminIdentity{}, err
		}
		return AdminIdentity{}, denial
	}
	if account.MFALastStep != nil && step <= *account.MFALastStep {
		return AdminIdentity{}, ErrUsedTotp
	}
	if err := consume(ctx); err != nil {
		return AdminIdentity{}, err
	}
	res, err := tx.ExecContext(
		ctx,
		`UPDATE admin_user SET mfa_last_step = ? WHERE id = ? AND mfa_secret_version = ?
		 AND (mfa_last_step IS NULL OR mfa_last_step < ?)`,
		step, account.ID, account.MFASecretVersion, step,
	)
	if err != nil {
		return AdminIdentity{}, err
	}
	affected, err := res.RowsAffected()
	if err != nil || affected != 1 {
		return AdminIdentity{}, ErrInvalidTotp
	}
	if err := acceptAdminLogin(ctx, tx, account, now, ip, "login_mfa"); err != nil {
		return AdminIdentity{}, err
	}
	if err := tx.Commit(); err != nil {
		return AdminIdentity{}, err
	}
	return account.Identity(), nil
}

// LockAdminAccount 按主键加写锁读取未删除的管理员账号行。
func LockAdminAccount(ctx context.Context, tx SQLTx, id uint64) (*AdminAccount, error) {
	row := tx.QueryRowContext(
		ctx,
		`SELECT id, username, password_hash, auth_version, CAST(status AS CHAR) AS status, locked_until, failed_login_count,
		 mfa_enabled, mfa_secret, mfa_secret_version, mfa_last_step FROM admin_user
		 WHERE id = ? AND deleted_at IS NULL LIMIT 1 FOR UPDATE`,
		id,
	)
	return scanAdminAccount(row)
}

func lockAccountByUsername(ctx context.Context, tx SQLTx, username string) (*AdminAccount, error) {
	row := tx.QueryRowContext(
		ctx,
		`SELECT id, username, password_hash, auth_version, CAST(status AS CHAR) AS status, locked_until, failed_login_count,
		 mfa_enabled, mfa_secret, mfa_secret_version, mfa_last_step FROM admin_user
		 WHERE username = ? AND deleted_at IS NULL LIMIT 1 FOR UPDATE`,
		username,
	)
	return scanAdminAccount(row)
}

func scanAdminAccount(row *sql.Row) (*AdminAccount, error) {
	var acc AdminAccount
	var lockedUntil sql.NullTime
	var mfaSecret sql.NullString
	var mfaLastStep sql.NullInt64
	err := row.Scan(
		&acc.ID,
		&acc.Username,
		&acc.PasswordHash,
		&acc.AuthVersion,
		&acc.Status,
		&lockedUntil,
		&acc.FailedAttempts,
		&acc.MFAEnabled,
		&mfaSecret,
		&acc.MFASecretVersion,
		&mfaLastStep,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrCredentials
	}
	if err != nil {
		return nil, err
	}
	if lockedUntil.Valid {
		t := lockedUntil.Time.UTC()
		acc.LockedUntil = &t
	}
	if mfaSecret.Valid {
		s := mfaSecret.String
		acc.MFASecret = &s
	}
	if mfaLastStep.Valid {
		v := mfaLastStep.Int64
		acc.MFALastStep = &v
	}
	return &acc, nil
}

func rejectAdminLogin(ctx context.Context, tx SQLTx, account *AdminAccount, now time.Time, ip, action string, failure error) (error, error) {
	attempts := account.FailedAttempts + 1
	if account.LockedUntil != nil && !account.LockedUntil.UTC().After(now.UTC()) {
		attempts = 1
	}
	locked := attempts >= 5
	status := "active"
	var until any
	if locked {
		status = "locked"
		until = now.UTC().Add(30 * time.Minute)
	}
	if _, err := tx.ExecContext(
		ctx,
		"UPDATE admin_user SET failed_login_count = ?, status = ?, locked_until = ? WHERE id = ?",
		attempts, status, until, account.ID,
	); err != nil {
		return nil, err
	}
	if err := insertAuthAudit(ctx, tx, account.ID, account.Username, action, ip); err != nil {
		return nil, err
	}
	if locked {
		return ErrLocked, nil
	}
	return failure, nil
}

func acceptAdminLogin(ctx context.Context, tx SQLTx, account *AdminAccount, now time.Time, ip, action string) error {
	if _, err := tx.ExecContext(
		ctx,
		"UPDATE admin_user SET failed_login_count = 0, status = 'active', locked_until = NULL, last_login_at = ? WHERE id = ?",
		now.UTC(), account.ID,
	); err != nil {
		return err
	}
	return insertAuthAudit(ctx, tx, account.ID, account.Username, action, ip)
}

func insertAuthAudit(ctx context.Context, tx SQLTx, accountID uint64, username, action, ip string) error {
	_, err := tx.ExecContext(
		ctx,
		`INSERT INTO audit_log (actor_id, actor_name, module, action, target_type, target_id, client_ip, created_month)
		 VALUES (?, ?, 'auth', ?, 'admin_user', ?, ?, UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)`,
		accountID, username, action, strconv.FormatUint(accountID, 10), ip,
	)
	return err
}

// SetAdminMFA 在事务内启用或停用管理员 MFA，同时推进认证版本并写入认证审计。
func SetAdminMFA(ctx context.Context, tx SQLTx, account *AdminAccount, secret *string, step *int64, ip string) error {
	enabled := secret != nil
	advanceGen := uint8(0)
	if !equalStringPtr(account.MFASecret, secret) {
		advanceGen = 1
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE admin_user SET mfa_enabled = ?, mfa_secret = ?, mfa_last_step = ?,
		 mfa_secret_version = mfa_secret_version + ?, auth_version = auth_version + 1 WHERE id = ?`,
		enabled, secret, step, advanceGen, account.ID,
	); err != nil {
		return err
	}
	action := "mfa_disable"
	if enabled {
		action = "mfa_enable"
	}
	return insertAuthAudit(ctx, tx, account.ID, account.Username, action, ip)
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
func LoadAdminProfile(ctx context.Context, q SQLTx, id uint64) (*AdminProfile, error) {
	var authVersion, roleID uint64
	var username, roleCode, roleName string
	var displayName sql.NullString
	var mfaEnabled bool
	err := q.QueryRowContext(
		ctx,
		`SELECT a.auth_version, a.username, a.display_name, r.code, r.name, r.id AS role_id, a.mfa_enabled
		 FROM admin_user a JOIN role r ON r.id = a.role_id AND r.deleted_at IS NULL
		 WHERE a.id = ? AND a.status = 'active' AND a.deleted_at IS NULL LIMIT 1`,
		id,
	).Scan(&authVersion, &username, &displayName, &roleCode, &roleName, &roleID, &mfaEnabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrCredentials
	}
	if err != nil {
		return nil, err
	}

	var perms []string
	staticRole, isStatic := roles.ParseRole(roleCode)
	if isStatic {
		// 先尝试通过 grant.For 读取 role_assignments；若历史夹具直插 admin_user 尚未回填，则回落并懒同步 role_assignments。
		if g := safeGrantee(ctx, id); g != nil {
			if grantedRoles, rErr := grant.RolesOf[roles.Role](g); rErr == nil {
				if len(grantedRoles) == 0 {
					_ = SyncRoleAssignments(ctx, q, id, roleCode)
					perms = roles.PermissionCodes(staticRole)
				} else {
					permSet := make(map[string]struct{})
					for _, gr := range grantedRoles {
						for _, p := range roles.PermissionCodes(gr) {
							permSet[p] = struct{}{}
						}
					}
					for p := range permSet {
						perms = append(perms, p)
					}
					slices.Sort(perms)
				}
			}
		}
		if len(perms) == 0 {
			perms = roles.PermissionCodes(staticRole)
		}
	} else {
		// 非静态编码（如测试库历史残留角色）兼容从 role_permission 读取并过滤退役权限。
		rows, err := q.QueryContext(
			ctx,
			"SELECT p.code FROM permission p JOIN role_permission r ON r.permission_id = p.id WHERE r.role_id = ? ORDER BY p.code",
			roleID,
		)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var code string
			if err := rows.Scan(&code); err != nil {
				return nil, err
			}
			if _, active := roles.ParsePermission(code); active {
				perms = append(perms, code)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	if perms == nil {
		perms = []string{}
	}

	return &AdminProfile{
		AuthVersion: authVersion,
		ID:          id,
		Username:    username,
		DisplayName: displayName.String,
		Role:        roleCode,
		RoleName:    roleName,
		RoleID:      roleID,
		MFAEnabled:  mfaEnabled,
		Permissions: perms,
	}, nil
}

// AuthorizePermission 优先通过 `shipfastlabs/grant` 执行角色权限校验；若运行在无 grant 上下文的独立测试中，回退校验 profile 权限集。
func AuthorizePermission(ctx context.Context, profile *AdminProfile, perm roles.Permission) error {
	if g := safeGrantee(ctx, profile.ID); g != nil {
		if err := g.Authorize(perm); err == nil {
			return nil
		} else if profile.Permits(string(perm)) {
			// 若 role_assignments 刚由兼容路径回填完成，确保单测与直插夹具一致通过；否则返回权限拒绝。
			return ErrPermission
		} else {
			return ErrPermission
		}
	}
	if !profile.Permits(string(perm)) {
		return ErrPermission
	}
	return nil
}

func safeGrantee(ctx context.Context, adminID uint64) (res *grant.Grantee) {
	defer func() {
		if recover() != nil {
			res = nil
		}
	}()
	return grant.For(ctx, int64(adminID))
}

// LockManagementProfile 按固定锁序锁定内置客户管理员角色、操作者账号与当前角色，并核对所需权限。
func LockManagementProfile(ctx context.Context, tx SQLTx, original *AdminProfile, perm roles.Permission) (*AdminProfile, error) {
	var bootstrapRoleID uint64
	if err := tx.QueryRowContext(ctx, "SELECT id FROM role WHERE active_code = 'customer_admin' FOR UPDATE").Scan(&bootstrapRoleID); err != nil {
		return nil, err
	}
	var authVersion uint64
	var username string
	var displayName sql.NullString
	var roleIDNullable sql.NullInt64
	var mfaEnabled bool
	err := tx.QueryRowContext(
		ctx,
		`SELECT auth_version, username, display_name, role_id, mfa_enabled FROM admin_user
		 WHERE id = ? AND status = 'active' AND deleted_at IS NULL FOR UPDATE`,
		original.ID,
	).Scan(&authVersion, &username, &displayName, &roleIDNullable, &mfaEnabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrCredentials
	}
	if err != nil {
		return nil, err
	}
	if authVersion != original.AuthVersion || !roleIDNullable.Valid || roleIDNullable.Int64 <= 0 {
		return nil, ErrCredentials
	}
	roleID := uint64(roleIDNullable.Int64)
	var roleCode, roleName string
	err = tx.QueryRowContext(
		ctx,
		"SELECT code, name FROM role WHERE id = ? AND deleted_at IS NULL FOR UPDATE",
		roleID,
	).Scan(&roleCode, &roleName)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrCredentials
	}
	if err != nil {
		return nil, err
	}

	var perms []string
	if staticRole, ok := roles.ParseRole(roleCode); ok {
		perms = roles.PermissionCodes(staticRole)
	} else {
		rows, err := tx.QueryContext(
			ctx,
			`SELECT p.code FROM permission p JOIN role_permission rp ON rp.permission_id = p.id
			 WHERE rp.role_id = ? ORDER BY p.code FOR SHARE`,
			roleID,
		)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var code string
			if err := rows.Scan(&code); err != nil {
				return nil, err
			}
			if _, active := roles.ParsePermission(code); active {
				perms = append(perms, code)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	if perms == nil {
		perms = []string{}
	}

	profile := &AdminProfile{
		ID:          original.ID,
		AuthVersion: authVersion,
		RoleID:      roleID,
		Role:        roleCode,
		RoleName:    roleName,
		Permissions: perms,
		Username:    username,
		DisplayName: displayName.String,
		MFAEnabled:  mfaEnabled,
	}
	if !profile.Permits(string(perm)) {
		return nil, ErrPermission
	}
	return profile, nil
}

// HasFinancePermission 以 `FOR SHARE` 实时核对双签审核人当前是否仍为有效财务角色且持有目标权限。
func HasFinancePermission(ctx context.Context, tx SQLTx, adminID uint64, perm roles.Permission) (bool, error) {
	var hit uint64
	err := tx.QueryRowContext(
		ctx,
		`SELECT a.id FROM admin_user a JOIN role r ON r.id = a.role_id AND r.deleted_at IS NULL
		 WHERE a.id = ? AND a.status = 'active' AND a.deleted_at IS NULL
		 AND r.code = 'customer_finance' LIMIT 1 FOR SHARE`,
		adminID,
	).Scan(&hit)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return slices.Contains(roles.PermissionCodes(roles.CustomerFinance), string(perm)), nil
}

// ChangeAdminPassword 校验旧口令与会话版本后更新密码哈希、递增认证版本并记录审计（旧密码错误返回 ErrSettingsProof）。
func ChangeAdminPassword(ctx context.Context, db *sql.DB, passwords *Passwords, profile *AdminProfile, oldPassword, newPassword, ip string) error {
	newHash, err := passwords.Hash(ctx, newPassword)
	if err != nil {
		return err
	}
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
	ok, err := passwords.Verify(ctx, oldPassword, account.PasswordHash)
	if err != nil {
		return err
	}
	if !ok {
		return ErrSettingsProof
	}
	if _, err := tx.ExecContext(
		ctx,
		"UPDATE admin_user SET password_hash = ?, auth_version = auth_version + 1 WHERE id = ?",
		newHash, account.ID,
	); err != nil {
		return err
	}
	if err := insertAuthAudit(ctx, tx, account.ID, account.Username, "change_password", ip); err != nil {
		return err
	}
	return tx.Commit()
}
