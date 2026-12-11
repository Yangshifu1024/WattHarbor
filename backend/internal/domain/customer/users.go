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
	"go.laravel.com/db"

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
func RequireUser(ctx context.Context, sqlDB *sql.DB, cache *goredis.Client, jwtSvc *token.Service, authHeader string) (uint64, AuthErrKind) {
	if (!mysql.HasDB(ctx) && sqlDB == nil) || cache == nil || jwtSvc == nil {
		return 0, AuthErrUserUnavailable
	}
	userID, sid, ok := jwtSvc.Verify(BearerToken(authHeader), token.KindUser)
	if !ok {
		return 0, AuthErrInvalidToken
	}
	// 键存在不够：会话体里的 uid 必须与 JWT sub 一致，避免只凭 sid 放行。
	// Redis 故障保持不可用，不退回只信任 JWT。
	record, found, err := session.Read[StoredSession](ctx, UserLayout, cache, sid)
	if err != nil {
		return 0, AuthErrSessionUnavailable
	}
	if !found {
		return 0, AuthErrExpired
	}
	if uint64(record.UID) != userID {
		return 0, AuthErrInvalidToken
	}
	active, err := IsActive(ctx, sqlDB, userID)
	if err != nil {
		return 0, AuthErrUserUnavailable
	}
	if !active {
		return 0, AuthErrFrozen
	}
	return userID, AuthErrNone
}

type userLoginEntity struct {
	ID     uint64 `db:"id"`
	Status string `db:"status"`
}

func (userLoginEntity) TableName() string { return "user" }

type userProfileEntity struct {
	Nickname          *string   `db:"nickname"`
	AvatarURL         *string   `db:"avatar_url"`
	Phone             *string   `db:"phone"`
	FirstSeenAt       time.Time `db:"first_seen_at"`
	BalanceCents      int64     `db:"balance_cents"`
	FrozenCents       int64     `db:"frozen_cents"`
	WalletStatus      string    `db:"wallet_status"`
	CouponUnusedCount int64     `db:"coupon_unused_count"`
}

func (userProfileEntity) TableName() string { return "user" }

// Login 使用 OpenID 幂等登录或创建新用户与零余额钱包账户（遇锁冲突重试最多 5 次）。
func Login(ctx context.Context, sqlDB *sql.DB, openID, unionID string) (Account, error) {
	if openID == "" || len(openID) > 64 || len(unionID) > 64 {
		return Account{}, ErrIdentity
	}
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return Account{}, err
		}
	}
	for attempt := 1; attempt <= 5; attempt++ {
		acc, err := loginOnce(ctx, openID, unionID)
		if err == nil {
			return acc, nil
		}
		var myErr *mysqldriver.MySQLError
		failure := db.FailureOf(err)
		if failure != db.Deadlock && failure != db.LockTimeout &&
			(!errors.As(err, &myErr) || (myErr.Number != 1205 && myErr.Number != 1213)) {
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

func loginOnce(ctx context.Context, openID, unionID string) (Account, error) {
	openBytes := []byte(openID)
	var unionBytes any
	if unionID != "" {
		unionBytes = []byte(unionID)
	}
	if _, err := db.Table("user_login_identity").InsertOrIgnore(ctx, db.Values{
		"openid": openBytes,
	}); err != nil {
		return Account{}, err
	}
	return db.TransactionValue(ctx, func(ctx context.Context) (Account, error) {
		if _, err := db.Table("user_login_identity").
			Select("openid").
			WhereEq("openid", openBytes).
			LockForUpdate().
			First[[]byte](ctx); err != nil {
			return Account{}, err
		}

		u, err := db.Table("user").
			Select("id").
			SelectRaw("CAST(status AS CHAR) AS status").
			WhereEq("openid", openBytes).
			WhereNull("deleted_at").
			OrderBy("id").
			Limit(1).
			LockForUpdate().
			First[userLoginEntity](ctx)
		if err == nil {
			if u.Status != "active" {
				return Account{}, ErrFrozen
			}
			if _, err := db.Table("user").
				WhereEq("id", u.ID).
				Update(ctx, db.Values{"last_login_at": db.Raw("UTC_TIMESTAMP(3)")}); err != nil {
				return Account{}, err
			}
			return Account{ID: u.ID, IsNew: false}, nil
		}
		if !db.IsNotFound(err) {
			return Account{}, err
		}

		newID, err := idgen.NextCtx(ctx)
		if err != nil {
			return Account{}, err
		}
		if err := db.Table("user").Insert(ctx, db.Values{
			"id":            newID,
			"openid":        openBytes,
			"unionid":       unionBytes,
			"last_login_at": db.Raw("UTC_TIMESTAMP(3)"),
		}); err != nil {
			return Account{}, err
		}
		if err := db.Table("wallet_account").Insert(ctx, db.Values{
			"user_id":       newID,
			"balance_cents": 0,
			"frozen_cents":  0,
			"status":        "active",
		}); err != nil {
			return Account{}, err
		}
		return Account{ID: newID, IsNew: true}, nil
	})
}

// IsActive 检查未删除用户是否处于启用状态。
func IsActive(ctx context.Context, sqlDB *sql.DB, id uint64) (bool, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return false, err
		}
	}
	status, err := db.Table("user").
		SelectRaw("CAST(status AS CHAR) AS status").
		WhereEq("id", id).
		WhereNull("deleted_at").
		First[string](ctx)
	if db.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return status == "active", nil
}

