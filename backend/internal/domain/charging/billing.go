package charging

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/domain/marketing"
	"wattharbor/internal/domain/payment"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/domain/wallet"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/outbox"
)

const (
	meterReviewReason     = "实际计量或计费快照需核实"
	endEnergyReviewReason = "结束电量达到协议上限或低于有效心跳，需核对实际分段电量"
	billingRetryMsg       = "计费依赖暂不可用，等待重试"
)

type frozenResultEntity struct {
	CalculationNo string  `json:"calculation_no"`
	Source        *Source `json:"source"`
	pricing.Fee
}

type billingJobEntity struct {
	ID  uint64 `db:"charge_order_id"`
	Gen uint64 `db:"generation"`
}

type lockedBillingJobEntity struct {
	Status     string `db:"status"`
	Generation uint64 `db:"generation"`
}

type feeReceiptLockEntity struct {
	SourceJSON    []byte        `db:"source_json"`
	CalculationID sql.NullInt64 `db:"calculation_id"`
}

type issueBillOrderEntity struct {
	UserID            uint64         `db:"user_id"`
	DeviceID          string         `db:"device_id"`
	PortNo            uint64         `db:"port_no"`
	PaymentOrderID    sql.NullInt64  `db:"payment_order_id"`
	Energy            sql.NullString `db:"energy"`
	Seconds           sql.NullInt64  `db:"charged_seconds"`
	Started           sql.NullTime   `db:"started_at"`
	Discount          int64          `db:"discount_cents"`
	InsuranceFeeCents int64          `db:"insurance_fee_cents"`
}

type billingOrderSettlementEntity struct {
	Discount          int64 `db:"discount_cents"`
	InsuranceFeeCents int64 `db:"insurance_fee_cents"`
}

type issueBillPaymentEntity struct {
	Paid     int64 `db:"paid_cents"`
	Refunded int64 `db:"refunded_cents"`
}

type issueBillReceiptEntity struct {
	ResultJSON []byte `db:"result_json"`
	Shortfall  int64  `db:"shortfall_cents"`
}

// RunBilling 每秒执行计费入账、差额退款与账单补发扫描，与 Gateway 解耦独立运行。
func RunBilling(ctx context.Context, sqlDB *sql.DB, scanners *diagnostics.Scanners) {
	if sqlDB == nil {
		return
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runFn := func() error {
				_, err := RunBillingBatch(ctx, sqlDB)
				return err
			}
			var err error
			if scanners != nil {
				err = scanners.Run("billing dispatch", runFn)
			} else {
				err = runFn()
			}
			if err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("计费任务扫描未完成", "error", err)
			}
		}
	}
}

// RunBillingBatch 执行单轮费率投递 -> 费用计算冻结 -> 再次投递 -> 历史账单恢复。
func RunBillingBatch(ctx context.Context, sqlDB *sql.DB) (int, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return 0, err
	}
	saved, firstErr := feeDeliveryRunCtx(ctx)
	calcErr := prepareBillingCtx(ctx)
	created, lastErr := feeDeliveryRunCtx(ctx)
	billErr := recoverBillsCtx(ctx)
	return saved + created, errors.Join(firstErr, calcErr, lastErr, billErr)
}

func prepareBillingCtx(ctx context.Context) error {
	jobs, err := db.Select[billingJobEntity](
		ctx,
		`SELECT j.charge_order_id, j.generation FROM charge_billing_job j
		 LEFT JOIN fee_delivery d ON d.charge_order_id = j.charge_order_id
		 WHERE j.status = 'pending' AND j.next_attempt_at <= UTC_TIMESTAMP(3) AND d.charge_order_id IS NULL
		 ORDER BY j.next_attempt_at, j.charge_order_id LIMIT 50`,
	)
	if err != nil {
		return fmt.Errorf("读取待计算的充电计费任务失败: %w", err)
	}

	var firstErr error
	for _, j := range jobs {
		if err := prepareOneCtx(ctx, j.ID, j.Gen); err != nil {
			slog.Warn("费用计算等待重试", "charge_order_id", j.ID, "error", err)
			if _, updErr := db.Exec(
				ctx,
				`UPDATE charge_billing_job j LEFT JOIN fee_delivery d ON d.charge_order_id = j.charge_order_id
				 SET j.generation = j.generation + 1, j.attempts = j.attempts + 1, j.last_error = ?,
				 j.next_attempt_at = UTC_TIMESTAMP(3) + INTERVAL 1 MINUTE
				 WHERE j.charge_order_id = ? AND j.status = 'pending' AND j.generation = ? AND d.charge_order_id IS NULL`,
				billingRetryMsg, j.ID, j.Gen,
			); updErr != nil && firstErr == nil {
				firstErr = fmt.Errorf("持久化计费重试失败: %w", updErr)
			}
		}
	}
	return firstErr
}

