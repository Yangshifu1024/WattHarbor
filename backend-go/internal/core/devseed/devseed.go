// Package devseed 提供本地开发与验收环境的幂等示例数据写入与清理，沿用原 dev_seed 数据模型与冻结快照契约。
package devseed

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"wattharbor/internal/core/charging"
	"wattharbor/internal/core/dbtime"
	"wattharbor/internal/core/pricing"
	"wattharbor/internal/core/snowflake"
	"wattharbor/internal/platform/mysql"
)

//go:embed users.json
var demoUsersJSON []byte

const (
	demoStationName   = "demo_示例站点-望京SOHO"
	demoDeviceID      = "demo_DC589-0001"
	demoTemplateName  = "demo_完整充电方案"
	demoOpenIDPattern = "demo!_%"
)

// Options 描述 `central dev-seed` 命令的运行参数。
type Options struct {
	DatabaseURL string
	MySQLCAPath string
	Clean       bool
	BaselineNow string
}

type demoUser struct {
	OpenID    string      `json:"openid"`
	Nickname  *string     `json:"nickname"`
	Phone     *string     `json:"phone"`
	Gender    string      `json:"gender"`
	Status    string      `json:"status"`
	Balance   int64       `json:"balance"`
	Frozen    int64       `json:"frozen"`
	Faults    uint8       `json:"faults"`
	DaysAgo   int64       `json:"days_ago"`
	LoginDays *int64      `json:"login_days"`
	Orders    []demoOrder `json:"orders"`
}

type demoOrder struct {
	DaysAgo        int64   `json:"days_ago"`
	BusinessStatus string  `json:"business_status"`
	PaymentStatus  *string `json:"payment_status"`
	Wh             uint32  `json:"wh"`
	Cents          int64   `json:"cents"`
}

