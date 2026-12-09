// Package customer 实现小程序端用户开户（沿用 user_login_identity + Snowflake）、会话检查与档案读写。
package customer

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode"

	mysqldriver "github.com/go-sql-driver/mysql"
	goredis "github.com/redis/go-redis/v9"

	"wattharbor/internal/domain/identity/session"
	"wattharbor/internal/domain/identity/token"
	"wattharbor/internal/platform/idgen"
	"wattharbor/internal/platform/mysql"
)

var (
	ErrFrozen     = errors.New("账号已冻结")
	ErrIdentity   = errors.New("登录身份无效")
	ErrPhoneTaken = errors.New("手机号已绑定其他用户")
	ErrContended  = errors.New("登录重试次数已用尽")
)

// AuthErrKind 区分用户认证失败的具体原因，供调用方按接口契约映射状态码与提示文本。
type AuthErrKind int

const (
	AuthErrNone AuthErrKind = iota
	AuthErrInvalidToken
	AuthErrExpired
	AuthErrSessionUnavailable
	AuthErrFrozen
	AuthErrUserUnavailable
)

// UserLayout 定义用户端 Redis 会话键值格式。
var UserLayout = session.Layout{
	KeyPrefix:   "user:session:",
	TokenPrefix: "RT_",
	ExactFields: []string{"uid"},
}

// StoredSession 保存在 Redis `user:session:<sid>` 中的精简用户会话载荷。
type StoredSession struct {
	UID    session.ExactID `json:"uid"`
	OpenID string          `json:"openid"`
}

// Account 表示登录成功后的用户主键及是否为首次开户标记。
type Account struct {
	ID    uint64
	IsNew bool
}

// WalletSummary 表示用户个人资料内联钱包汇总（分）。
type WalletSummary struct {
	Status         string `json:"status"`
	AvailableCents int64  `json:"available_cents"`
	FrozenCents    int64  `json:"frozen_cents"`
}

// Profile 表示 `/api/v1/user/profile` 返回的用户资料与权益汇总。
type Profile struct {
	UserID            string        `json:"user_id"`
	Nickname          string        `json:"nickname"`
	AvatarURL         string        `json:"avatar_url"`
	Phone             string        `json:"phone"`
	PhoneBound        bool          `json:"phone_bound"`
	RegisteredAt      time.Time     `json:"registered_at"`
	Wallet            WalletSummary `json:"wallet"`
	CouponUnusedCount int64         `json:"coupon_unused_count"`
}

// ValidPhone 校验中国大陆 11 位手机号格式（1[3-9]\d{9}）。
func ValidPhone(value string) bool {
	if len(value) != 11 {
		return false
	}
	if value[0] != '1' || value[1] < '3' || value[1] > '9' {
		return false
	}
	for i := 2; i < 11; i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

// ValidNickname 校验并清理用户昵称（1–64 字符，不含控制符与 U+2028/U+2029）。
func ValidNickname(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	runes := len([]rune(trimmed))
	if runes < 1 || runes > 64 {
		return "", false
	}
	for _, r := range raw {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return "", false
		}
	}
	return trimmed, true
}

// BearerToken 提取标准 `Bearer <token>` 认证头中的令牌（忽略大小写前缀）。
func BearerToken(authHeader string) string {
	fields := strings.Fields(authHeader)
	if len(fields) == 2 && strings.EqualFold(fields[0], "bearer") {
		return fields[1]
	}
	return ""
}

// RequireUser 校验用户端 JWT、Redis 活跃会话与数据库账户启用状态。
func RequireUser(ctx context.Context, db *sql.DB, cache *goredis.Client, jwtSvc *token.Service, authHeader string) (uint64, AuthErrKind) {
	if db == nil || cache == nil || jwtSvc == nil {
		return 0, AuthErrUserUnavailable
	}
	userID, sid, ok := jwtSvc.Verify(BearerToken(authHeader), token.KindUser)
	if !ok {
		return 0, AuthErrInvalidToken
	}
	exists, err := UserLayout.Exists(ctx, cache, sid)
	if err != nil {
		return 0, AuthErrSessionUnavailable
	}
	if !exists {
		return 0, AuthErrExpired
	}
	active, err := IsActive(ctx, db, userID)
	if err != nil {
		return 0, AuthErrUserUnavailable
	}
	if !active {
		return 0, AuthErrFrozen
	}
	return userID, AuthErrNone
}

// Login 使用 OpenID 幂等登录或创建新用户与零余额钱包账户（遇锁冲突重试最多 5 次）。
func Login(ctx context.Context, db *sql.DB, openID, unionID string) (Account, error) {
	if openID == "" || len(openID) > 64 || len(unionID) > 64 {
		return Account{}, ErrIdentity
	}
	for attempt := 1; attempt <= 5; attempt++ {
		acc, err := loginOnce(ctx, db, openID, unionID)
		if err == nil {
			return acc, nil
		}
		var myErr *mysqldriver.MySQLError
		if !errors.As(err, &myErr) || (myErr.Number != 1205 && myErr.Number != 1213) {
			return Account{}, err
		}
		select {
		case <-ctx.Done():
			return Account{}, ctx.Err()
		case <-time.After(time.Duration(attempt*20) * time.Millisecond):
		}
	}
	return Account{}, ErrContended
}