func prepareOneCtx(ctx context.Context, orderID, generation uint64) error {
	return db.Transaction(mysql.ReadCommitted(ctx), func(ctx context.Context) error {
		job, err := db.Table("charge_billing_job").
			SelectRaw("CAST(status AS CHAR) AS status").
			Select("generation").
			WhereEq("charge_order_id", orderID).
			LockForUpdate().
			First[lockedBillingJobEntity](ctx)
		if db.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if job.Status != "pending" || job.Generation != generation {
			return nil
		}

		hasDelivery, err := db.Table("fee_delivery").WhereEq("charge_order_id", orderID).Exists(ctx)
		if err != nil {
			return err
		}
		if hasDelivery {
			return nil
		}

		src, err := ReadSourceCtx(ctx, orderID)
		if err != nil {
			return err
		}
		rule, err := src.ParseRule()
		if err != nil {
			return err
		}
		if src.ChargeOrderID == 0 || src.UserID == 0 || src.OrderNo == "" || rule.StationID == 0 {
			return ErrConflict
		}
		fee, feeErr := src.CalculateFee()
		if feeErr != nil {
			if errors.Is(feeErr, pricing.ErrInvalid) || errors.Is(feeErr, pricing.ErrMeter) {
				return queueMeterReviewCtx(ctx, src)
			}
			return feeErr
		}
		return freezeBillingCalculationCtx(ctx, src, rule, fee)
	})
}

func queueMeterReviewCtx(ctx context.Context, src *Source) error {
	reason := meterReviewReason
	if src.SuspectEndEnergyWh != nil {
		reason = endEnergyReviewReason
	}
	return queueBillingReviewCtx(ctx, src, reason)
}

func queueBillingReviewCtx(ctx context.Context, src *Source, reason string) error {
	srcRaw, err := json.Marshal(src)
	if err != nil {
		return err
	}
	energyWh := src.Meter.ChargedWh
	if src.SuspectEndEnergyWh != nil {
		energyWh = *src.SuspectEndEnergyWh
	}
	if _, err := db.Exec(
		ctx,
		`INSERT INTO manual_fee_review (charge_order_id, order_no, reason, energy_wh, created_month, source_json)
		 VALUES (?, ?, ?, ?, DATE_FORMAT(UTC_DATE(), '%Y-%m'), ?) ON DUPLICATE KEY UPDATE id = id`,
		src.ChargeOrderID, src.OrderNo, reason, energyWh, string(srcRaw),
	); err != nil {
		return err
	}
	if reason != meterReviewReason {
		if _, err := db.Table("manual_fee_review").WhereEq("charge_order_id", src.ChargeOrderID).
			WhereEq("status", "pending").Update(ctx, db.Values{"reason": reason, "source_json": string(srcRaw), "energy_wh": energyWh}); err != nil {
			return err
		}
	}
	_, err = db.Table("charge_billing_job").WhereEq("charge_order_id", src.ChargeOrderID).Update(ctx, db.Values{
		"status":          "manual_review",
		"generation":      db.Raw("generation + 1"),
		"attempts":        db.Raw("attempts + 1"),
		"last_error":      reason,
		"next_attempt_at": db.Raw("UTC_TIMESTAMP(3) + INTERVAL 1 MINUTE"),
	})
	return err
}

