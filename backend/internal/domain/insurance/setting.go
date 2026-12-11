// Package insurance 提供平台全局与站点级充电保险（安心保障）生效策略读写与管理更新能力。
package insurance

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/platform/mysql"
)

const (
	// GlobalSettingID 为全局保险配置表单例主键。
	GlobalSettingID uint8 = 1
	// DefaultPayoutCents 为迁移初始化的平台最高赔付上限（分），即 2000 元。
	DefaultPayoutCents int64 = 200_000
	// MaxPayoutCents 为管理端可配置的最高赔付上限（分），即 100 万元。
	MaxPayoutCents int64 = 100_000_000
)

var (
	// ErrInvalidSetting 表示全局保险配置入参无效（开关缺失或赔付上限不在合法区间）。
	ErrInvalidSetting = errors.New("充电保险配置无效：请确认开关状态并填写 0.01～1000000 元的赔付上限")
)

// InsuranceSettingEntity 表示平台全局充电保险配置模型及审计快照。
type InsuranceSettingEntity struct {
	Enabled     bool       `json:"enabled" db:"enabled"`
	PayoutCents int64      `json:"payout_cents" db:"payout_cents"`
	UpdatedBy   *uint64    `json:"updated_by,omitempty" db:"updated_by"`
	UpdatedAt   *time.Time `json:"updated_at,omitempty" db:"updated_at"`
}

// InsuranceSettingReply 描述全局充电保险配置的只读与更新接口响应。
type InsuranceSettingReply = InsuranceSettingEntity

// PolicyEntity 表示站点当前对用户生效的充电保险策略（全局开关 AND 站点开关）。
// 未开启时 Enabled 为 false 且 PayoutCents 统一归零。
type PolicyEntity struct {
	Enabled     bool  `json:"enabled"`
	PayoutCents int64 `json:"payout_cents"`
}

// UpdateInsuranceSettingRequest 是管理后台更新平台全局充电保险配置的请求体。
type UpdateInsuranceSettingRequest struct {
	Enabled     *bool  `json:"enabled"`
	PayoutCents *int64 `json:"payout_cents"`
}

// Validate 校验并规范化全局保险配置更新入参；非闭合区间返回 ErrInvalidSetting。
func (r UpdateInsuranceSettingRequest) Validate() (bool, int64, error) {
	if r.Enabled == nil || r.PayoutCents == nil {
		return false, 0, ErrInvalidSetting
	}
	if *r.PayoutCents <= 0 || *r.PayoutCents > MaxPayoutCents {
		return false, 0, ErrInvalidSetting
	}
	return *r.Enabled, *r.PayoutCents, nil
}

type settingScanEntity struct {
	Enabled     bool          `db:"enabled"`
	PayoutCents int64         `db:"payout_cents"`
	UpdatedBy   sql.NullInt64 `db:"updated_by"`
	UpdatedAt   any           `db:"updated_at"`
}

func (s settingScanEntity) toSetting() InsuranceSettingEntity {
	var updatedBy *uint64
	if s.UpdatedBy.Valid && s.UpdatedBy.Int64 > 0 {
		v := uint64(s.UpdatedBy.Int64)
		updatedBy = &v
	}
	return InsuranceSettingEntity{
		Enabled:     s.Enabled,
		PayoutCents: s.PayoutCents,
		UpdatedBy:   updatedBy,
		UpdatedAt:   parseOptionalUTCTime(s.UpdatedAt),
	}
}

func parseOptionalUTCTime(raw any) *time.Time {
	if raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case time.Time:
		if v.IsZero() {
			return nil
		}
		t := v.UTC()
		return &t
	case *time.Time:
		if v == nil || v.IsZero() {
			return nil
		}
		t := v.UTC()
		return &t
	case []byte:
		return parseOptionalUTCTime(string(v))
	case string:
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05"} {
			if parsed, err := time.ParseInLocation(layout, v, time.UTC); err == nil {
				t := parsed.UTC()
				return &t
			}
		}
		return nil
	default:
		return nil
	}
}

