package charging_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/domain/charging"
	"wattharbor/internal/domain/device"
	"wattharbor/internal/domain/export"
	"wattharbor/internal/domain/feedback"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/domain/invoice"
	"wattharbor/internal/domain/payment"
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
		now := time.Now().UTC().Truncate(time.Millisecond)
		save := func(table string, values db.Values) uint64 {
			t.Helper()
			id, err := db.Table(table).InsertGetID(ctx, values)
			if err != nil {
				t.Fatalf("插入 %s 夹具失败: %v", table, err)
			}
			return uint64(id)
		}
		save("admin_user", db.Values{"id": actorID, "username": "issue79-" + uuid.NewString(), "password_hash": "fixture"})
		save("admin_data_scope", db.Values{"admin_user_id": actorID, "scope_type": "station", "scope_id": station, "created_by": actorID})
		save("admin_data_scope", db.Values{"admin_user_id": actorID, "scope_type": "vendor", "scope_id": vendor, "created_by": actorID})
		restricted, err := scope.LockCtx(ctx, actorID)
		if err != nil {
			t.Fatal(err)
		}
		save("user", db.Values{"id": userID, "openid": []byte(uuid.NewString()), "created_at": now})
		for _, site := range []uint64{station, station + 1, station + 2} {
			save("station", db.Values{"id": site, "name": "issue79-" + strconv.FormatUint(site, 10), "longitude": 0, "latitude": 0})
		}
		for _, entry := range []struct {
			actor uint64
			kind  string
			value uint64
		}{{actorID + 1, "station", station}, {actorID + 2, "vendor", vendor}} {
			save("admin_user", db.Values{"id": entry.actor, "username": "issue79-" + uuid.NewString(), "password_hash": "fixture"})
			save("admin_data_scope", db.Values{"admin_user_id": entry.actor, "scope_type": entry.kind, "scope_id": entry.value, "created_by": actorID})
		}
		stationOnly, err := scope.ReadCtx(ctx, actorID+1)
		if err != nil {
			return err
		}
		vendorOnly, err := scope.ReadCtx(ctx, actorID+2)
		if err != nil {
			return err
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
		var allOrderIDs, stationOrderIDs, balanceOrderIDs []uint64
		createdAt := now
		for index, item := range all {
			key := uuid.NewString()
			orderNo, deviceID := "C"+key, "I57-D-"+key
			site := item.station
			if site == 0 {
				site = station
			}
			save("device_meta", db.Values{"device_id": deviceID, "vendor_id": item.vendor, "station_id": site})
			save("alert_event", db.Values{"device_id": deviceID, "metric": "device_fault"})
			orderID := save("charge_order", db.Values{
				"order_no": orderNo, "user_id": userID, "device_id": deviceID, "port_no": 1,
				"business_status": "completed", "payment_status": "paid", "created_at": createdAt, "discount_cents": 10,
			})
			allOrderIDs = append(allOrderIDs, orderID)
			if item.station == station && item.owner == userID && !item.wrongDevice {
				stationOrderIDs = append(stationOrderIDs, orderID)
			}
			payMethod := "wechat"
			if index%2 != 0 {
				payMethod = "balance"
				balanceOrderIDs = append(balanceOrderIDs, orderID)
			}
			payID := save("payment_order", db.Values{
				"order_no": "P" + key, "biz_type": "charge", "biz_id": orderID, "user_id": userID,
				"pay_method": payMethod, "status": "paid", "total_cents": 100, "paid_cents": 100, "refunded_cents": 30,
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

			feedbackID := save("feedback", db.Values{
				"user_id": userID, "order_id": orderID, "device_id": deviceID, "category": "rating", "rating": 4,
			})
			invoiceNo := "I79" + key
			save("invoice_request", db.Values{"invoice_no": invoiceNo, "user_id": userID, "biz_type": "charge",
				"biz_id": orderID, "total_cents": 100, "invoice_type": "normal", "title": invoiceNo})
			refundNo := "R79" + key
			save("refund_record", db.Values{"refund_no": refundNo, "payment_order_id": payID, "user_id": userID,
				"biz_type": "charge", "biz_id": orderID, "refund_cents": 10, "status": "rejected"})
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
				n := int64(0)
				if visible {
					n = 1
				}
				page := paging.Page{Number: 1, Size: 10}
				if pays, total, err := payment.ViewList(ctx, pool, page, payment.ViewFilter{OrderNo: "P" + key, DataScope: ds}); err != nil || total != n || int64(len(pays)) != n {
					t.Fatalf("%s 支付单列表总数 %d，期望 %d，错误 %v", item.name, total, n, err)
				}
				if invoices, total, err := invoice.ListAdmin(ctx, pool, invoice.AdminListRequest{Page: page, Keyword: invoiceNo, DataScope: ds}); err != nil || total != n || int64(len(invoices)) != n {
					t.Fatalf("%s 发票列表总数 %d，期望 %d，错误 %v", item.name, total, n, err)
				}
				if refunds, total, err := refund.ListAdmin(ctx, pool, page, "", refundNo, "", 0, ds); err != nil || total != n || int64(len(refunds)) != n {
					t.Fatalf("%s 退款列表总数 %d，期望 %d，错误 %v", item.name, total, n, err)
				}
				replies, _, err := feedback.ListAdmin(ctx, pool, page, "", "", ds)
				got := slices.ContainsFunc(replies, func(reply feedback.Stored) bool { return reply.ID == strconv.FormatUint(feedbackID, 10) })
				if err != nil || got != visible {
					t.Fatalf("%s 反馈列表匹配=%t，期望 %t，错误 %v", item.name, got, visible, err)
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
		// 夹具创建时间相同，跨页必须按主键降序。逐页覆盖满页、尾页与超出总数的页码。
		for _, tc := range []struct {
			name   string
			filter charging.AdminOrderFilters
			ids    []uint64
		}{
			{"时间范围", charging.AdminOrderFilters{}, allOrderIDs},
			{"站点", charging.AdminOrderFilters{StationID: new(station)}, stationOrderIDs},
			{"启动来源", charging.AdminOrderFilters{StartSource: "balance"}, balanceOrderIDs},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tc.filter.StartedFrom, tc.filter.StartedTo = &createdAt, &createdAt
				slices.Reverse(tc.ids)
				const size = 2
				for offset := 0; offset < len(tc.ids)+size; offset += size {
					want := tc.ids[min(offset, len(tc.ids)):min(offset+size, len(tc.ids))]
					page := paging.Page{Number: uint32(offset/size + 1), Size: size}
					orders, total, err := charging.ListAdminOrders(ctx, pool, nil, page, tc.filter, scope.DataScope{Unrestricted: true})
					var got []uint64
					for _, order := range orders {
						got = append(got, order.OrderID)
					}
					if err != nil || total != int64(len(tc.ids)) || !slices.Equal(want, got) {
						t.Fatalf("第 %d 页得到 %v，总计 %d，预期 %v，总计 %d，错误 %v", page.Number, got, total, want, len(tc.ids), err)
					}
				}
			})
		}
		for _, check := range []struct {
			name                              string
			ds                                scope.DataScope
			orders, stations, devices, alerts int64
		}{
			{"站点", stationOnly, 2, 1, 5, 5}, {"厂商", vendorOnly, 5, 2, 5, 5}, {"交集", restricted, 1, 1, 4, 4},
		} {
			metrics, err := charging.GetDashboardMetrics(ctx, pool, now, check.ds)
			if err != nil || metrics.TodayOrders != check.orders || metrics.StationCount != check.stations ||
				metrics.DeviceCount != check.devices || metrics.ActiveAlerts != check.alerts || metrics.TotalUsers != 1 || metrics.NewUsers != 1 {
				t.Fatalf("%s看板聚合不符: %+v，错误 %v", check.name, metrics, err)
			}
			stations, _ := export.FindResource("stations")
			records, err := export.QueryRecordsCtx(ctx, stations, check.ds, nil, nil)
			if err != nil || int64(len(records)) != check.stations || slices.ContainsFunc(records, func(row []string) bool { return row[0] == "issue79-17003" }) {
				t.Fatalf("%s站点导出范围不符: %v，错误 %v", check.name, records, err)
			}
		}
		batches := []string{`[{"station_id":17001,"vendor_id":17002}]`,
			`[{"station_id":17001,"vendor_id":17002},{"station_id":17001,"vendor_id":17003}]`,
			`[{"vendor_id":17002}]`, `[{"station_id":17001}]`}
		for i, raw := range batches {
			if err := db.Table("device_import").Insert(ctx, db.Values{"import_id": "issue79-" + strconv.Itoa(i), "actor_id": actorID, "request_json": raw}); err != nil {
				return err
			}
		}
		page := paging.Page{Number: 1, Size: 100}
		imports, total, err := device.ListImports(ctx, pool, page, "", restricted)
		if err != nil || total != 1 || len(imports) != 1 || imports[0].ImportID != "issue79-0" {
			t.Fatalf("只有全部目标符合站点和厂商的批次可见，实际 %v，总数 %d，错误 %v", imports, total, err)
		}
		// 同库的清理测试会并发创建导出任务，按本次夹具前缀核对可见范围。
		taskPrefix := "EXP79-" + uuid.NewString()[:8] + "-"
		for _, owner := range []uint64{actorID, actorID + 1} {
			save("export_task", db.Values{"task_no": taskPrefix + strconv.FormatUint(owner, 10), "resource": "stations",
				"requested_by": owner, "file_format": "csv", "row_count": 7, "filter_json": `{"station":17001}`})
		}
		for _, profile := range []identity.AdminProfile{
			{ID: actorID, Permissions: []string{string(rbac.PermExportCreate)}},
			{ID: actorID, Permissions: []string{string(rbac.PermAdminUserRead)}},
			{ID: actorID + 3, Permissions: []string{string(rbac.PermAdminUserRead)}},
		} {
			tasks, count, err := export.ListTasks(ctx, pool, page, "", taskPrefix, &profile)
			want := int64(1)
			if profile.ID != actorID {
				want = 2
			}
			if err != nil || count != want || int64(len(tasks)) != want || (want == 1 && tasks[0].RequestedBy != actorID) {
				t.Fatalf("导出任务元数据范围不符: %v，总数 %d，错误 %v", tasks, count, err)
			}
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