func freezeBillingCalculationCtx(ctx context.Context, src *Source, rule pricing.Rule, fee pricing.Fee) error {
	id := src.ChargeOrderID
	srcRaw, err := json.Marshal(src)
	if err != nil {
		return err
	}
	if _, err := db.Exec(
		ctx,
		`INSERT INTO fee_receipt (charge_order_id, source_json) VALUES (?, ?)
		 ON DUPLICATE KEY UPDATE charge_order_id = charge_order_id`,
		id, string(srcRaw),
	); err != nil {
		return err
	}
	rec, err := db.Table("fee_receipt").
		Select("source_json", "calculation_id").
		WhereEq("charge_order_id", id).
		LockForUpdate().
		First[feeReceiptLockEntity](ctx)
	if err != nil {
		return err
	}
	if !equalJSONValues(rec.SourceJSON, srcRaw) {
		return ErrConflict
	}
	if rec.CalculationID.Valid {
		_, err := db.Table("fee_delivery").WhereEq("charge_order_id", id).Value[uint64](ctx, "charge_order_id")
		return err
	}

	calcNo := CalculationNumber(src.OrderNo, id)
	payload := frozenResultEntity{
		CalculationNo: calcNo,
		Source:        src,
		Fee:           fee,
	}
	payloadRaw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	wh := src.Meter.ChargedWh
	kwh := fmt.Sprintf("%d.%03d", wh/1000, wh%1000)

	newCalcID, err := db.Table("fee_calculation").InsertGetID(ctx, db.Values{
		"calculation_no":       calcNo,
		"order_no":             src.OrderNo,
		"charge_order_id":      id,
		"user_id":              src.UserID,
		"station_id":           rule.StationID,
		"pricing_rule_id":      rule.RuleID,
		"pricing_rule_version": rule.Version,
		"charged_kwh":          kwh,
		"charged_seconds":      src.Meter.ChargedSeconds,
		"electric_cents":       fee.ElectricCents,
		"service_cents":        fee.ServiceCents,
		"total_cents":          fee.TotalCents,
		"breakdown_json":       string(payloadRaw),
	})
	if err != nil {
		return err
	}
	if _, err := db.Table("fee_receipt").WhereEq("charge_order_id", id).Update(ctx, db.Values{
		"calculation_id": newCalcID,
		"calculation_no": calcNo,
	}); err != nil {
		return err
	}
	return db.Table("fee_delivery").Insert(ctx, db.Values{
		"charge_order_id": id,
		"payload_json":    string(payloadRaw),
	})
}

func feeDeliveryRunCtx(ctx context.Context) (int, error) {
	ids, err := db.Table("fee_delivery").
		WhereEq("delivered", false).
		WhereRaw("scheduled_at <= UTC_TIMESTAMP(3)").
		OrderBy("scheduled_at").
		OrderBy("charge_order_id").
		Limit(50).
		Pluck[uint64](ctx, "charge_order_id")
	if err != nil {
		return 0, fmt.Errorf("读取待入账费用失败: %w", err)
	}

	completed := 0
	var firstErr error
	for _, id := range ids {
		written, err := applyFeeDelivery(ctx, id)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("费用入账等待重试: %w", err)
			}
			if _, dErr := db.Table("fee_delivery").
				WhereEq("charge_order_id", id).
				WhereEq("delivered", false).
				WhereRaw("scheduled_at <= UTC_TIMESTAMP(3)").
				Update(ctx, db.Values{
					"attempts":     db.Raw("attempts + 1"),
					"scheduled_at": db.Raw("UTC_TIMESTAMP(3) + INTERVAL 1 MINUTE"),
				}); dErr != nil {
				slog.Warn("费用投递退避未保存", "charge_order_id", id, "error", dErr)
			}
			continue
		}
		if written {
			completed++
		}
	}
	return completed, firstErr
}

type billingPayment struct {
	id       uint64
	balance  bool
	paid     int64
	refunded int64
}

type billingTargetEntity struct {
	OrderNo   string `db:"order_no"`
	UserID    uint64 `db:"user_id"`
	PayID     uint64 `db:"pay_id"`
	PayMethod string `db:"pay_method"`
}

type billingPaymentRowEntity struct {
	Total    int64  `db:"total_cents"`
	Paid     int64  `db:"paid_cents"`
	Refunded int64  `db:"refunded_cents"`
	Status   string `db:"status"`
}

type feeDeliveryLockEntity struct {
	PayloadJSON []byte `db:"payload_json"`
	Delivered   bool   `db:"delivered"`
}

