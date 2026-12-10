package fault

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

func TestDispatchAssigneeIDPreservesPrecision(t *testing.T) {
	for _, raw := range []string{`9007199254740993`, `"9007199254740993"`} {
		var id DispatchAssigneeID
		if err := json.Unmarshal([]byte(raw), &id); err != nil || id != 9007199254740993 {
			t.Fatalf("派单账号编号未精确读取，raw=%s id=%d err=%v", raw, id, err)
		}
	}
}

func TestListAssigneesIntegration(t *testing.T) {
	url := os.Getenv("TEST_MYSQL_URL")
	if url == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过报修候选人真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sqlDB, err := mysql.Connect(ctx, url, mysql.DefaultPoolLimits(), mysql.IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sqlDB.Close() }()
	conn, err := mysql.WrapLaravelDB(sqlDB, db.MySQL)
	if err != nil {
		t.Fatal(err)
	}
	prefix := uuid.NewString()
	ctx = mysql.AttachContext(ctx, conn)
	rollback := errors.New("回滚报修候选人测试夹具")
	err = db.Transaction(ctx, func(ctx context.Context) error {
		insert := func(table string, values db.Values) uint64 {
			t.Helper()
			id, err := db.Table(table).InsertGetID(ctx, values)
			if err != nil {
				t.Fatalf("写入 %s 夹具失败: %v", table, err)
			}
			return uint64(id)
		}
		admin := func(suffix, role, status string, name *string) uint64 {
			t.Helper()
			roleID, err := db.Table("role").WhereEq("active_code", role).Value[uint64](ctx, "id")
			if err != nil {
				t.Fatal(err)
			}
			return insert("admin_user", db.Values{
				"username": prefix + suffix, "password_hash": "本地测试占位符", "role_id": roleID, "status": status, "display_name": name,
			})
		}
		limit := func(id uint64, typ string, scopedID int) {
			insert("admin_data_scope", db.Values{"admin_user_id": id, "scope_type": typ, "scope_id": scopedID, "created_by": id})
		}
		label := "巡检小组"
		dispatcher := admin("-dispatcher", "customer_cs", "active", nil)
		valid := admin("-valid", "customer_cs", "active", &label)
		other := admin("-other", "customer_cs", "active", nil)
		disabled := admin("-disabled", "customer_cs", "disabled", nil)
		withoutResolve := admin("-ops", "customer_ops", "active", nil)
		limit(dispatcher, "station", 11001)
		limit(valid, "station", 11001)
		limit(valid, "station", 11002)
		limit(valid, "vendor", 11003)
		limit(other, "station", 11001)
		limit(other, "vendor", 11004)
		insert("device_meta", db.Values{"device_id": prefix, "station_id": 11001, "vendor_id": 11003})
		report := insert("device_fault_report", db.Values{"device_id": prefix, "fault_type": "other"})
		foreignReport := insert("device_fault_report", db.Values{"device_id": prefix + "-unknown", "fault_type": "other"})

		rows, err := ListAssignees(ctx, sqlDB, dispatcher, report)
		if err != nil {
			t.Fatal(err)
		}
		has := func(id uint64) bool {
			return slices.ContainsFunc(rows, func(row AssigneeReply) bool { return row.ID == strconv.FormatUint(id, 10) })
		}
		if !has(dispatcher) || !has(valid) || has(other) || has(disabled) || has(withoutResolve) {
			t.Fatalf("候选名单未按有效状态、角色及站点与厂商限制过滤: %+v", rows)
		}
		if _, err := ListAssignees(ctx, sqlDB, dispatcher, foreignReport); !db.IsNotFound(err) {
			t.Fatalf("不得读取范围外报修的候选名单: %v", err)
		}
		if err := DispatchApply(ctx, sqlDB, audit.Actor{ID: dispatcher}, report, prefix, DispatchRequest{AssignedTo: DispatchAssigneeID(valid)}); err != nil {
			t.Fatalf("候选人应可接单: %v", err)
		}
		reports, _, err := ListAdmin(ctx, sqlDB, dispatcher, paging.Page{Number: 1, Size: 20}, "dispatched", "")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(reports, func(item AdminReport) bool {
			return item.ID == strconv.FormatUint(report, 10) && item.AssigneeName != nil && *item.AssigneeName == label
		}) {
			t.Fatalf("报修列表缺少指派人名称: %+v", reports)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("测试事务异常: %v", err)
	}
	left, err := db.Table("device_fault_report").WhereEq("device_id", prefix).Count(ctx)
	if err != nil || left != 0 {
		t.Fatalf("报修夹具回滚失败: count=%d err=%v", left, err)
	}
}
