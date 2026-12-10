package charging_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/domain/charging"
	"wattharbor/internal/domain/export"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/domain/refund"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

func TestOrderDataScopeAcrossReadsExportsAndRefunds(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过订单范围真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := mysql.Connect(ctx, dsn, mysql.DefaultPoolLimits(), mysql.IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	ldb, err := mysql.WrapLaravelDB(pool, db.MySQL)
	if err != nil {
		t.Fatal(err)
	}
	ctx = mysql.AttachContext(ctx, ldb)
	rollback := errors.New("回滚订单范围夹具")
	err = db.Transaction(ctx, func(ctx context.Context) error {
		const (
			userID  uint64 = 918507155613548777
			actorID uint64 = 918507155613548778
			station uint64 = 17001
			vendor  uint64 = 17002
		)
		save := func(table string, values db.Values) uint64 {
			t.Helper()
			id, err := db.Table(table).InsertGetID(ctx, values)
			if err != nil {
				t.Fatalf("插入 %s 夹具失败: %v", table, err)
			}
			return uint64(id)
		}
		save("admin_data_scope", db.Values{"admin_user_id": actorID, "scope_type": "station", "scope_id": station, "created_by": actorID})
		save("admin_data_scope", db.Values{"admin_user_id": actorID, "scope_type": "vendor", "scope_id": vendor, "created_by": actorID})
		restricted, err := scope.LockCtx(ctx, actorID)
		if err != nil {
			t.Fatal(err)
		}

		type fixture struct {
			name        string
			station     uint64
			vendor      uint64
			owner       uint64
			visible     bool
			wrongDevice bool
		}
		all := []fixture{
			{name: "正确归属", station: station, vendor: vendor, owner: userID, visible: true},
			{name: "站点越界", station: station + 1, vendor: vendor, owner: userID},
			{name: "厂商越界", station: station, vendor: vendor + 1, owner: userID},
			{name: "支付意向用户不符", station: station, vendor: vendor, owner: userID + 1},
			{name: "支付意向设备不符", station: station, vendor: vendor, owner: userID, wrongDevice: true},
			{name: "历史订单无意向", vendor: vendor, owner: userID},
		}
		res, ok := export.FindResource("orders")
		if !ok {
			t.Fatal("订单导出资源未注册")
		}
		for _, item := range all {
			key := uuid.NewString()
			orderNo, deviceID := "C"+key, "I57-D-"+key
			save("device_meta", db.Values{"device_id": deviceID, "vendor_id": item.vendor, "station_id": station})
			orderID := save("charge_order", db.Values{
				"order_no": orderNo, "user_id": userID, "device_id": deviceID, "port_no": 1,
				"business_status": "completed", "payment_status": "paid", "discount_cents": 10,
			})
			payID := save("payment_order", db.Values{
				"order_no": "P" + key, "biz_type": "charge", "biz_id": orderID, "user_id": userID,
				"pay_method": "wechat", "status": "paid", "total_cents": 100, "paid_cents": 100, "refunded_cents": 30,
			})
			if _, err := db.Table("charge_order").WhereEq("id", orderID).
				Update(ctx, db.Values{"payment_order_id": payID}); err != nil {
				t.Fatal(err)
			}
			if item.station > 0 {
				intentDevice := deviceID
				if item.wrongDevice {
					intentDevice = "UNMATCHED-" + key
				}
				if err := db.Table("charge_payment_intent").Insert(ctx, db.Values{
					"intent_id": key, "client_request_id": uuid.NewString(), "merchant_order_no": "M" + key,
					"payment_order_id": payID, "user_id": item.owner, "openid": []byte("test"), "device_id": intentDevice,
					"port_no": 1, "port_code": deviceID, "station_id": item.station, "pricing_rule_id": 1,
					"pricing_rule_version": 1, "pricing_snapshot": "{}", "estimated_kwh": 1, "estimated_minutes": 5,
					"electric_cents": 100, "service_cents": 0, "total_cents": 100, "charge_mode": 1,
					"charge_quantity": 1, "status": "paid", "expires_at": time.Now().UTC(),
					"charge_order_id": orderID,
				}); err != nil {
					t.Fatal(err)
				}
			}

			signedAt := time.Date(2026, 12, 10, 16, 0, 0, 0, time.UTC)
			billNo := "B" + key
			save("charge_bill", db.Values{"bill_no": billNo, "charge_order_id": orderID, "payment_order_id": payID,
				"user_id": userID, "device_id": deviceID, "port_no": 1, "issued_at": signedAt, "total_cents": 100, "refund_cents": 5})

			for _, ds := range []scope.DataScope{restricted, {Unrestricted: true}} {
				visible := ds.Unrestricted || item.visible
				orders, total, err := charging.ListAdminOrders(ctx, pool, nil, paging.Page{Number: 1, Size: 10},
					charging.AdminOrderFilters{OrderNo: orderNo}, ds)
				if err != nil || (len(orders) == 1 && total == 1) != visible {
					t.Fatalf("%s 订单列表范围不符: total=%d items=%+v err=%v", item.name, total, orders, err)
				}
				start, end := signedAt, signedAt.Add(time.Hour)
				billReq := charging.AdminBillRequest{Page: paging.Page{Number: 1, Size: 10}, Number: orderNo,
					From: &start, To: &end, DataScope: ds}
				bills, count, err := charging.ListAdminBills(ctx, pool, billReq)
				if err != nil || (visible && (len(bills) != 1 || count != 1 || bills[0].BillNo != billNo ||
					bills[0].DiscountCents != 10 || bills[0].RefundCents != 30)) ||
					(!visible && (len(bills) != 0 || count != 0)) {
					t.Fatalf("%s 账单可见性错误: bills=%+v count=%d err=%v", item.name, bills, count, err)
				}
				billReq.From, billReq.To = nil, &signedAt
				bills, count, err = charging.ListAdminBills(ctx, pool, billReq)
				if err != nil || count != 0 || len(bills) != 0 {
					t.Fatalf("签发时间上界应排除等于上界的账单: %v %d %v", bills, count, err)
				}

				_, err = charging.GetAdminOrderDetail(ctx, pool, nil, orderID, nil, ds)
				assertOrderScope(t, item.name+"详情", visible, err)
				_, err = charging.GetAdminOrderTimeline(ctx, pool, orderID, ds)
				assertOrderScope(t, item.name+"时间线", visible, err)
				_, err = refund.ListForOrder(ctx, pool, orderID, ds)
				assertOrderScope(t, item.name+"退款列表", visible, err)
				records, err := export.QueryRecordsCtx(ctx, res, ds, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				found := slices.ContainsFunc(records, func(row []string) bool { return len(row) != 0 && row[0] == orderNo })
				if found != visible {
					t.Fatalf("%s 导出与列表范围不同: 导出含记录=%v 列表可见=%v", item.name, found, visible)
				}
			}

			if !item.visible {
				_, err := charging.GetAdminOrderProcess(ctx, pool, nil, orderID, 0, 1, restricted)
				assertOrderScope(t, item.name+"曲线数据", false, err)
			}
			_, err := refund.CreateManualCtx(ctx, actorID, orderID,
				refund.ManualRequest{RequestID: uuid.NewString(), AmountCents: 50, Reason: "订单范围真库测试"}, restricted)
			assertOrderScope(t, item.name+"退款创建", item.visible, err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("订单范围夹具事务异常: %v", err)
	}
}

func assertOrderScope(t *testing.T, endpoint string, visible bool, err error) {
	t.Helper()
	if (visible && err != nil) || (!visible && !errors.Is(err, sql.ErrNoRows)) {
		t.Fatalf("%s 可见=%v，实际 %v", endpoint, visible, err)
	}
}