// applyFeeDelivery 在 READ COMMITTED 事务内完成费用入账、差额退款、营销发券与 Outbox 事件写入。
func applyFeeDelivery(ctx context.Context, orderID uint64) (bool, error) {
	target, err := db.SelectOne[billingTargetEntity](
		ctx,
		`SELECT c.order_no, c.user_id, p.id AS pay_id, CAST(p.pay_method AS CHAR) AS pay_method
		 FROM charge_order c JOIN payment_order p ON c.payment_order_id = p.id
		 WHERE c.id = ? AND c.deleted_at IS NULL AND p.deleted_at IS NULL LIMIT 1`,
		orderID,
	)
	if err != nil {
		return false, err
	}

	return db.TransactionValue(mysql.ReadCommitted(ctx), func(ctx context.Context) (bool, error) {
		var lockedWallet *wallet.LockedWallet
		if target.PayMethod == "balance" {
			lockedWallet, err = wallet.LockCtx(ctx, target.UserID)
			if err != nil {
				return false, err
			}
		}
		pay, err := lockBillingPaymentCtx(ctx, target.PayID, orderID, target.UserID, target.PayMethod)
		if err != nil {
			return false, err
		}
		order, err := lockOrderCtx(ctx, orderID, target.OrderNo)
		if db.IsNotFound(err) {
			return false, ErrConflict
		}
		if err != nil {
			return false, err
		}
		if order.paymentOrderID == nil || *order.paymentOrderID != pay.id || order.userID != target.UserID {
			return false, ErrConflict
		}

		existingRaw, exErr := db.Table("charge_fee_receipt").
			WhereEq("charge_order_id", orderID).
			LockForUpdate().
			Value[[]byte](ctx, "result_json")
		hasExisting := exErr == nil
		if exErr != nil && !db.IsNotFound(exErr) {
			return false, exErr
		}

		jobStatus, jErr := db.Table("charge_billing_job").
			SelectRaw("CAST(status AS CHAR) AS status").
			WhereEq("charge_order_id", orderID).
			LockForUpdate().
			Value[sql.NullString](ctx, "status")
		if jErr != nil && !db.IsNotFound(jErr) {
			return false, jErr
		}

		delivery, err := db.Table("fee_delivery").
			Select("payload_json", "delivered").
			WhereEq("charge_order_id", orderID).
			LockForUpdate().
			First[feeDeliveryLockEntity](ctx)
		if err != nil {
			return false, err
		}
		if delivery.Delivered {
			return false, nil
		}

		var frozen frozenResultEntity
		decodeErr := json.Unmarshal(delivery.PayloadJSON, &frozen)
		validFrozen := decodeErr == nil && frozen.Source != nil && frozen.Source.ChargeOrderID == orderID &&
			frozen.Source.UserID == order.userID && frozen.Source.OrderNo == target.OrderNo &&
			frozen.CalculationNo == CalculationNumber(target.OrderNo, orderID)
		src, err := ReadSourceCtx(ctx, orderID)
		if err != nil {
			return false, err
		}
		if !hasExisting && src.SuspectEndEnergyWh != nil {
			return false, parkUnpostedCalculationCtx(ctx, src, endEnergyReviewReason)
		}
		if !validFrozen {
			if hasExisting {
				return false, ErrConflict
			}
			return false, parkUnpostedCalculationCtx(ctx, src, "冻结计费载荷与订单不一致，需重新核实")
		}
		if !hasExisting && jobStatus.Valid && jobStatus.String == "manual_review" {
			// 旧投递可能先于复核入队。保留财务已看到的原因，审核后可重新冻结费用。
			reason, err := db.Table("manual_fee_review").WhereEq("charge_order_id", orderID).
				WhereEq("status", "pending").Value[string](ctx, "reason")
			if db.IsNotFound(err) {
				reason = meterReviewReason
			} else if err != nil {
				return false, err
			}
			return false, parkUnpostedCalculationCtx(ctx, src, reason)
		}
		if !hasExisting {
			validCalculation, err := db.SelectOne[bool](ctx, `SELECT EXISTS (
				SELECT 1 FROM fee_receipt r JOIN fee_calculation c ON c.id=r.calculation_id
				WHERE r.charge_order_id=? AND c.charge_order_id=r.charge_order_id
				AND c.order_no=? AND c.user_id=? AND c.calculation_no=?)`,
				orderID, target.OrderNo, order.userID, frozen.CalculationNo)
			if err != nil {
				return false, err
			}
			if !validCalculation {
				return false, parkUnpostedCalculationCtx(ctx, src, "未入账计费缺少对应计算记录，需重新核实")
			}
		}
		srcRaw, err := json.Marshal(src)
		if err != nil {
			return false, err
		}
		frozenSrcRaw, err := json.Marshal(frozen.Source)
		if err != nil {
			return false, err
		}
		recalcFee, err := src.CalculateFee()
		if err != nil {
			if !hasExisting && (errors.Is(err, pricing.ErrMeter) || errors.Is(err, pricing.ErrInvalid)) {
				return false, parkUnpostedCalculationCtx(ctx, src, meterReviewReason)
			}
			return false, err
		}
		if !equalJSONValues(frozenSrcRaw, srcRaw) ||
			frozen.Fee.ElectricCents != recalcFee.ElectricCents ||
			frozen.Fee.ServiceCents != recalcFee.ServiceCents ||
			frozen.Fee.TotalCents != recalcFee.TotalCents {
			if !hasExisting {
				return false, parkUnpostedCalculationCtx(ctx, src, "冻结费用与当前计量不一致，需重新核实")
			}
			return false, ErrConflict
		}

		if hasExisting {
			if !equalJSONValues(existingRaw, delivery.PayloadJSON) {
				return false, ErrConflict
			}
		} else {
			orderSettlement, err := db.Table("charge_order").
				Select("discount_cents", "insurance_fee_cents").
				WhereEq("id", orderID).
				First[billingOrderSettlementEntity](ctx)
			if err != nil {
				return false, err
			}
			discount := orderSettlement.Discount
			insFee := orderSettlement.InsuranceFeeCents
			chargingDue, err := CashDueCents(frozen.Fee.TotalCents, discount)
			if err != nil {
				return false, err
			}
			due := chargingDue + insFee
			remaining := pay.paid - pay.refunded
			shortfall := max(due-remaining, 0)
			surplus := max(remaining-due, 0)
			if shortfall > 0 {
				approved, err := db.Table("charge_manual_settlement").WhereEq("charge_order_id", orderID).
					WhereEq("request_id", src.ReviewID).Exists(ctx)
				if err != nil {
					return false, err
				}
				if !approved {
					reason := fmt.Sprintf("计费应收 %d 分，剩余实付 %d 分（电费 %d 分，服务费 %d 分，保费 %d 分），需财务核对收费金额",
						due, remaining, frozen.Fee.ElectricCents, frozen.Fee.ServiceCents, insFee)
					return false, parkUnpostedCalculationCtx(ctx, src, reason)
				}
			}
			now := time.Now().UTC()
			if err := db.Table("charge_fee_receipt").Insert(ctx, db.Values{
				"charge_order_id": orderID,
				"calculation_no":  frozen.CalculationNo,
				"result_json":     string(delivery.PayloadJSON),
				"shortfall_cents": shortfall,
			}); err != nil {
				return false, err
			}
			orderValues := db.Values{
				"electric_cents": frozen.Fee.ElectricCents,
				"service_cents":  frozen.Fee.ServiceCents,
				"total_cents":    frozen.Fee.TotalCents,
			}
			if src.CorrectedEndEnergy {
				// 账单读取订单累计电量。原始结束读数仍保留在设备回执和复核快照中。
				wh := src.Meter.ChargedWh
				orderValues["charged_kwh"] = fmt.Sprintf("%d.%03d", wh/1000, wh%1000)
			}
			if _, err := db.Table("charge_order").WhereEq("id", orderID).Update(ctx, orderValues); err != nil {
				return false, err
			}
			evKey := "order:" + target.OrderNo
			grantCents := frozen.Fee.TotalCents
			if shortfall > 0 {
				// 满额/节假日返券口径仅按充电费桶核算，不包含充电保费。
				grantCents = max(remaining-insFee, 0)
			}
			for _, trigger := range []string{"threshold_redeem", "holiday"} {
				if err := marketing.GrantForCtx(ctx, trigger, target.UserID, evKey, grantCents, now); err != nil {
					return false, err
				}
			}
			if err := refundSurplusCtx(ctx, src, frozen.CalculationNo, pay, surplus, lockedWallet); err != nil {
				return false, err
			}
			if err := enqueueSettledEventCtx(ctx, src, frozen.CalculationNo, frozen.Fee, surplus, shortfall, now); err != nil {
				return false, err
			}
		}

		if _, err := db.Table("charge_billing_job").WhereEq("charge_order_id", orderID).Update(ctx, db.Values{
			"status":     "done",
			"last_error": nil,
		}); err != nil {
			return false, err
		}
		if _, err := db.Table("fee_delivery").WhereEq("charge_order_id", orderID).Update(ctx, db.Values{
			"delivered":    true,
			"delivered_at": db.Raw("UTC_TIMESTAMP(3)"),
		}); err != nil {
			return false, err
		}
		if _, err := db.Table("manual_fee_review").
			WhereEq("charge_order_id", orderID).
			WhereEq("status", "pending").
			Update(ctx, db.Values{
				"status":      "resolved",
				"resolved_at": db.Raw("UTC_TIMESTAMP(3)"),
			}); err != nil {
			return false, err
		}
		return true, nil
	})
}

