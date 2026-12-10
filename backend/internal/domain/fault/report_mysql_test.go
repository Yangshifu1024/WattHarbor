package fault

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/platform/mysql"
)

func TestUserReportPreservesPortAndStartsUnassignedMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过报修真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	pool, err := mysql.Connect(ctx, dsn, mysql.DefaultPoolLimits(), mysql.IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	ctx, err = mysql.EnsureContext(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	rollback := errors.New("回滚用户报修夹具")
	err = db.Transaction(ctx, func(ctx context.Context) error {
		deviceID := "issue87-" + uuid.NewString()
		if err := db.Table("device").Insert(ctx, db.Values{"device_id": deviceID, "vendor_id": 1, "port_count": 2}); err != nil {
			return err
		}
		const user uint64 = 9007199254741087
		for _, problem := range []Submission{
			{DeviceID: deviceID, PortNo: 255, FaultType: "other"},
			{DeviceID: deviceID, PortNo: 3, FaultType: "other"},
			{DeviceID: deviceID, PortNo: 1, FaultType: "other", Images: []string{"http://example.com/test.png"}},
		} {
			if _, err := SaveUserReport(ctx, pool, user, problem); err == nil {
				t.Fatalf("无效端口或图片应拒绝: %+v", problem)
			} else {
				var invalid InputErr
				if !errors.As(err, &invalid) {
					t.Fatalf("应返回输入错误: %v", err)
				}
			}
		}
		id, err := SaveUserReport(ctx, pool, user, Submission{DeviceID: deviceID, PortNo: 2, FaultType: "other",
			Images: []string{"https://example.com/test.png"}})
		if err != nil {
			return err
		}
		report, err := db.Table("device_fault_report").WhereEq("id", id).Value[uint8](ctx, "port_no")
		if err != nil || report != 2 {
			t.Fatalf("应保留端口 2，实际 %d，错误 %v", report, err)
		}
		type reportEventEntity struct {
			Actor      uint64        `db:"actor_id"`
			AssignedTo sql.NullInt64 `db:"assigned_to"`
		}
		first, err := db.SelectOne[reportEventEntity](ctx,
			"SELECT actor_id,assigned_to FROM device_fault_report_event WHERE report_id=? AND event_type='reported'", id)
		if err != nil || first.Actor != user || first.AssignedTo.Valid {
			t.Fatalf("首条记录应保留发起用户且未派单: %+v %v", first, err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
}
