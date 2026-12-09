package charging

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"wattharbor/internal/domain/funding"
	"wattharbor/internal/domain/marketing"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/domain/wallet"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/eventoutbox"
	"wattharbor/internal/platform/mysql"
)

const (
	meterReviewReason = "实际计量或计费快照需核实"
	billingRetryMsg   = "计费依赖暂不可用，等待重试"
)

type frozenResultPayload struct {
	CalculationNo string  `json:"calculation_no"`
	Source        *Source `json:"source"`
	pricing.Fee
}

// RunBilling 每秒执行计费入账、差额退款与账单补发扫描，与 Gateway 解耦独立运行。
func RunBilling(ctx context.Context, db *sql.DB, scanners *diagnostics.Scanners) {
	if db == nil {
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
				_, err := RunBillingBatch(ctx, db)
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
func RunBillingBatch(ctx context.Context, db *sql.DB) (int, error) {
	saved, firstErr := feeDeliveryRun(ctx, db)
	calcErr := prepareBilling(ctx, db)
	created, lastErr := feeDeliveryRun(ctx, db)
	billErr := recoverBills(ctx, db)
	return saved + created, errors.Join(firstErr, calcErr, lastErr, billErr)
}

func prepareBilling(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(
		ctx,
		`SELECT j.charge_order_id, j.generation FROM charge_billing_job j
		 LEFT JOIN fee_delivery d ON d.charge_order_id = j.charge_order_id
		 WHERE j.status = 'pending' AND j.next_attempt_at <= UTC_TIMESTAMP(3) AND d.charge_order_id IS NULL
		 ORDER BY j.next_attempt_at, j.charge_order_id LIMIT 50`,
	)
	if err != nil {
		return fmt.Errorf("读取待计算的充电计费任务失败: %w", err)
	}
	type jobItem struct {
		id  uint64
		gen uint64
	}
	var jobs []jobItem
	for rows.Next() {
		var j jobItem
		if scanErr := rows.Scan(&j.id, &j.gen); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	var firstErr error
	for _, j := range jobs {
		if err := prepareOne(ctx, db, j.id, j.gen); err != nil {
			slog.Warn("费用计算等待重试", "charge_order_id", j.id, "error", err)
			if _, updErr := db.ExecContext(
				ctx,
				`UPDATE charge_billing_job j LEFT JOIN fee_delivery d ON d.charge_order_id = j.charge_order_id
				 SET j.generation = j.generation + 1, j.attempts = j.attempts + 1, j.last_error = ?,
				 j.next_attempt_at = UTC_TIMESTAMP(3) + INTERVAL 1 MINUTE
				 WHERE j.charge_order_id = ? AND j.status = 'pending' AND j.generation = ? AND d.charge_order_id IS NULL`,
				billingRetryMsg, j.id, j.gen,
			); updErr != nil && firstErr == nil {
				firstErr = fmt.Errorf("持久化计费重试失败: %w", updErr)
			}
		}
	}
	return firstErr
}

func prepareOne(ctx context.Context, db *sql.DB, orderID, generation uint64) error {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var status string
	var actualGen uint64
	err = tx.QueryRowContext(
		ctx,
		"SELECT CAST(status AS CHAR) AS status, generation FROM charge_billing_job WHERE charge_order_id = ? FOR UPDATE",
		orderID,
	).Scan(&status, &actualGen)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if status != "pending" || actualGen != generation {
		return nil
	}

	var hasDelivery bool
	if err := tx.QueryRowContext(
		ctx,
		"SELECT EXISTS (SELECT 1 FROM fee_delivery WHERE charge_order_id = ?)",
		orderID,
	).Scan(&hasDelivery); err != nil {
		return err
	}
	if hasDelivery {
		return nil
	}

	src, err := ReadSource(ctx, tx, orderID)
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
			if err := queueMeterReview(ctx, tx, src); err != nil {
				return err
			}
			return tx.Commit()
		}
		return feeErr
	}
	if err := freezeBillingCalculation(ctx, tx, src, rule, fee); err != nil {
		return err
	}
	return tx.Commit()
}

func queueMeterReview(ctx context.Context, tx *sql.Tx, src *Source) error {
	srcRaw, err := json.Marshal(src)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO manual_fee_review (charge_order_id, order_no, reason, energy_wh, created_month, source_json)
		 VALUES (?, ?, ?, ?, DATE_FORMAT(UTC_DATE(), '%Y-%m'), ?) ON DUPLICATE KEY UPDATE id = id`,
		src.ChargeOrderID, src.OrderNo, meterReviewReason, src.Meter.ChargedWh, string(srcRaw),
	); err != nil {
		return err
	}
	_, err = tx.ExecContext(
		ctx,
		`UPDATE charge_billing_job SET status = 'manual_review', generation = generation + 1,
		 attempts = attempts + 1, last_error = ?, next_attempt_at = UTC_TIMESTAMP(3) + INTERVAL 1 MINUTE
		 WHERE charge_order_id = ?`,
		meterReviewReason, src.ChargeOrderID,
	)
	return err
}

func freezeBillingCalculation(ctx context.Context, tx *sql.Tx, src *Source, rule pricing.Rule, fee pricing.Fee) error {
	id := src.ChargeOrderID
	srcRaw, err := json.Marshal(src)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO fee_receipt (charge_order_id, source_json) VALUES (?, ?)
		 ON DUPLICATE KEY UPDATE charge_order_id = charge_order_id`,
		id, string(srcRaw),
	); err != nil {
		return err
	}
	var prevRaw []byte
	var calcID sql.NullInt64
	if err := tx.QueryRowContext(
		ctx,
		"SELECT source_json, calculation_id FROM fee_receipt WHERE charge_order_id = ? FOR UPDATE",
		id,
	).Scan(&prevRaw, &calcID); err != nil {
		return err
	}
	if !equalJSONValues(prevRaw, srcRaw) {
		return ErrConflict
	}
	if calcID.Valid {
		var checkID uint64
		return tx.QueryRowContext(
			ctx,
			"SELECT charge_order_id FROM fee_delivery WHERE charge_order_id = ?",
			id,
		).Scan(&checkID)
	}

	calcNo := CalculationNumber(src.OrderNo, id)
	payload := frozenResultPayload{
		CalculationNo: calcNo,
		Source:        src,
		Fee:           fee,
	}
	payloadRaw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	month := dbtime.CurrentMonthStartUTC(src.Meter.EndedAt)
	wh := src.Meter.ChargedWh
	kwh := fmt.Sprintf("%d.%03d", wh/1000, wh%1000)

	ins, err := tx.ExecContext(
		ctx,
		`INSERT INTO fee_calculation (calculation_no, order_no, charge_order_id, user_id, station_id, pricing_rule_id,
		 pricing_rule_version, charged_kwh, charged_seconds, electric_cents, service_cents, total_cents, breakdown_json, created_month)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		calcNo, src.OrderNo, id, src.UserID, rule.StationID, rule.RuleID, rule.Version,
		kwh, src.Meter.ChargedSeconds, fee.ElectricCents, fee.ServiceCents, fee.TotalCents,
		string(payloadRaw), month,
	)
	if err != nil {
		return err
	}
	newCalcID, err := ins.LastInsertId()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		"UPDATE fee_receipt SET calculation_id = ?, calculation_no = ? WHERE charge_order_id = ?",
		newCalcID, calcNo, id,
	); err != nil {
		return err
	}
	_, err = tx.ExecContext(
		ctx,
		"INSERT INTO fee_delivery (charge_order_id, payload_json) VALUES (?, ?)",
		id, string(payloadRaw),
	)
	return err
}

func feeDeliveryRun(ctx context.Context, db *sql.DB) (int, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT charge_order_id FROM fee_delivery WHERE delivered = FALSE AND scheduled_at <= UTC_TIMESTAMP(3)
		 ORDER BY scheduled_at, charge_order_id LIMIT 50`,
	)
	if err != nil {
		return 0, fmt.Errorf("读取待入账费用失败: %w", err)
	}
	var ids []uint64
	for rows.Next() {
		var id uint64
		if scanErr := rows.Scan(&id); scanErr != nil {
			_ = rows.Close()
			return 0, scanErr
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()

	completed := 0
	var firstErr error
	for _, id := range ids {
		written, err := applyFeeDelivery(ctx, db, id)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("费用入账等待重试: %w", err)
			}
			if _, dErr := db.ExecContext(
				ctx,
				`UPDATE fee_delivery SET attempts = attempts + 1, scheduled_at = UTC_TIMESTAMP(3) + INTERVAL 1 MINUTE
				 WHERE charge_order_id = ? AND delivered = FALSE AND scheduled_at <= UTC_TIMESTAMP(3)`,
				id,
			); dErr != nil {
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

func applyFeeDelivery(ctx context.Context, db *sql.DB, orderID uint64) (bool, error) {
	var (
		orderNo, payMethod string
		userID, payID      uint64
	)
	if err := db.QueryRowContext(
		ctx,
		`SELECT c.order_no, c.user_id, p.id, CAST(p.pay_method AS CHAR)
		 FROM charge_order c JOIN payment_order p ON c.payment_order_id = p.id
		 WHERE c.id = ? AND c.deleted_at IS NULL AND p.deleted_at IS NULL LIMIT 1`,
		orderID,
	).Scan(&orderNo, &userID, &payID, &payMethod); err != nil {
		return false, err
	}

	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	var lockedWallet *wallet.LockedWallet
	if payMethod == "balance" {
		lockedWallet, err = wallet.Lock(ctx, tx, userID)
		if err != nil {
			return false, err
		}
	}
	pay, err := lockBillingPayment(ctx, tx, payID, orderID, userID, payMethod)
	if err != nil {
		return false, err
	}
	order, err := lockOrder(ctx, tx, orderID, orderNo)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrConflict
	}
	if err != nil {
		return false, err
	}
	if order.paymentOrderID == nil || *order.paymentOrderID != pay.id || order.userID != userID {
		return false, ErrConflict
	}

	var existingRaw []byte
	exErr := tx.QueryRowContext(
		ctx,
		"SELECT result_json FROM charge_fee_receipt WHERE charge_order_id = ? FOR UPDATE",
		orderID,
	).Scan(&existingRaw)
	hasExisting := exErr == nil
	if exErr != nil && !errors.Is(exErr, sql.ErrNoRows) {
		return false, exErr
	}

	var jobStatus sql.NullString
	jErr := tx.QueryRowContext(
		ctx,
		"SELECT CAST(status AS CHAR) FROM charge_billing_job WHERE charge_order_id = ? FOR UPDATE",
		orderID,
	).Scan(&jobStatus)
	if jErr != nil && !errors.Is(jErr, sql.ErrNoRows) {
		return false, jErr
	}

	var payloadRaw []byte
	var delivered bool
	if err := tx.QueryRowContext(
		ctx,
		"SELECT payload_json, delivered FROM fee_delivery WHERE charge_order_id = ? FOR UPDATE",
		orderID,
	).Scan(&payloadRaw, &delivered); err != nil {
		return false, err
	}
	if delivered {
		return false, nil
	}

	var frozen frozenResultPayload
	if err := json.Unmarshal(payloadRaw, &frozen); err != nil {
		return false, err
	}
	src, err := ReadSource(ctx, tx, orderID)
	if err != nil {
		return false, err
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
		return false, err
	}
	if frozen.CalculationNo != CalculationNumber(src.OrderNo, orderID) ||
		!equalJSONValues(frozenSrcRaw, srcRaw) ||
		frozen.Fee.ElectricCents != recalcFee.ElectricCents ||
		frozen.Fee.ServiceCents != recalcFee.ServiceCents ||
		frozen.Fee.TotalCents != recalcFee.TotalCents {
		return false, ErrConflict
	}

	if hasExisting {
		if !equalJSONValues(existingRaw, payloadRaw) {
			return false, ErrConflict
		}
	} else {
		var discount int64
		if err := tx.QueryRowContext(ctx, "SELECT discount_cents FROM charge_order WHERE id = ?", orderID).Scan(&discount); err != nil {
			return false, err
		}
		surplus, err := CashRefundCents(pay.paid, pay.refunded, frozen.Fee.TotalCents, discount)
		if err != nil {
			return false, err
		}
		if jobStatus.Valid && jobStatus.String == "manual_review" {
			return false, ErrConflict
		}
		now := time.Now().UTC()
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO charge_fee_receipt (charge_order_id, calculation_no, result_json, shortfall_cents)
			 VALUES (?, ?, ?, 0)`,
			orderID, frozen.CalculationNo, string(payloadRaw),
		); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(
			ctx,
			"UPDATE charge_order SET electric_cents = ?, service_cents = ?, total_cents = ? WHERE id = ?",
			frozen.Fee.ElectricCents, frozen.Fee.ServiceCents, frozen.Fee.TotalCents, orderID,
		); err != nil {
			return false, err
		}
		evKey := "order:" + orderNo
		for _, trigger := range []string{"threshold_redeem", "holiday"} {
			if err := marketing.GrantFor(ctx, tx, trigger, userID, evKey, frozen.Fee.TotalCents, now); err != nil {
				return false, err
			}
		}
		if err := refundSurplus(ctx, tx, src, frozen.CalculationNo, pay, surplus, lockedWallet); err != nil {
			return false, err
		}
		if err := enqueueSettledEvent(ctx, tx, src, frozen.CalculationNo, frozen.Fee, surplus, now); err != nil {
			return false, err
		}
	}

	if _, err := tx.ExecContext(
		ctx,
		"UPDATE charge_billing_job SET status = 'done', last_error = NULL WHERE charge_order_id = ?",
		orderID,
	); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(
		ctx,
		"UPDATE fee_delivery SET delivered = TRUE, delivered_at = UTC_TIMESTAMP(3) WHERE charge_order_id = ?",
		orderID,
	); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(
		ctx,
		"UPDATE manual_fee_review SET status = 'resolved', resolved_at = UTC_TIMESTAMP(3) WHERE charge_order_id = ? AND status = 'pending'",
		orderID,
	); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func lockBillingPayment(ctx context.Context, tx *sql.Tx, payID, orderID, userID uint64, method string) (billingPayment, error) {
	var total, paid, refunded int64
	var status string
	err := tx.QueryRowContext(
		ctx,
		`SELECT total_cents, paid_cents, refunded_cents, CAST(status AS CHAR) AS status
		 FROM payment_order WHERE id = ? AND biz_type = 'charge' AND biz_id = ? AND user_id = ?
		 AND pay_method = ? AND deleted_at IS NULL FOR UPDATE`,
		payID, orderID, userID, method,
	).Scan(&total, &paid, &refunded, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return billingPayment{}, ErrConflict
	}
	if err != nil {
		return billingPayment{}, err
	}
	if (method != "wechat" && method != "balance") ||
		(status != "paid" && status != "partial_refunded" && status != "refunded") ||
		paid != total || paid <= 0 || refunded < 0 || refunded > paid {
		return billingPayment{}, ErrConflict
	}
	return billingPayment{
		id:       payID,
		balance:  method == "balance",
		paid:     paid,
		refunded: refunded,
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

func refundSurplus(ctx context.Context, tx *sql.Tx, src *Source, calcNo string, pay billingPayment, surplus int64, lockedWallet *wallet.LockedWallet) error {
	rows, err := tx.QueryContext(
		ctx,
		`SELECT refund_cents FROM refund_record WHERE payment_order_id = ?
		 AND status IN ('pending', 'processing') AND deleted_at IS NULL FOR UPDATE`,
		pay.id,
	)
	if err != nil {
		return err
	}
	var reserved int64
	for rows.Next() {
		var amt int64
		if scanErr := rows.Scan(&amt); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		if amt <= 0 {
			_ = rows.Close()
			return ErrConflict
		}
		reserved += amt
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	if surplus < 0 || surplus > pay.paid-pay.refunded {
		return ErrConflict
	}
	if surplus <= reserved {
		return nil
	}
	cents := surplus - reserved
	id := src.ChargeOrderID
	reason := "实际计费后的预付差额"
	refundNo := fmt.Sprintf("FEE-R%020d", id)
	if pay.balance {
		reason = "刷卡累计付款未使用部分退款"
		refundNo = fmt.Sprintf("CARD-R%020d", id)
	}

	status := "pending"
	if lockedWallet != nil {
		if err := lockedWallet.Refund(ctx, tx, cents, refundNo, reason); err != nil {
			return err
		}
		ok, err := funding.ConfirmBalanceRefund(ctx, tx, pay.id, src.UserID, id, pay.refunded+cents, pay.paid)
		if err != nil {
			return err
		}
		if !ok {
			return ErrConflict
		}
		status = "success"
	} else {
		evID := EventIDFor("billing-refund", calcNo)
		if err := eventoutbox.Enqueue(ctx, tx, evID, "refund_required_stream", map[string]any{
			"event_id":        evID,
			"refund_no":       refundNo,
			"charge_order_id": id,
			"refund_cents":    cents,
		}); err != nil {
			return err
		}
	}
	return funding.RecordChargeRefund(ctx, tx, funding.ChargeRefund{
		Number:  refundNo,
		Payment: pay.id,
		User:    src.UserID,
		Order:   id,
		Cents:   cents,
		Reason:  reason,
		Status:  status,
	})
}

func enqueueSettledEvent(ctx context.Context, tx *sql.Tx, src *Source, calcNo string, fee pricing.Fee, refundCents int64, now time.Time) error {
	evID := EventIDFor("billing-complete", calcNo)
	detail := fmt.Sprintf("electric=%d service=%d total=%d shortfall=0", fee.ElectricCents, fee.ServiceCents, fee.TotalCents)
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO charge_event_log (charge_order_id, event_id, event, actor, detail, occurred_at)
		 VALUES (?, ?, 'fee_calculated', 'billing', ?, ?)`,
		src.ChargeOrderID, evID, detail, dbtime.FormatMySQLParam(now),
	); err != nil {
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
		if disp.ShowFeeSplit {
			data["electric_cents"] = fee.ElectricCents
			data["service_cents"] = fee.ServiceCents
		}
	}
	return eventoutbox.Enqueue(ctx, tx, evID, "charge_settled_stream", data)
}

func recoverBills(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(
		ctx,
		`SELECT c.id FROM charge_fee_receipt f JOIN charge_order c ON c.id = f.charge_order_id AND c.deleted_at IS NULL
		 WHERE CAST(JSON_UNQUOTE(JSON_EXTRACT(f.result_json, '$.total_cents')) AS SIGNED) > 0
		 AND NOT EXISTS (SELECT 1 FROM charge_bill b WHERE b.charge_order_id = c.id)
		 ORDER BY c.id LIMIT 50`,
	)
	if err != nil {
		return fmt.Errorf("读取缺失的账单失败: %w", err)
	}
	var ids []uint64
	for rows.Next() {
		var id uint64
		if scanErr := rows.Scan(&id); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	var firstErr error
	for _, id := range ids {
		if err := issueBill(ctx, db, id); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("生成充电账单失败: %w", err)
		}
	}
	return firstErr
}

func issueBill(ctx context.Context, db *sql.DB, orderID uint64) error {
	var payNull sql.NullInt64
	if err := db.QueryRowContext(
		ctx,
		"SELECT payment_order_id FROM charge_order WHERE id = ? AND deleted_at IS NULL LIMIT 1",
		orderID,
	).Scan(&payNull); err != nil {
		return err
	}
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var paid, refunded int64
	if payNull.Valid && payNull.Int64 > 0 {
		if err := tx.QueryRowContext(
			ctx,
			"SELECT paid_cents, refunded_cents FROM payment_order WHERE id = ? FOR SHARE",
			uint64(payNull.Int64),
		).Scan(&paid, &refunded); err != nil {
			return err
		}
	}

	var (
		userID, portNo uint64
		deviceID       string
		orderPay       sql.NullInt64
		energy         sql.NullString
		seconds        sql.NullInt64
		started        sql.NullTime
		discount       int64
	)
	if err := tx.QueryRowContext(
		ctx,
		`SELECT user_id, device_id, port_no, payment_order_id, CAST(charged_kwh AS CHAR) AS energy,
		 charged_seconds, started_at, discount_cents
		 FROM charge_order WHERE id = ? AND deleted_at IS NULL LIMIT 1 FOR UPDATE`,
		orderID,
	).Scan(&userID, &deviceID, &portNo, &orderPay, &energy, &seconds, &started, &discount); err != nil {
		return err
	}
	if payNull.Valid != orderPay.Valid || (payNull.Valid && payNull.Int64 != orderPay.Int64) ||
		paid < 0 || refunded < 0 || refunded > paid || discount < 0 {
		return ErrConflict
	}

	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM charge_bill WHERE charge_order_id = ?)", orderID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}

	var resRaw []byte
	var shortfall int64
	rErr := tx.QueryRowContext(
		ctx,
		"SELECT result_json, shortfall_cents FROM charge_fee_receipt WHERE charge_order_id = ?",
		orderID,
	).Scan(&resRaw, &shortfall)
	if errors.Is(rErr, sql.ErrNoRows) {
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
	if json.Unmarshal(resRaw, &fees) != nil || fees.Electric == nil || fees.Service == nil || fees.Total == nil {
		return nil
	}
	elec, svc, total := *fees.Electric, *fees.Service, *fees.Total
	if elec < 0 || svc < 0 || total <= 0 || elec+svc != total {
		return nil
	}
	due := max(total-discount, 0)
	if shortfall <= 0 && due > paid {
		shortfall = due - paid
	}

	billNo := fmt.Sprintf("BILL%020d", orderID)
	now := time.Now().UTC()
	issued := now
	if started.Valid {
		issued = started.Time.UTC()
	}
	month := dbtime.CurrentMonthStartUTC(issued)

	var payArg, energyArg, secArg any
	if orderPay.Valid {
		payArg = orderPay.Int64
	}
	if energy.Valid {
		energyArg = energy.String
	}
	if seconds.Valid {
		secArg = seconds.Int64
	}
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO charge_bill (bill_no, charge_order_id, payment_order_id, user_id, device_id, port_no,
		 electric_cents, service_cents, total_cents, prepaid_cents, refund_cents, shortfall_cents,
		 charged_kwh, charged_seconds, status, issued_at, created_month)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'issued', ?, ?)`,
		billNo, orderID, payArg, userID, deviceID, uint8(portNo),
		elec, svc, total, paid, refunded, shortfall,
		energyArg, secArg, dbtime.FormatMySQLParam(issued), month,
	); err != nil {
		return err
	}
	evID := EventIDFor("bill-issued", billNo)
	detail := fmt.Sprintf("bill=%s total=%d prepaid=%d shortfall=%d", billNo, total, paid, shortfall)
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO charge_event_log (charge_order_id, event_id, event, actor, detail, occurred_at)
		 VALUES (?, ?, 'bill_issued', 'billing', ?, ?)`,
		orderID, evID, detail, dbtime.FormatMySQLParam(now),
	); err != nil {
		return err
	}
	return tx.Commit()
}