// parkUnpostedCalculationCtx 回收同一订单未入账的冻结计算并等待财务复核。
// 调用者持有支付单、订单、计费任务和待投递行锁，并已确认不存在正式回执。
func parkUnpostedCalculationCtx(ctx context.Context, src *Source, reason string) error {
	id := src.ChargeOrderID
	if _, err := db.Table("fee_delivery").WhereEq("charge_order_id", id).WhereEq("delivered", false).Delete(ctx); err != nil {
		return err
	}
	if _, err := db.Table("fee_receipt").WhereEq("charge_order_id", id).Delete(ctx); err != nil {
		return err
	}
	// 用订单身份定位自己的阶段计算，避免沿异常回执中的计算指针更新其他订单。
	if _, err := db.Table("fee_calculation").WhereEq("charge_order_id", id).WhereEq("user_id", src.UserID).
		WhereEq("order_no", src.OrderNo).WhereEq("calculation_no", CalculationNumber(src.OrderNo, id)).
		Delete(ctx); err != nil {
		return err
	}
	return queueBillingReviewCtx(ctx, src, reason)
}

func lockBillingPaymentCtx(ctx context.Context, payID, orderID, userID uint64, method string) (billingPayment, error) {
	row, err := db.Table("payment_order").
		Select("total_cents", "paid_cents", "refunded_cents").
		SelectRaw("CAST(status AS CHAR) AS status").
		WhereEq("id", payID).
		WhereEq("biz_type", "charge").
		WhereEq("biz_id", orderID).
		WhereEq("user_id", userID).
		WhereEq("pay_method", method).
		WhereNull("deleted_at").
		LockForUpdate().
		First[billingPaymentRowEntity](ctx)
	if db.IsNotFound(err) {
		return billingPayment{}, ErrConflict
	}
	if err != nil {
		return billingPayment{}, err
	}
	if (method != "wechat" && method != "balance") ||
		(row.Status != "paid" && row.Status != "partial_refunded" && row.Status != "refunded") ||
		row.Paid != row.Total || row.Paid <= 0 || row.Refunded < 0 || row.Refunded > row.Paid {
		return billingPayment{}, ErrConflict
	}
	return billingPayment{
		id:       payID,
		balance:  method == "balance",
		paid:     row.Paid,
		refunded: row.Refunded,
	}, nil
}

