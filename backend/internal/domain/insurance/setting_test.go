package insurance

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"go.laravel.com/db"
	_ "modernc.org/sqlite"

	"wattharbor/internal/platform/mysql"
)

func openInsuranceTestDB(t *testing.T) (context.Context, *sql.DB) {
	t.Helper()
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	for _, ddl := range []string{
		`CREATE TABLE station (
			id INTEGER PRIMARY KEY,
			insurance_enabled INTEGER NOT NULL DEFAULT 1,
			deleted_at TEXT NULL
		)`,
		`CREATE TABLE insurance_setting (
			id INTEGER PRIMARY KEY,
			enabled INTEGER NOT NULL DEFAULT 0,
			payout_cents INTEGER NOT NULL DEFAULT 500000,
			updated_by INTEGER NULL,
			created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`INSERT INTO insurance_setting (id, enabled, payout_cents) VALUES (1, 0, 200000)`,
		`INSERT INTO station (id, insurance_enabled) VALUES (10, 1), (11, 0)`,
	} {
		if _, err := sqlDB.Exec(ddl); err != nil {
			t.Fatalf("初始化测试表失败: %v", err)
		}
	}

	ldb, err := mysql.WrapLaravelDB(sqlDB, db.SQLite)
	if err != nil {
		t.Fatalf("WrapLaravelDB 失败: %v", err)
	}
	return mysql.AttachContext(context.Background(), ldb), sqlDB
}

func boolPtr(v bool) *bool    { return &v }
func int64Ptr(v int64) *int64 { return &v }

func TestGlobalAndEffectivePolicy(t *testing.T) {
	ctx, sqlDB := openInsuranceTestDB(t)

	got, err := ReadGlobal(ctx, sqlDB)
	if err != nil || got.Enabled || got.PayoutCents != DefaultPayoutCents {
		t.Fatalf("默认全局配置不符: got=%+v err=%v", got, err)
	}

	// 全局关闭时即使站点开启，生效策略也必须关闭。
	eff10, err := ReadEffectivePolicyCtx(ctx, 10)
	if err != nil || eff10.Enabled || eff10.PayoutCents != 0 {
		t.Fatalf("全局关闭时生效策略应关闭: eff=%+v err=%v", eff10, err)
	}

	// 校验非法参数拒绝。
	if _, _, err := UpdateGlobalCtx(ctx, 7, UpdateInsuranceSettingRequest{Enabled: boolPtr(true), PayoutCents: int64Ptr(0)}); !errors.Is(err, ErrInvalidSetting) {
		t.Fatalf("0 赔付上限应返回 ErrInvalidSetting，实际: %v", err)
	}
	if _, _, err := UpdateGlobalCtx(ctx, 7, UpdateInsuranceSettingRequest{Enabled: boolPtr(true), PayoutCents: int64Ptr(MaxPayoutCents + 1)}); !errors.Is(err, ErrInvalidSetting) {
		t.Fatalf("超限赔付上限应返回 ErrInvalidSetting，实际: %v", err)
	}

	before, after, err := UpdateGlobalCtx(ctx, 7, UpdateInsuranceSettingRequest{
		Enabled:     boolPtr(true),
		PayoutCents: int64Ptr(600_000),
	})
	if err != nil {
		t.Fatalf("更新全局保险配置失败: %v", err)
	}
	if before.Enabled || before.PayoutCents != DefaultPayoutCents {
		t.Fatalf("before 快照不符: %+v", before)
	}
	if !after.Enabled || after.PayoutCents != 600_000 || after.UpdatedBy == nil || *after.UpdatedBy != 7 {
		t.Fatalf("after 快照不符: %+v", after)
	}

	// 全局开启后：站点 10 开启生效，站点 11 关闭不生效。
	eff10, err = ReadEffectivePolicyCtx(ctx, 10)
	if err != nil || !eff10.Enabled || eff10.PayoutCents != 600_000 {
		t.Fatalf("站点 10 应生效 600000 分: eff=%+v err=%v", eff10, err)
	}
	eff11, err := ReadEffectivePolicyCtx(ctx, 11)
	if err != nil || eff11.Enabled || eff11.PayoutCents != 0 {
		t.Fatalf("站点 11 应关闭生效策略: eff=%+v err=%v", eff11, err)
	}
}