// SetNickname 锁定有效用户行并更新昵称。
func SetNickname(ctx context.Context, sqlDB *sql.DB, id uint64, nickname string) error {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return err
		}
	}
	return db.Transaction(ctx, func(ctx context.Context) error {
		if err := lockActiveUserCtx(ctx, id); err != nil {
			return err
		}
		_, err := db.Table("user").
			WhereEq("id", id).
			Update(ctx, db.Values{"nickname": nickname})
		return err
	})
}

// BindPhone 绑定或解绑用户手机号（phone 为 nil 时清除绑定）。
func BindPhone(ctx context.Context, sqlDB *sql.DB, id uint64, phone *string) error {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return err
		}
	}
	return db.Transaction(ctx, func(ctx context.Context) error {
		if err := lockActiveUserCtx(ctx, id); err != nil {
			return err
		}
		if _, err := db.Table("user").
			WhereEq("id", id).
			Update(ctx, db.Values{"phone": phone}); err != nil {
			if mysql.IsUniqueViolation(err) {
				return ErrPhoneTaken
			}
			return err
		}
		return nil
	})
}

func lockActiveUserCtx(ctx context.Context, id uint64) error {
	_, err := db.Table("user").
		Select("id").
		WhereEq("id", id).
		WhereEq("status", "active").
		WhereNull("deleted_at").
		LockForUpdate().
		First[uint64](ctx)
	if db.IsNotFound(err) {
		return ErrFrozen
	}
	return err
}

// LoadProfile 读取当前用户个人资料、钱包余量与未使用优惠券数。
func LoadProfile(ctx context.Context, sqlDB *sql.DB, id uint64) (*Profile, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, err
		}
	}
	row, err := db.Table("user as u").
		JoinOn("wallet_account as w", func(q *db.Query) *db.Query {
			return q.WhereColumn("w.user_id", "=", "u.id").WhereNull("w.deleted_at")
		}).
		Select("u.nickname", "u.avatar_url", "u.phone", "u.first_seen_at", "w.balance_cents", "w.frozen_cents").
		SelectRaw("CAST(w.status AS CHAR) AS wallet_status").
		SelectRaw(`(SELECT COUNT(*) FROM coupon_grant g WHERE g.user_id = u.id AND g.status = 'unused'
		   AND g.expired_at > UTC_TIMESTAMP(3) AND g.deleted_at IS NULL) AS coupon_unused_count`).
		WhereEq("u.id", id).
		WhereEq("u.status", "active").
		WhereNull("u.deleted_at").
		First[userProfileEntity](ctx)
	if err != nil {
		return nil, err
	}
	var nick, avatar, phone string
	if row.Nickname != nil {
		nick = *row.Nickname
	}
	if row.AvatarURL != nil {
		avatar = *row.AvatarURL
	}
	if row.Phone != nil {
		phone = *row.Phone
	}
	return &Profile{
		UserID:       strconvFormat(id),
		Nickname:     nick,
		AvatarURL:    avatar,
		Phone:        phone,
		PhoneBound:   phone != "",
		RegisteredAt: row.FirstSeenAt.UTC(),
		Wallet: WalletSummary{
			Status:         row.WalletStatus,
			AvailableCents: row.BalanceCents - row.FrozenCents,
			FrozenCents:    row.FrozenCents,
		},
		CouponUnusedCount: row.CouponUnusedCount,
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