// CashDueCents 计算扣除冻结优惠券折扣后用户应付现金（分），最低为 0。
func CashDueCents(fee, discount int64) (int64, error) {
	if fee < 0 || discount < 0 {
		return 0, ErrConflict
	}
	if fee <= discount {
		return 0, nil
	}
	return fee - discount, nil
}

// CashRefundCents 计算剩余现金实付扣减实际应付现金后的可退金额（分）。
func CashRefundCents(paid, refunded, fee, discount int64) (int64, error) {
	if paid < 0 || refunded < 0 || refunded > paid {
		return 0, ErrConflict
	}
	due, err := CashDueCents(fee, discount)
	if err != nil {
		return 0, err
	}
	remaining := paid - refunded
	if due > remaining {
		return 0, ErrConflict
	}
	return remaining - due, nil
}

func billingRefundMeta(orderID uint64, isCard bool) (refundNo, reason string) {
	if isCard {
		return fmt.Sprintf("CARD-R%020d", orderID), "刷卡累计付款未使用部分退款"
	}
	return fmt.Sprintf("FEE-R%020d", orderID), "实际计费后的预付差额"
}

func refundSurplusCtx(ctx context.Context, src *Source, calcNo string, pay billingPayment, surplus int64, lockedWallet *wallet.LockedWallet) error {
	amounts, err := db.Table("refund_record").
		WhereEq("payment_order_id", pay.id).
		WhereIn("status", []string{"pending", "processing"}).
		WhereNull("deleted_at").
		LockForUpdate().
		Pluck[int64](ctx, "refund_cents")
	if err != nil {
		return err
	}
	var reserved int64
	for _, amt := range amounts {
		if amt <= 0 {
			return ErrConflict
		}
		reserved += amt
	}

	if surplus < 0 || surplus > pay.paid-pay.refunded {
		return ErrConflict
	}
	if surplus <= reserved {
		return nil
	}
	cents := surplus - reserved
	id := src.ChargeOrderID
	isCard := false
	if pay.balance {
		var cErr error
		// 扫码余额支付与在线卡刷卡均写 pay_method='balance'，必须按 card_charge 区分退款单号与原因。
		isCard, cErr = db.Table("card_charge").WhereEq("charge_order_id", id).Exists(ctx)
		if cErr != nil {
			return cErr
		}
	}
	refundNo, reason := billingRefundMeta(id, isCard)

	status := "pending"
	if lockedWallet != nil {
		if err := lockedWallet.RefundCtx(ctx, cents, refundNo, reason); err != nil {
			return err
		}
		ok, err := payment.ConfirmBalanceRefundCtx(ctx, pay.id, src.UserID, id, pay.refunded+cents, pay.paid)
		if err != nil {
			return err
		}
		if !ok {
			return ErrConflict
		}
		status = "success"
	} else {
		evID := EventIDFor("billing-refund", calcNo)
		if err := outbox.EnqueueCtx(ctx, evID, "refund_required_stream", map[string]any{
			"event_id":        evID,
			"refund_no":       refundNo,
			"charge_order_id": id,
			"refund_cents":    cents,
		}); err != nil {
			return err
		}
	}
	return payment.RecordChargeRefundCtx(ctx, payment.ChargeRefund{
		Number:  refundNo,
		Payment: pay.id,
		User:    src.UserID,
		Order:   id,
		Cents:   cents,
		Reason:  reason,
		Status:  status,
	})
}

