// Package seed 提供本地开发与验收环境的幂等示例数据写入与清理，沿用原 dev_seed 数据模型与冻结快照契约。
package seed

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	laravel "go.laravel.com"
	"go.laravel.com/db"

	"wattharbor/internal/domain/charging"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/idgen"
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
		return fmt.Errorf("缺少 DATABASE_URL")
	}
	sqlDB, err := mysql.Connect(ctx, opts.DatabaseURL, mysql.DefaultPoolLimits(), mysql.IsolationReadCommitted)
	if err != nil {
		return err
	}
	defer func() { _ = sqlDB.Close() }()

	ctx, err = mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return err
	}
	return seedCtx(ctx, opts)
}

func seedCtx(ctx context.Context, opts Options) error {
	return db.Transaction(mysql.ReadCommitted(ctx), func(ctx context.Context) error {
		// 两次造数共用现有序列行锁，防止并发清理刚提交的示例关联。
		if _, err := db.Table("snowflake_state").WhereEq("id", 1).LockForUpdate().Value[uint64](ctx, "id"); err != nil {
			return fmt.Errorf("锁定 snowflake_state 失败: %w", err)
		}
		if err := removeDemoDataCtx(ctx); err != nil {
			return fmt.Errorf("删除开发示例失败: %w", err)
		}
		if opts.Clean {
			fmt.Println("示例数据已清理")
			return nil
		}

		users, err := loadDemoUsers()
		if err != nil {
			return err
		}
		now := fixtureTime(opts.BaselineNow)
		site, err := seedSiteAndPricingCtx(ctx)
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
			uid, err := idgen.NextCtx(ctx)
			if err != nil {
				return err
			}
			firstStr := dbtime.FormatMySQLParam(first)
			if err := db.Table("user").Insert(ctx, db.Values{
				"id":            uid,
				"openid":        u.OpenID,
				"nickname":      u.Nickname,
				"phone":         u.Phone,
				"gender":        u.Gender,
				"status":        u.Status,
				"first_seen_at": firstStr,
				"last_login_at": lastLogin,
				"created_at":    firstStr,
			}); err != nil {
				return err
			}
			if err := db.Table("wallet_account").Insert(ctx, db.Values{
				"user_id":       uid,
				"balance_cents": u.Balance,
				"frozen_cents":  u.Frozen,
				"status":        "active",
				"created_at":    firstStr,
			}); err != nil {
				return err
			}

			for _, ord := range u.Orders {
				created := now.Add(-time.Duration(ord.DaysAgo)*24*time.Hour - time.Duration(index)*time.Second)
				stamp := created.In(bjZone).Format("20060102150405")
				orderNo := fmt.Sprintf("C%s%s01", stamp, demoDeviceID)
				if err := site.seedOrderCtx(ctx, uid, u.OpenID, ord, created, orderNo); err != nil {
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
				if err := db.Table("device_fault_report").Insert(ctx, db.Values{
					"device_id":     demoDeviceID,
					"user_id":       uid,
					"report_source": "user",
					"fault_type":    faultSpecs[i].kind,
					"description":   desc,
					"status":        faultSpecs[i].status,
					"created_at":    faultAt,
				}); err != nil {
					return err
				}
			}
		}

		fmt.Printf("示例数据写入完成：%d 位充电用户、%d 笔订单、1 个站点、1 台设备\n", len(users), orderCount)
		fmt.Println("清理命令：central dev-seed --clean")
		return nil
	})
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

func removeDemoDataCtx(ctx context.Context) error {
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
		if _, err := db.Exec(ctx, item.query, item.arg); err != nil {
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
			{ID: 1, Name: "3元金额", Mode: "amount", PriceCents: 300, InsuranceFeeCents: 10},
			{ID: 2, Name: "120分钟", Mode: "duration", PriceCents: 200, InsuranceFeeCents: 20, Minutes: 120},
			{ID: 3, Name: "3度", Mode: "energy", PriceCents: 300, InsuranceFeeCents: 20, KWh: 3},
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

func seedSiteAndPricingCtx(ctx context.Context) (*seededSite, error) {
	sid, err := db.Table("station").InsertGetID(ctx, db.Values{
		"name":          demoStationName,
		"address":       "北京市朝阳区望京SOHO T1 楼 B1",
		"longitude":     116.48100000,
		"latitude":      39.99600000,
		"contact_phone": "010-88880000",
		"status":        "active",
	})
	if err != nil {
		return nil, err
	}
	stationID := uint64(sid)

	if err := db.Table("device_meta").Insert(ctx, db.Values{
		"device_id":        demoDeviceID,
		"station_id":       stationID,
		"model":            "DC589 8路充电桩",
		"serial_no":        demoDeviceID,
		"status":           "enabled",
		"charge_mode":      "server_energy",
		"protocol_adapter": "dc589",
	}); err != nil {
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

	tid, err := db.Table("pricing_template").InsertGetID(ctx, db.Values{
		"name":         demoTemplateName,
		"spec_json":    snapshot,
		"display_json": string(displayBytes),
		"status":       "active",
		"version":      1,
	})
	if err != nil {
		return nil, err
	}

	rid, err := db.Table("pricing_rule").InsertGetID(ctx, db.Values{
		"name":        demoTemplateName,
		"station_id":  stationID,
		"template_id": uint64(tid),
		"spec_json":   snapshot,
		"status":      "active",
		"version":     1,
		"channel":     "default",
	})
	if err != nil {
		return nil, err
	}

	return &seededSite{id: stationID, rule: uint64(rid)}, nil
}

func (s *seededSite) seedOrderCtx(
	ctx context.Context,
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
	quantity := fmt.Sprintf("%d.%04d", ord.Wh/1000, (ord.Wh%1000)*10)

	payStatus := "paid"
	if ord.BusinessStatus == "cancelled" {
		payStatus = "pending"
	}
	if ord.PaymentStatus != nil {
		payStatus = *ord.PaymentStatus
	}
	createdStr := dbtime.FormatMySQLParam(created)

	oid, err := db.Table("charge_order").InsertGetID(ctx, db.Values{
		"order_no":        orderNo,
		"user_id":         userID,
		"device_id":       demoDeviceID,
		"port_no":         1,
		"business_status": ord.BusinessStatus,
		"payment_status":  payStatus,
		"started_at":      createdStr,
		"ended_at":        endedParam,
		"charged_kwh":     quantity,
		"charged_seconds": 3600,
		"electric_cents":  electricParam,
		"service_cents":   serviceParam,
		"total_cents":     totalParam,
		"created_at":      createdStr,
	})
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

	paySeq, err := idgen.NextCtx(ctx)
	if err != nil {
		return err
	}
	merchantNo := fmt.Sprintf("P%d", paySeq)
	pid, err := db.Table("payment_order").InsertGetID(ctx, db.Values{
		"order_no":       merchantNo,
		"biz_type":       "charge",
		"biz_id":         orderID,
		"user_id":        userID,
		"pay_method":     "balance",
		"total_cents":    priceCents,
		"paid_cents":     paidCents,
		"refunded_cents": refundedCents,
		"status":         pStatus,
	})
	if err != nil {
		return err
	}
	paymentID := uint64(pid)

	portCode := fmt.Sprintf("%s:1", demoDeviceID)
	if _, err := db.Table("charge_order").WhereEq("id", orderID).Update(ctx, db.Values{
		"payment_order_id": paymentID,
		"charge_mode":      0,
		"charge_quantity":  minutes,
		"port_code":        portCode,
	}); err != nil {
		return err
	}

	histScheme, specJSON, err := buildHistoricalScheme(priceCents, minutes)
	if err != nil {
		return err
	}
	offers, err := histScheme.Offers(s.rule, s.id, "")
	if err != nil {
		return fmt.Errorf("构造历史计费套餐失败: %w", err)
	}
	if len(offers) == 0 {
		return errors.New("构造历史计费套餐失败: 未生成套餐")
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

	if err := db.Table("charge_payment_intent").Insert(ctx, db.Values{
		"intent_id":            intentID,
		"client_request_id":    uuid.NewString(),
		"merchant_order_no":    merchantNo,
		"payment_order_id":     paymentID,
		"user_id":              userID,
		"openid":               openid,
		"device_id":            demoDeviceID,
		"port_no":              1,
		"port_code":            portCode,
		"station_id":           s.id,
		"pricing_rule_id":      s.rule,
		"pricing_rule_version": 1,
		"pricing_snapshot":     snapshotStr,
		"estimated_kwh":        "0.000",
		"estimated_minutes":    minutes,
		"electric_cents":       0,
		"service_cents":        priceCents,
		"total_cents":          priceCents,
		"charge_mode":          0,
		"charge_quantity":      minutes,
		"status":               intentStatus,
		"expires_at":           expiresStr,
		"paid_at":              createdStr,
		"created_at":           createdStr,
		"charge_order_id":      orderID,
		"offer_id":             offer.ID,
	}); err != nil {
		return err
	}

	if err := db.Table("charge_order_pricing").Insert(ctx, db.Values{
		"charge_order_id":   orderID,
		"payment_intent_id": intentID,
		"user_id":           userID,
		"port_code":         portCode,
		"pricing_snapshot":  snapshotStr,
	}); err != nil {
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
		if err := db.Table("charge_fee_receipt").Insert(ctx, db.Values{
			"charge_order_id": orderID,
			"calculation_no":  calcNo,
			"result_json":     string(receiptBytes),
			"shortfall_cents": 0,
		}); err != nil {
			return err
		}
	}
	return nil
}

// LaravelSeeder 返回接入 go.laravel.com db:seed 的示例数据 Seeder（复用现有事务与雪花锁逻辑）。
func LaravelSeeder(opts Options) laravel.Seeder {
	return laravel.Seeder{
		Name: "dev",
		Run: func(ctx context.Context) error {
			if db.From(ctx).Pool() == nil {
				return Run(ctx, opts)
			}
			return seedCtx(ctx, opts)
		},
	}
}