// Run 按选项清理或幂等重建 Central 开发示例数据。
func Run(ctx context.Context, opts Options) error {
	if strings.TrimSpace(opts.DatabaseURL) == "" {
		return fmt.Errorf("缺少 DATABASE_URL_CENTRAL")
	}
	db, err := mysql.Connect(ctx, opts.DatabaseURL, opts.MySQLCAPath, mysql.DefaultPoolLimits(), mysql.IsolationReadCommitted)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// 两次造数共用现有序列行锁，防止并发清理刚提交的示例关联。
	var seqID uint64
	if err := tx.QueryRowContext(ctx, "SELECT id FROM snowflake_state WHERE id=1 FOR UPDATE").Scan(&seqID); err != nil {
		return fmt.Errorf("锁定 snowflake_state 失败: %w", err)
	}
	if err := removeDemoData(ctx, tx); err != nil {
		return fmt.Errorf("删除开发示例失败: %w", err)
	}
	if opts.Clean {
		if err := tx.Commit(); err != nil {
			return err
		}
		fmt.Println("示例数据已清理")
		return nil
	}

	users, err := loadDemoUsers()
	if err != nil {
		return err
	}
	now := fixtureTime(opts.BaselineNow)
	site, err := seedSiteAndPricing(ctx, tx)
	if err != nil {
		return fmt.Errorf("创建示例站点、设备和方案失败: %w", err)
	}

	bjZone := time.FixedZone("Asia/Shanghai", 8*3600)
	orderCount := 0
	for index, u := range users {
		first := now.Add(-time.Duration(u.DaysAgo) * 24 * time.Hour)
		var lastLogin any
		if u.LoginDays != nil {
			lastLogin = dbtime.FormatMySQLParam(now.Add(-time.Duration(*u.LoginDays) * 24 * time.Hour))
		}
		uid, err := snowflake.Next(ctx, tx)
		if err != nil {
			return err
		}
		firstStr := dbtime.FormatMySQLParam(first)
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO user(id,openid,nickname,phone,gender,status,first_seen_at,last_login_at,created_at)
			 VALUES (?,?,?,?,?,?,?,?,?)`,
			uid, u.OpenID, u.Nickname, u.Phone, u.Gender, u.Status, firstStr, lastLogin, firstStr,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO wallet_account(user_id,balance_cents,frozen_cents,status,created_at)
			 VALUES (?,?,?,'active',?)`,
			uid, u.Balance, u.Frozen, firstStr,
		); err != nil {
			return err
		}

		for _, ord := range u.Orders {
			created := now.Add(-time.Duration(ord.DaysAgo)*24*time.Hour - time.Duration(index)*time.Second)
			stamp := created.In(bjZone).Format("20060102150405")
			orderNo := fmt.Sprintf("C%s%s01", stamp, demoDeviceID)
			if err := site.seedOrder(ctx, tx, uid, u.OpenID, ord, created, orderNo); err != nil {
				return fmt.Errorf("创建示例订单失败: %w", err)
			}
			orderCount++
		}

		faultSpecs := []struct {
			kind   string
			status string
		}{
			{kind: "mechanical", status: "open"},
			{kind: "communication", status: "dispatched"},
			{kind: "electrical", status: "fixed"},
		}
		limit := int(u.Faults)
		if limit > len(faultSpecs) {
			limit = len(faultSpecs)
		}
		for i := 0; i < limit; i++ {
			desc := fmt.Sprintf("示例报障单 #%d：扫码后无法启动充电", i+1)
			faultAt := dbtime.FormatMySQLParam(first.Add(time.Duration(i+1) * 24 * time.Hour))
			if _, err := tx.ExecContext(
				ctx,
				`INSERT INTO device_fault_report(device_id,user_id,report_source,fault_type,description,status,created_at)
				 VALUES (?,?,'user',?,?,?,?)`,
				demoDeviceID, uid, faultSpecs[i].kind, desc, faultSpecs[i].status, faultAt,
			); err != nil {
				return err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	fmt.Printf("示例数据写入完成：%d 位充电用户、%d 笔订单、1 个站点、1 台设备\n", len(users), orderCount)
	fmt.Println("清理命令：central dev-seed --clean")
	return nil
}

func loadDemoUsers() ([]demoUser, error) {
	var users []demoUser
	if err := json.Unmarshal(demoUsersJSON, &users); err != nil {
		return nil, fmt.Errorf("解析内置 users.json 失败: %w", err)
	}
	return users, nil
}

func fixtureTime(raw string) time.Time {
	trimmed := strings.TrimSpace(raw)
	if trimmed != "" {
		parsed, err := time.Parse(time.RFC3339Nano, trimmed)
		if err == nil {
			return parsed.UTC()
		}
		fmt.Fprintf(os.Stderr, "BASELINE_NOW 格式无效，已回退到当前时间：%v\n", err)
	}
	return time.Now().UTC()
}

func removeDemoData(ctx context.Context, tx *sql.Tx) error {
	deletes := []struct {
		query string
		arg   string
	}{
		{"DELETE FROM charge_fee_receipt WHERE charge_order_id IN (SELECT id FROM charge_order WHERE device_id=?)", demoDeviceID},
		{"DELETE FROM charge_order_pricing WHERE charge_order_id IN (SELECT id FROM charge_order WHERE device_id=?)", demoDeviceID},
		{"DELETE FROM payment_order WHERE user_id IN (SELECT id FROM user WHERE openid LIKE ? ESCAPE '!')", demoOpenIDPattern},
		{"DELETE FROM charge_payment_intent WHERE openid LIKE ? ESCAPE '!'", demoOpenIDPattern},
		{"DELETE FROM device_fault_report WHERE device_id=?", demoDeviceID},
		{"DELETE FROM charge_order WHERE device_id=?", demoDeviceID},
		{"DELETE FROM coupon_grant WHERE user_id IN (SELECT id FROM user WHERE openid LIKE ? ESCAPE '!')", demoOpenIDPattern},
		{"DELETE FROM wallet_account WHERE user_id IN (SELECT id FROM user WHERE openid LIKE ? ESCAPE '!')", demoOpenIDPattern},
		{"DELETE FROM user WHERE openid LIKE ? ESCAPE '!'", demoOpenIDPattern},
		{"DELETE FROM pricing_rule WHERE station_id IN (SELECT id FROM station WHERE name=?)", demoStationName},
		{"DELETE FROM pricing_template WHERE name=?", demoTemplateName},
		{"DELETE FROM device_meta WHERE device_id=?", demoDeviceID},
		{"DELETE FROM station WHERE name=?", demoStationName},
	}
	for _, item := range deletes {
		if _, err := tx.ExecContext(ctx, item.query, item.arg); err != nil {
			return err
		}
	}
	return nil
}

type seededSite struct {
	id   uint64
	rule uint64
}

func buildDemoScheme() (pricing.Scheme, string, error) {
	scheme := pricing.Scheme{
		Name:   demoTemplateName,
		Remark: "开发示例，设备能力需实测核验后才能启动",
		Amount: &pricing.Amount{
			Algorithm: pricing.Mode("server_realtime_power"),
			Periods: []pricing.Period{
				{
					EndMinute: 1440,
					Tiers: []pricing.Tier{
						{MaxWatts: 200, ElectricCents: 80, ServiceCents: 40},
						{MaxWatts: 9990, ElectricCents: 160, ServiceCents: 80},
					},
				},
			},
		},
		Energy: &pricing.Energy{ElectricCents: 80, ServiceCents: 20},
		Packages: []pricing.Package{
			{ID: 1, Name: "3元金额", Mode: "amount", PriceCents: 300},
			{ID: 2, Name: "120分钟", Mode: "duration", PriceCents: 200, Minutes: 120},
			{ID: 3, Name: "3度", Mode: "energy", PriceCents: 300, KWh: 3},
		},
		Card: pricing.CardPolicy{PackageID: 2, MaxMinutes: 600},
		Display: pricing.Display{
			ShowEnergy:   true,
			ShowPower:    true,
			ShowFeeSplit: true,
			FeeSplitInl:  true,
			ShowFeeOnEnd: true,
			ShowMethod:   true,
		},
	}
	scheme.Normalize()
	if err := scheme.ValidateInput(); err != nil {
		return pricing.Scheme{}, "", err
	}
	spec, err := pricing.FirstPackageSpec(&scheme)
	if err != nil {
		return pricing.Scheme{}, "", err
	}
	return scheme, spec, nil
}

func buildHistoricalScheme(priceCents int64, minutes uint16) (pricing.Scheme, string, error) {
	scheme := pricing.Scheme{
		Name: "demo_历史时长方案",
		Packages: []pricing.Package{
			{ID: 1, Name: fmt.Sprintf("%d分钟", minutes), Mode: "duration", PriceCents: priceCents, Minutes: minutes},
		},
		Display: pricing.Display{
			ShowEnergy:   true,
			ShowPower:    true,
			ShowFeeSplit: true,
			FeeSplitInl:  true,
			ShowFeeOnEnd: true,
			ShowMethod:   true,
		},
	}
	scheme.Normalize()
	if err := scheme.ValidateInput(); err != nil {
		return pricing.Scheme{}, "", err
	}
	spec, err := pricing.FirstPackageSpec(&scheme)
	if err != nil {
		return pricing.Scheme{}, "", err
	}
	return scheme, spec, nil
}

func seedSiteAndPricing(ctx context.Context, tx *sql.Tx) (*seededSite, error) {
	res, err := tx.ExecContext(
		ctx,
		`INSERT INTO station(name,address,longitude,latitude,contact_phone,status)
		 VALUES (?,'北京市朝阳区望京SOHO T1 楼 B1',116.48100000,39.99600000,'010-88880000','active')`,
		demoStationName,
	)
	if err != nil {
		return nil, err
	}
	sid, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	stationID := uint64(sid)

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO device_meta(device_id,station_id,model,serial_no,status,charge_mode,protocol_adapter)
		 VALUES (?,?,'DC589 8路充电桩',?,'enabled','server_energy','dc589')`,
		demoDeviceID, stationID, demoDeviceID,
	); err != nil {
		return nil, err
	}

	scheme, snapshot, err := buildDemoScheme()
	if err != nil {
		return nil, err
	}
	displayBytes, err := json.Marshal(scheme.Display)
	if err != nil {
		return nil, err
	}

	tplRes, err := tx.ExecContext(
		ctx,
		`INSERT INTO pricing_template(name,spec_json,display_json,status,version) VALUES (?,?,?,'active',1)`,
		demoTemplateName, snapshot, string(displayBytes),
	)
	if err != nil {
		return nil, err
	}
	tid, err := tplRes.LastInsertId()
	if err != nil {
		return nil, err
	}

	ruleRes, err := tx.ExecContext(
		ctx,
		`INSERT INTO pricing_rule(name,station_id,template_id,spec_json,status,version,channel)
		 VALUES (?,?,?,?,'active',1,'default')`,
		demoTemplateName, stationID, uint64(tid), snapshot,
	)
	if err != nil {
		return nil, err
	}
	rid, err := ruleRes.LastInsertId()
	if err != nil {
		return nil, err
	}

	return &seededSite{id: stationID, rule: uint64(rid)}, nil
}

func (s *seededSite) seedOrder(
	ctx context.Context,
	tx *sql.Tx,
	userID uint64,
	openid string,
	ord demoOrder,
	created time.Time,
	orderNo string,
) error {
	var endedPtr *time.Time
	var endedParam any
	if ord.BusinessStatus == "completed" {
		e := created.Add(time.Hour)
		endedPtr = &e
		endedParam = dbtime.FormatMySQLParam(e)
	}
	var totalParam, electricParam, serviceParam any
	if ord.Cents > 0 {
		totalParam = ord.Cents
		electricParam = int64(0)
		serviceParam = ord.Cents
	}
	month := created.UTC().Format("2006-01-02")
	monthStart := month[:8] + "01"
	quantity := fmt.Sprintf("%d.%04d", ord.Wh/1000, (ord.Wh%1000)*10)

	payStatus := "paid"
	if ord.BusinessStatus == "cancelled" {
		payStatus = "pending"
	}
	if ord.PaymentStatus != nil {
		payStatus = *ord.PaymentStatus
	}
	createdStr := dbtime.FormatMySQLParam(created)

	ordRes, err := tx.ExecContext(
		ctx,
		`INSERT INTO charge_order(order_no,user_id,device_id,port_no,business_status,payment_status,started_at,ended_at,charged_kwh,
		 charged_seconds,electric_cents,service_cents,total_cents,created_month,created_at)
		 VALUES (?,?,?,1,?,?,?,?,?,3600,?,?,?,?,?)`,
		orderNo, userID, demoDeviceID, ord.BusinessStatus, payStatus, createdStr, endedParam, quantity,
		electricParam, serviceParam, totalParam, monthStart, createdStr,
	)
	if err != nil {
		return err
	}
	oid, err := ordRes.LastInsertId()
	if err != nil {
		return err
	}
	orderID := uint64(oid)

	var priceCents, paidCents, refundedCents int64
	var minutes uint16
	var pStatus string
	switch payStatus {
	case "pending":
		priceCents, minutes, paidCents, refundedCents, pStatus = 200, 60, 0, 0, "closed"
	case "partial_refunded":
		priceCents, minutes, paidCents, refundedCents, pStatus = ord.Cents*2, 120, ord.Cents*2, ord.Cents, "partial_refunded"
	case "refunded":
		t := int64(200)
		if ord.Cents > 0 {
			t = ord.Cents
		}
		priceCents, minutes, paidCents, refundedCents, pStatus = t, 60, t, t, "refunded"
	default:
		t := int64(200)
		if ord.Cents > 0 {
			t = ord.Cents
		}
		priceCents, minutes, paidCents, refundedCents, pStatus = t, 60, t, 0, "paid"
	}

	paySeq, err := snowflake.Next(ctx, tx)
	if err != nil {
		return err
	}
	merchantNo := fmt.Sprintf("P%d", paySeq)
	payRes, err := tx.ExecContext(
		ctx,
		`INSERT INTO payment_order(order_no,biz_type,biz_id,user_id,pay_method,total_cents,
		 paid_cents,refunded_cents,status,created_month) VALUES (?,'charge',?,?,'balance',?,?,?,?,?)`,
		merchantNo, orderID, userID, priceCents, paidCents, refundedCents, pStatus, monthStart,
	)
	if err != nil {
		return err
	}
	pid, err := payRes.LastInsertId()
	if err != nil {
		return err
	}
	paymentID := uint64(pid)

	portCode := fmt.Sprintf("%s:1", demoDeviceID)
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE charge_order SET payment_order_id=?,charge_mode=0,charge_quantity=?,port_code=?
		 WHERE id=? AND created_month=?`,
		paymentID, minutes, portCode, orderID, monthStart,
	); err != nil {
		return err
	}

	histScheme, specJSON, err := buildHistoricalScheme(priceCents, minutes)
	if err != nil {
		return err
	}
	offers, err := histScheme.Offers(s.rule, s.id, "")
	if err != nil || len(offers) == 0 {
		return fmt.Errorf("构造历史计费套餐失败: %v", err)
	}
	offer := offers[0]
	ruleObj := map[string]any{
		"rule_id":    s.rule,
		"station_id": s.id,
		"version":    1,
		"spec":       json.RawMessage(specJSON),
	}
	snapshotBytes, err := json.Marshal(map[string]any{
		"rule":  ruleObj,
		"offer": offer,
	})
	if err != nil {
		return err
	}
	snapshotStr := string(snapshotBytes)
	intentID := uuid.NewString()
	intentStatus := "paid"
	if pStatus == "closed" {
		intentStatus = "closed"
	}
	expiresStr := dbtime.FormatMySQLParam(created.Add(15 * time.Minute))

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO charge_payment_intent(intent_id,client_request_id,merchant_order_no,payment_order_id,user_id,
		 openid,device_id,port_no,port_code,station_id,pricing_rule_id,pricing_rule_version,pricing_snapshot,
		 estimated_kwh,estimated_minutes,electric_cents,service_cents,total_cents,charge_mode,charge_quantity,
		 status,expires_at,paid_at,created_at,charge_order_id,offer_id)
		 VALUES (?,?,?,?,?,?,?,1,?,?,?,1,?,'0.000',?,0,?,?,0,?,?,?,?,?,?,?)`,
		intentID, uuid.NewString(), merchantNo, paymentID, userID,
		openid, demoDeviceID, portCode, s.id, s.rule, snapshotStr,
		minutes, priceCents, priceCents, minutes,
		intentStatus, expiresStr, createdStr, createdStr, orderID, offer.ID,
	); err != nil {
		return err
	}

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO charge_order_pricing(charge_order_id,payment_intent_id,user_id,port_code,pricing_snapshot)
		 VALUES (?,?,?,?,?)`,
		orderID, intentID, userID, portCode, snapshotStr,
	); err != nil {
		return err
	}

	if endedPtr != nil {
		meter := pricing.Meter{
			StartedAt:      created.UTC(),
			EndedAt:        endedPtr.UTC(),
			ChargedWh:      ord.Wh,
			ChargedSeconds: 3600,
			Segments:       []pricing.MeterSegment{},
			ReviewRequired: false,
		}
		fee, err := pricing.PriceScheme(histScheme, offer, meter)
		if err != nil {
			return err
		}
		calcNo := charging.CalculationNumber(orderNo, orderID)
		rawFee, err := json.Marshal(fee)
		if err != nil {
			return err
		}
		var receipt map[string]any
		if err := json.Unmarshal(rawFee, &receipt); err != nil {
			return err
		}
		receipt["calculation_no"] = calcNo
		receipt["source"] = map[string]any{
			"charge_order_id": orderID,
			"order_no":        orderNo,
			"user_id":         userID,
			"rule":            ruleObj,
			"offer":           offer,
			"meter":           meter,
		}
		receiptBytes, err := json.Marshal(receipt)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO charge_fee_receipt(charge_order_id,calculation_no,result_json,shortfall_cents)
			 VALUES (?,?,?,0)`,
			orderID, calcNo, string(receiptBytes),
		); err != nil {
			return err
		}
	}
	return nil
}