func enqueueSettledEventCtx(ctx context.Context, src *Source, calcNo string, fee pricing.Fee, refundCents, shortfallCents int64, now time.Time) error {
	evID := EventIDFor("billing-complete", calcNo)
	detail := fmt.Sprintf("electric=%d service=%d total=%d shortfall=%d", fee.ElectricCents, fee.ServiceCents, fee.TotalCents, shortfallCents)
	if err := db.Table("charge_event_log").Insert(ctx, db.Values{
		"charge_order_id": src.ChargeOrderID,
		"event_id":        evID,
		"event":           "fee_calculated",
		"actor":           "billing",
		"detail":          detail,
		"occurred_at":     dbtime.FormatMySQLParam(now),
	}); err != nil {
		return err
	}
	disp, err := src.Display()
	if err != nil {
		return err
	}
	data := map[string]any{
		"event_id":        evID,
		"charge_order_id": src.ChargeOrderID,
		"order_no":        src.OrderNo,
		"user_id":         src.UserID,
		"status":          "settled",
		"display":         disp,
	}
	if disp.ShowFeeOnEnd {
		data["total_cents"] = fee.TotalCents
		data["refund_cents"] = refundCents
		data["shortfall_cents"] = shortfallCents
		if disp.ShowFeeSplit {
			data["electric_cents"] = fee.ElectricCents
			data["service_cents"] = fee.ServiceCents
		}
	}
	return outbox.EnqueueCtx(ctx, evID, "charge_settled_stream", data)
}

func recoverBillsCtx(ctx context.Context) error {
	ids, err := db.Select[uint64](
		ctx,
		`SELECT c.id FROM charge_fee_receipt f JOIN charge_order c ON c.id = f.charge_order_id AND c.deleted_at IS NULL
		 WHERE (CAST(JSON_UNQUOTE(JSON_EXTRACT(f.result_json, '$.total_cents')) AS SIGNED) > 0 OR c.insurance_fee_cents > 0)
		 AND NOT EXISTS (SELECT 1 FROM charge_bill b WHERE b.charge_order_id = c.id)
		 ORDER BY c.id LIMIT 50`,
	)
	if err != nil {
		return fmt.Errorf("读取缺失的账单失败: %w", err)
	}

	var firstErr error
	for _, id := range ids {
		if err := issueBillCtx(ctx, id); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("生成充电账单失败: %w", err)
		}
	}
	return firstErr
}