// ReadGlobal 读取平台全局充电保险配置。
func ReadGlobal(ctx context.Context, sqlDB *sql.DB) (InsuranceSettingReply, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return InsuranceSettingReply{}, err
		}
	}
	return ReadGlobalCtx(ctx)
}

// ReadGlobalCtx 在 ctx 携带的数据库连接中读取全局充电保险配置；缺行时 fail-closed 返回关闭态。
func ReadGlobalCtx(ctx context.Context) (InsuranceSettingReply, error) {
	row, err := db.Table("insurance_setting").
		Select("enabled", "payout_cents", "updated_by", "updated_at").
		WhereEq("id", GlobalSettingID).
		First[settingScanEntity](ctx)
	if db.IsNotFound(err) {
		return InsuranceSettingReply{
			Enabled:     false,
			PayoutCents: DefaultPayoutCents,
		}, nil
	}
	if err != nil {
		return InsuranceSettingReply{}, err
	}
	return row.toSetting(), nil
}

// ReadEffectivePolicy 读取站点当前生效的充电保险策略（全局总开关 && 站点开关）。
func ReadEffectivePolicy(ctx context.Context, sqlDB *sql.DB, stationID uint64) (PolicyEntity, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return PolicyEntity{}, err
		}
	}
	return ReadEffectivePolicyCtx(ctx, stationID)
}

// ReadEffectivePolicyCtx 读取站点当前生效的投保策略（全局总开关 && 站点开关）。
// 仅在调用方需要按当前真实配置报价/冻结或渲染可选套餐时使用。
func ReadEffectivePolicyCtx(ctx context.Context, stationID uint64) (PolicyEntity, error) {
	global, err := ReadGlobalCtx(ctx)
	if err != nil {
		return PolicyEntity{}, err
	}
	if !global.Enabled || stationID == 0 {
		return PolicyEntity{}, nil
	}
	stationEnabled, err := db.Table("station").
		WhereEq("id", stationID).
		WhereNull("deleted_at").
		Value[bool](ctx, "insurance_enabled")
	if db.IsNotFound(err) {
		return PolicyEntity{}, nil
	}
	if err != nil {
		return PolicyEntity{}, err
	}
	if !stationEnabled {
		return PolicyEntity{}, nil
	}
	return PolicyEntity{
		Enabled:     true,
		PayoutCents: global.PayoutCents,
	}, nil
}

// UpdateGlobalCtx 在 ctx 事务内加锁并更新全局充电保险配置，返回更新前后快照供审计日志记录。
func UpdateGlobalCtx(ctx context.Context, actorID uint64, req UpdateInsuranceSettingRequest) (InsuranceSettingEntity, InsuranceSettingEntity, error) {
	enabled, payoutCents, err := req.Validate()
	if err != nil {
		return InsuranceSettingEntity{}, InsuranceSettingEntity{}, err
	}
	row, err := db.Table("insurance_setting").
		Select("enabled", "payout_cents", "updated_by", "updated_at").
		WhereEq("id", GlobalSettingID).
		LockForUpdate().
		First[settingScanEntity](ctx)
	var before InsuranceSettingEntity
	if db.IsNotFound(err) {
		before = InsuranceSettingEntity{Enabled: false, PayoutCents: DefaultPayoutCents}
		if err := db.Table("insurance_setting").Insert(ctx, db.Values{
			"id":           GlobalSettingID,
			"enabled":      enabled,
			"payout_cents": payoutCents,
			"updated_by":   actorID,
		}); err != nil {
			return InsuranceSettingEntity{}, InsuranceSettingEntity{}, err
		}
	} else if err != nil {
		return InsuranceSettingEntity{}, InsuranceSettingEntity{}, err
	} else {
		before = row.toSetting()
		if _, err := db.Table("insurance_setting").
			WhereEq("id", GlobalSettingID).
			Update(ctx, db.Values{
				"enabled":      enabled,
				"payout_cents": payoutCents,
				"updated_by":   actorID,
			}); err != nil {
			return InsuranceSettingEntity{}, InsuranceSettingEntity{}, err
		}
	}

	after, err := ReadGlobalCtx(ctx)
	if err != nil {
		return InsuranceSettingEntity{}, InsuranceSettingEntity{}, err
	}
	return before, after, nil
}
