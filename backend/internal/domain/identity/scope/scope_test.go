package scope

import (
	"context"
	"database/sql"
	"reflect"
	"testing"

	"go.laravel.com/db"
	"go.laravel.com/model"
	_ "modernc.org/sqlite"

	"wattharbor/internal/platform/mysql"
)

func TestScopeAllowAndRestrictSQL(t *testing.T) {
	full := DataScope{Unrestricted: true}
	if !full.AllowsStation(99) || !full.AllowsVendor(88) {
		t.Fatal("无限制作用域应放行所有站点与厂商")
	}
	sqlFrag, args := full.RestrictStations("s.id")
	if sqlFrag != "" || len(args) != 0 {
		t.Fatalf("无限制作用域不应生成过滤条件: %q %v", sqlFrag, args)
	}

	restricted := DataScope{stations: []uint64{10, 20}, vendors: []uint64{30}}
	sID, vID, otherV := uint64(10), uint64(30), uint64(31)
	if !restricted.AllowsDevice(&sID, &vID) {
		t.Fatal("命中站点和厂商范围应放行")
	}
	if restricted.AllowsDevice(&sID, &otherV) || restricted.AllowsDevice(nil, &vID) {
		t.Fatal("未命中站点或厂商范围应拦截")
	}
	clause, cArgs := restricted.RestrictStations("d.station_id")
	if clause != " AND d.station_id IN (?, ?)" || !reflect.DeepEqual(cArgs, []any{uint64(10), uint64(20)}) {
		t.Fatalf("IN 条件异常: %q %v", clause, cArgs)
	}
}

func TestReadCtxLockCtxAndApplyHelpers(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	if _, err := sqlDB.Exec(`
		CREATE TABLE admin_data_scope (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			admin_user_id INTEGER NOT NULL,
			scope_type TEXT NOT NULL,
			scope_id INTEGER NOT NULL,
			created_by INTEGER NOT NULL DEFAULT 1,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
		INSERT INTO admin_data_scope (admin_user_id, scope_type, scope_id) VALUES
			(7, 'station', 10),
			(7, 'station', 20),
			(7, 'vendor', 30);
	`); err != nil {
		t.Fatalf("建表及造数失败: %v", err)
	}

	ldb, err := mysql.WrapLaravelDB(sqlDB, db.SQLite)
	if err != nil {
		t.Fatalf("WrapLaravelDB 失败: %v", err)
	}
	ctx := mysql.AttachContext(context.Background(), ldb)

	ds, err := ReadCtx(ctx, 7)
	if err != nil {
		t.Fatalf("ReadCtx 失败: %v", err)
	}
	if ds.Unrestricted || !reflect.DeepEqual(ds.StationIDs(), []uint64{10, 20}) || !reflect.DeepEqual(ds.VendorIDs(), []uint64{30}) {
		t.Fatalf("ReadCtx 结果异常: %+v", ds)
	}

	var locked DataScope
	if err := db.Transaction(ctx, func(txCtx context.Context) error {
		var err error
		locked, err = LockCtx(txCtx, 7)
		return err
	}); err != nil {
		t.Fatalf("LockCtx 失败: %v", err)
	}
	if !reflect.DeepEqual(locked.StationIDs(), []uint64{10, 20}) {
		t.Fatalf("LockCtx 结果异常: %+v", locked)
	}

	unrestricted, err := ReadCtx(ctx, 999)
	if err != nil || !unrestricted.Unrestricted {
		t.Fatalf("空范围应返回 Unrestricted=true: ds=%+v err=%v", unrestricted, err)
	}

	baseQ := db.Table("station")
	if got := unrestricted.ApplyQuery(baseQ, "id"); got != baseQ {
		t.Fatal("无限制作用域 ApplyQuery 应原样返回查询")
	}
	_, args, err := ds.ApplyDevicesQuery(db.Table("device_meta"), "d").ToSQL(ctx)
	if err != nil || !reflect.DeepEqual(args, []any{uint64(10), uint64(20), uint64(30)}) {
		t.Fatalf("ApplyDevicesQuery SQL 参数异常: args=%v err=%v", args, err)
	}

	mQ := ApplyModel(ds, model.Query[DataScopeEntity](), "scope_id")
	_, mArgs, err := mQ.ToSQL(ctx)
	if err != nil || !reflect.DeepEqual(mArgs, []any{uint64(10), uint64(20)}) {
		t.Fatalf("ApplyModel SQL 参数异常: args=%v err=%v", mArgs, err)
	}
}