func issueBillCtx(ctx context.Context, orderID uint64) error {
	payNull, err := db.Table("charge_order").
		WhereEq("id", orderID).
		WhereNull("deleted_at").
		Value[sql.NullInt64](ctx, "payment_order_id")
	if err != nil {
		return err
	}
	return db.Transaction(mysql.ReadCommitted(ctx), func(ctx context.Context) error {
		var paid, refunded int64
		if payNull.Valid && payNull.Int64 > 0 {
			payRow, err := db.Table("payment_order").
				Select("paid_cents", "refunded_cents").
				WhereEq("id", uint64(payNull.Int64)).
				SharedLock().
				First[issueBillPaymentEntity](ctx)
			if err != nil {
				return err
			}
			paid = payRow.Paid
			refunded = payRow.Refunded
		}

		ord, err := db.Table("charge_order").
			Select("user_id", "device_id", "port_no", "payment_order_id").
			SelectRaw("CAST(charged_kwh AS CHAR) AS energy").
			Select("charged_seconds", "started_at", "discount_cents", "insurance_fee_cents").
			WhereEq("id", orderID).
			WhereNull("deleted_at").
			LockForUpdate().
			First[issueBillOrderEntity](ctx)
		if err != nil {
			return err
		}
		if payNull.Valid != ord.PaymentOrderID.Valid || (payNull.Valid && payNull.Int64 != ord.PaymentOrderID.Int64) ||
			paid < 0 || refunded < 0 || refunded > paid || ord.Discount < 0 || ord.InsuranceFeeCents < 0 {
			return ErrConflict
		}

		exists, err := db.Table("charge_bill").WhereEq("charge_order_id", orderID).Exists(ctx)
		if err != nil {
			return err
		}
		if exists {
			return nil
		}

		rec, rErr := db.Table("charge_fee_receipt").
			Select("result_json", "shortfall_cents").
			WhereEq("charge_order_id", orderID).
			First[issueBillReceiptEntity](ctx)
		if db.IsNotFound(rErr) {
			return nil
		}
		if rErr != nil {
			return rErr
		}
		var fees struct {
			Electric *int64 `json:"electric_cents"`
			Service  *int64 `json:"service_cents"`
			Total    *int64 `json:"total_cents"`
		}
		if uErr := json.Unmarshal(rec.ResultJSON, &fees); uErr != nil || fees.Electric == nil || fees.Service == nil || fees.Total == nil {
			return nil //nolint:nilerr // 回执字段未就绪时跳过账单生成，不阻断结算事务
		}
		elec, svc, total := *fees.Electric, *fees.Service, *fees.Total
		if elec < 0 || svc < 0 || total < 0 || elec+svc != total || (total == 0 && ord.InsuranceFeeCents <= 0) {
			return nil
		}
		billTotal := total + ord.InsuranceFeeCents
		shortfall := rec.Shortfall
		due := max(total-ord.Discount, 0) + ord.InsuranceFeeCents
		if shortfall <= 0 && due > paid {
			shortfall = due - paid
		}

		billNo := fmt.Sprintf("BILL%020d", orderID)
		now := time.Now().UTC()
		issued := now
		if ord.Started.Valid {
			issued = ord.Started.Time.UTC()
		}

		var payArg, energyArg, secArg any
		if ord.PaymentOrderID.Valid {
			payArg = ord.PaymentOrderID.Int64
		}
		if ord.Energy.Valid {
			energyArg = ord.Energy.String
		}
		if ord.Seconds.Valid {
			secArg = ord.Seconds.Int64
		}
		if err := db.Table("charge_bill").Insert(ctx, db.Values{
			"bill_no":             billNo,
			"charge_order_id":     orderID,
			"payment_order_id":    payArg,
			"user_id":             ord.UserID,
			"device_id":           ord.DeviceID,
			"port_no":             uint8(ord.PortNo),
			"electric_cents":      elec,
			"service_cents":       svc,
			"insurance_fee_cents": ord.InsuranceFeeCents,
			"total_cents":         billTotal,
			"prepaid_cents":       paid,
			"refund_cents":        refunded,
			"shortfall_cents":     shortfall,
			"charged_kwh":         energyArg,
			"charged_seconds":     secArg,
			"status":              "issued",
			"issued_at":           dbtime.FormatMySQLParam(issued),
		}); err != nil {
			return err
		}
		evID := EventIDFor("bill-issued", billNo)
		detail := fmt.Sprintf("bill=%s total=%d prepaid=%d shortfall=%d", billNo, billTotal, paid, shortfall)
		return db.Table("charge_event_log").Insert(ctx, db.Values{
			"charge_order_id": orderID,
			"event_id":        evID,
			"event":           "bill_issued",
			"actor":           "billing",
			"detail":          detail,
			"occurred_at":     dbtime.FormatMySQLParam(now),
		})
	})
}