func loginOnce(ctx context.Context, db *sql.DB, openID, unionID string) (Account, error) {
	openBytes := []byte(openID)
	var unionBytes any
	if unionID != "" {
		unionBytes = []byte(unionID)
	}
	if _, err := db.ExecContext(
		ctx,
		"INSERT INTO user_login_identity (openid) VALUES (?) ON DUPLICATE KEY UPDATE openid = openid",
		openBytes,
	); err != nil {
		return Account{}, err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return Account{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var locked []byte
	if err := tx.QueryRowContext(ctx, "SELECT openid FROM user_login_identity WHERE openid = ? FOR UPDATE", openBytes).Scan(&locked); err != nil {
		return Account{}, err
	}

	var id uint64
	var status string
	err = tx.QueryRowContext(
		ctx,
		"SELECT id, CAST(status AS CHAR) FROM `user` WHERE openid = ? AND deleted_at IS NULL ORDER BY id LIMIT 1 FOR UPDATE",
		openBytes,
	).Scan(&id, &status)
	var acc Account
	if err == nil {
		if status != "active" {
			return Account{}, ErrFrozen
		}
		if _, err := tx.ExecContext(ctx, "UPDATE `user` SET last_login_at = UTC_TIMESTAMP(3) WHERE id = ?", id); err != nil {
			return Account{}, err
		}
		acc = Account{ID: id, IsNew: false}
	} else if errors.Is(err, sql.ErrNoRows) {
		newID, err := idgen.Next(ctx, tx)
		if err != nil {
			return Account{}, err
		}
		if _, err := tx.ExecContext(
			ctx,
			"INSERT INTO `user` (id, openid, unionid, last_login_at) VALUES (?, ?, ?, UTC_TIMESTAMP(3))",
			newID, openBytes, unionBytes,
		); err != nil {
			return Account{}, err
		}
		if _, err := tx.ExecContext(
			ctx,
			"INSERT INTO wallet_account (user_id, balance_cents, frozen_cents, status) VALUES (?, 0, 0, 'active')",
			newID,
		); err != nil {
			return Account{}, err
		}
		acc = Account{ID: newID, IsNew: true}
	} else {
		return Account{}, err
	}

	if err := tx.Commit(); err != nil {
		return Account{}, err
	}
	return acc, nil
}

// IsActive 检查未删除用户是否处于启用状态。
func IsActive(ctx context.Context, db *sql.DB, id uint64) (bool, error) {
	var status string
	err := db.QueryRowContext(
		ctx,
		"SELECT CAST(status AS CHAR) FROM `user` WHERE id = ? AND deleted_at IS NULL",
		id,
	).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return status == "active", nil
}

// SetNickname 锁定有效用户行并更新昵称。
func SetNickname(ctx context.Context, db *sql.DB, id uint64, nickname string) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockActiveUser(ctx, tx, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE `user` SET nickname = ? WHERE id = ?", nickname, id); err != nil {
		return err
	}
	return tx.Commit()
}

// BindPhone 绑定或解绑用户手机号（phone 为 nil 时清除绑定）。
func BindPhone(ctx context.Context, db *sql.DB, id uint64, phone *string) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockActiveUser(ctx, tx, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE `user` SET phone = ? WHERE id = ?", phone, id); err != nil {
		if mysql.IsUniqueViolation(err) {
			return ErrPhoneTaken
		}
		return err
	}
	return tx.Commit()
}

func lockActiveUser(ctx context.Context, tx *sql.Tx, id uint64) error {
	var hit uint64
	err := tx.QueryRowContext(
		ctx,
		"SELECT id FROM `user` WHERE id = ? AND status = 'active' AND deleted_at IS NULL FOR UPDATE",
		id,
	).Scan(&hit)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrFrozen
	}
	return err
}

// LoadProfile 读取当前用户个人资料、钱包余量与未使用优惠券数。
func LoadProfile(ctx context.Context, db *sql.DB, id uint64) (*Profile, error) {
	var nickname, avatarURL, phone sql.NullString
	var firstSeen time.Time
	var balance, frozen int64
	var walletStatus string
	var couponUnused int64

	err := db.QueryRowContext(
		ctx,
		`SELECT u.nickname, u.avatar_url, u.phone, u.first_seen_at, w.balance_cents, w.frozen_cents,
		 CAST(w.status AS CHAR) AS wallet_status,
		 (SELECT COUNT(*) FROM coupon_grant g WHERE g.user_id = u.id AND g.status = 'unused'
		   AND g.expired_at > UTC_TIMESTAMP(3) AND g.deleted_at IS NULL) AS coupon_unused_count
		 FROM `+"`user`"+` u JOIN wallet_account w ON w.user_id = u.id AND w.deleted_at IS NULL
		 WHERE u.id = ? AND u.status = 'active' AND u.deleted_at IS NULL LIMIT 1`,
		id,
	).Scan(&nickname, &avatarURL, &phone, &firstSeen, &balance, &frozen, &walletStatus, &couponUnused)
	if err != nil {
		return nil, err
	}
	p := phone.String
	return &Profile{
		UserID:       strconvFormat(id),
		Nickname:     nickname.String,
		AvatarURL:    avatarURL.String,
		Phone:        p,
		PhoneBound:   p != "",
		RegisteredAt: firstSeen.UTC(),
		Wallet: WalletSummary{
			Status:         walletStatus,
			AvailableCents: balance - frozen,
			FrozenCents:    frozen,
		},
		CouponUnusedCount: couponUnused,
	}, nil
}

func strconvFormat(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
