package charging

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"wattharbor/internal/domain/funding"
	"wattharbor/internal/domain/payment"
	"wattharbor/internal/domain/wallet"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/eventoutbox"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/serviceclient"
	"wattharbor/internal/protocol/dc589"
)

// PendingOrder 描述待自动下发启动的已付清充电订单项。
type PendingOrder struct {
	ID      uint64 `json:"id"`
	OrderNo string `json:"order_no"`
}

// StartAuthorization 描述核实全额到账与冻结执行量后返给 Gateway 的启动授权。
type StartAuthorization struct {
	ChargeOrderID    uint64 `json:"charge_order_id"`
	OrderNo          string `json:"order_no"`
	UserID           uint64 `json:"user_id"`
	DeviceID         string `json:"device_id"`
	PortNo           uint8  `json:"port_no"`
	PaymentOrderID   uint64 `json:"payment_order_id"`
	ChargeMode       uint8  `json:"charge_mode"`
	ChargeQuantity   uint16 `json:"charge_quantity"`
	ConsumerType     uint8  `json:"consumer_type"`
	CardNumber       uint32 `json:"card_number"`
	CardBalanceUnits uint16 `json:"card_balance_units"`
}

// ErrOrderNotPaid 表示订单未付清、状态非待启动或冻结卡号无效。
var ErrOrderNotPaid = errors.New("order is not fully paid")

// ErrCardSnapshotInvalid 表示刷卡启动快照关联卡号无效。
var ErrCardSnapshotInvalid = errors.New("冻结卡号无效")

// PendingPaidStarts 按主键游标查询支付意图、支付单和订单三方一致的待启动订单（每次最多 100 条）。
func PendingPaidStarts(ctx context.Context, db *sql.DB, afterID uint64) ([]PendingOrder, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT c.id, c.order_no FROM charge_order c
		 JOIN charge_payment_intent i ON i.charge_order_id = c.id AND i.user_id = c.user_id AND i.status = 'paid'
		 JOIN payment_order p ON p.id = i.payment_order_id AND p.biz_type = 'charge'
		 AND p.biz_id = c.id AND p.user_id = c.user_id AND p.status = 'paid'
		 AND p.total_cents > 0 AND p.paid_cents >= p.total_cents
		 WHERE c.business_status = 'pending_start' AND c.deleted_at IS NULL AND c.id > ?
		 ORDER BY c.id LIMIT 100`,
		afterID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]PendingOrder, 0)
	for rows.Next() {
		var item PendingOrder
		if err := rows.Scan(&item.ID, &item.OrderNo); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// AuthorizeStart 核对充电订单归属、支付到账及执行参数，并返回设备启动所需的 consumer/card 授权信息。
func AuthorizeStart(ctx context.Context, db *sql.DB, orderNo string) (*StartAuthorization, error) {
	var auth StartAuthorization
	err := db.QueryRowContext(
		ctx,
		`SELECT c.id, c.order_no, c.user_id, c.device_id, c.port_no, p.id, c.charge_mode, c.charge_quantity
		 FROM charge_order c JOIN payment_order p ON p.id = c.payment_order_id
		 AND p.biz_type = 'charge' AND p.biz_id = c.id AND p.user_id = c.user_id AND p.status = 'paid'
		 WHERE c.order_no = ? AND c.business_status = 'pending_start' AND c.deleted_at IS NULL
		 AND p.paid_cents >= p.total_cents AND p.total_cents > 0 AND p.deleted_at IS NULL
		 AND ((c.charge_mode IN (0, 4) AND c.charge_quantity BETWEEN 1 AND 4320)
		 OR (c.charge_mode = 1 AND c.charge_quantity BETWEEN 1000 AND 65000))
		 LIMIT 1`,
		orderNo,
	).Scan(
		&auth.ChargeOrderID, &auth.OrderNo, &auth.UserID, &auth.DeviceID, &auth.PortNo,
		&auth.PaymentOrderID, &auth.ChargeMode, &auth.ChargeQuantity,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrOrderNotPaid
	}
	if err != nil {
		return nil, err
	}

	var cardNo string
	var walletAfter int64
	cardErr := db.QueryRowContext(
		ctx,
		"SELECT card_no, wallet_after_cents FROM card_charge WHERE charge_order_id = ?",
		auth.ChargeOrderID,
	).Scan(&cardNo, &walletAfter)
	if errors.Is(cardErr, sql.ErrNoRows) {
		auth.ConsumerType = 2
		return &auth, nil
	}
	if cardErr != nil {
		return nil, cardErr
	}
	cardNum, parseErr := strconv.ParseUint(cardNo, 10, 32)
	if parseErr != nil || cardNum == 0 {
		return nil, ErrCardSnapshotInvalid
	}
	auth.ConsumerType = 3
	auth.CardNumber = uint32(cardNum)
	auth.CardBalanceUnits = dc589.CardBalanceUnits(walletAfter)
	return &auth, nil
}

// ApplyStartResult 在 READ COMMITTED 事务中按钱包->卡会话->订单->支付次序加锁并持久化启动回执；精确重放返回 true。
func ApplyStartResult(ctx context.Context, db *sql.DB, res *StartResult) (bool, error) {
	if res == nil || res.PortID > math.MaxInt64 || res.ResultCode > 3 || res.Success != (res.ResultCode == 0) {
		return false, ErrConflict
	}
	occurredUTC := dbtime.UTCMillis(res.OccurredAt)

	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	var payID, payUser uint64
	var payMethod string
	if err := tx.QueryRowContext(
		ctx,
		`SELECT p.id, p.user_id, CAST(p.pay_method AS CHAR)
		 FROM payment_order p JOIN charge_order c ON c.payment_order_id = p.id AND c.id = ?
		 WHERE p.biz_type = 'charge' AND p.biz_id = c.id AND p.user_id = c.user_id AND p.deleted_at IS NULL LIMIT 1`,
		res.ChargeOrderID,
	).Scan(&payID, &payUser, &payMethod); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrConflict
		}
		return false, err
	}

	var lockedWallet *wallet.LockedWallet
	if payMethod == "balance" {
		lockedWallet, err = wallet.Lock(ctx, tx, payUser)
		if err != nil {
			return false, err
		}
	}
	if err := lockCard(ctx, tx, res.ChargeOrderID); err != nil {
		return false, err
	}
	order, err := lockOrder(ctx, tx, res.ChargeOrderID, res.OrderNo)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrConflict
	}
	if err != nil {
		return false, err
	}
	if order.deviceID != res.DeviceID || order.portNo != res.PortNo || order.userID != payUser || order.paymentOrderID == nil || *order.paymentOrderID != payID {
		return false, ErrConflict
	}

	var (
		prevOrderID uint64
		prevOrderNo sql.NullString
		prevDev     sql.NullString
		prevPortNo  sql.NullInt64
		prevPortID  sql.NullInt64
		prevSuccess bool
		prevCode    sql.NullInt64
		prevAt      sql.NullTime
	)
	recErr := tx.QueryRowContext(
		ctx,
		`SELECT charge_order_id, order_no, device_id, port_no, port_id, success, result_code, occurred_at
		 FROM charge_start_receipt WHERE command_id = ? LIMIT 1`,
		res.CommandID,
	).Scan(&prevOrderID, &prevOrderNo, &prevDev, &prevPortNo, &prevPortID, &prevSuccess, &prevCode, &prevAt)
	if recErr != nil && !errors.Is(recErr, sql.ErrNoRows) {
		return false, recErr
	}
	if recErr == nil {
		if prevOrderID != res.ChargeOrderID ||
			!prevOrderNo.Valid || prevOrderNo.String != res.OrderNo ||
			!prevDev.Valid || prevDev.String != res.DeviceID ||
			!prevPortNo.Valid || uint8(prevPortNo.Int64) != res.PortNo ||
			!prevPortID.Valid || uint64(prevPortID.Int64) != res.PortID ||
			prevSuccess != res.Success ||
			!prevCode.Valid || uint8(prevCode.Int64) != res.ResultCode ||
			!prevAt.Valid || !prevAt.Time.UTC().Equal(occurredUTC) {
			return false, ErrConflict
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return true, nil
	}
	if order.businessStatus != "pending_start" {
		return false, ErrConflict
	}

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO charge_start_receipt (charge_order_id, command_id, order_no, device_id, port_no, port_id, success, result_code, occurred_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		res.ChargeOrderID, res.CommandID, res.OrderNo, res.DeviceID, res.PortNo, res.PortID,
		res.Success, res.ResultCode, dbtime.FormatMySQLParam(occurredUTC),
	); err != nil {
		if mysql.IsUniqueViolation(err) {
			return false, ErrConflict
		}
		return false, err
	}

	var eventName, streamName string
	if res.Success {
		if err := acceptStart(ctx, tx, res, order, occurredUTC); err != nil {
			return false, err
		}
		eventName = "start_acked"
		streamName = "charge_started_stream"
	} else {
		if err := rejectStart(ctx, tx, res, payID, payUser, payMethod, lockedWallet, occurredUTC); err != nil {
			return false, err
		}
		eventName = "start_rejected"
		streamName = "charge_start_rejected_stream"
	}

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO charge_event_log (charge_order_id, event_id, event, actor, detail, occurred_at)
		 VALUES (?, ?, ?, 'gateway', ?, ?)`,
		res.ChargeOrderID, res.CommandID, eventName,
		fmt.Sprintf("device=%s port=%d result=%d", res.DeviceID, res.PortNo, res.ResultCode),
		dbtime.FormatMySQLParam(occurredUTC),
	); err != nil {
		return false, err
	}
	outRes := *res
	outRes.OccurredAt = occurredUTC
	if err := eventoutbox.Enqueue(ctx, tx, res.CommandID, streamName, outRes); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return false, nil
}

func acceptStart(ctx context.Context, tx *sql.Tx, res *StartResult, order *lockedOrder, at time.Time) error {
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE card_operation SET status = 'confirmed', confirmed_at = ?
		 WHERE charge_order_id = ? AND kind = 'start' AND status = 'confirming'`,
		dbtime.FormatMySQLParam(at), res.ChargeOrderID,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO active_port_charge (port_id, device_id, port_no, charge_order_id, user_id, started_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		res.PortID, res.DeviceID, res.PortNo, res.ChargeOrderID, order.userID, dbtime.FormatMySQLParam(at),
	); err != nil {
		if mysql.IsUniqueViolation(err) {
			return ErrConflict
		}
		return err
	}
	upd, err := tx.ExecContext(
		ctx,
		`UPDATE charge_order SET business_status = 'charging', started_at = ?
		 WHERE id = ? AND order_no = ? AND business_status = 'pending_start' AND deleted_at IS NULL`,
		dbtime.FormatMySQLParam(at), res.ChargeOrderID, res.OrderNo,
	)
	if err != nil {
		return err
	}
	if aff, _ := upd.RowsAffected(); aff != 1 {
		return ErrConflict
	}
	return nil
}

func rejectStart(ctx context.Context, tx *sql.Tx, res *StartResult, payID, payUser uint64, payMethod string, lockedWallet *wallet.LockedWallet, at time.Time) error {
	reason := fmt.Sprintf("device START rejected: %d", res.ResultCode)
	upd, err := tx.ExecContext(
		ctx,
		`UPDATE charge_order SET business_status = 'failed', failure_reason = ?
		 WHERE id = ? AND order_no = ? AND business_status = 'pending_start' AND deleted_at IS NULL`,
		reason, res.ChargeOrderID, res.OrderNo,
	)
	if err != nil {
		return err
	}
	if aff, _ := upd.RowsAffected(); aff != 1 {
		return ErrConflict
	}

	var total, paid, refunded int64
	var txID sql.NullString
	var status string
	if err := tx.QueryRowContext(
		ctx,
		`SELECT total_cents, paid_cents, refunded_cents, wechat_transaction_id, CAST(status AS CHAR)
		 FROM payment_order
		 WHERE id = ? AND biz_type = 'charge' AND biz_id = ? AND user_id = ? AND pay_method = ? AND deleted_at IS NULL
		 LIMIT 1 FOR UPDATE`,
		payID, res.ChargeOrderID, payUser, payMethod,
	).Scan(&total, &paid, &refunded, &txID, &status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrConflict
		}
		return err
	}
	if refunded < 0 || refunded > paid || paid > total {
		return ErrConflict
	}
	remaining := paid - refunded
	if refunded == 0 && remaining == paid && paid > 0 {
		restored, rErr := payment.RestoreFullRefund(ctx, tx, payID, payUser, res.OrderNo)
		if rErr != nil {
			if errors.Is(rErr, payment.ErrConflict) {
				return ErrConflict
			}
			return rErr
		}
		if restored {
			if _, err := tx.ExecContext(
				ctx,
				"UPDATE charge_order SET discount_cents = 0 WHERE id = ? AND order_no = ?",
				res.ChargeOrderID, res.OrderNo,
			); err != nil {
				return err
			}
		}
	}

	if lockedWallet != nil {
		if remaining > 0 {
			refundNo := "CSF" + res.CommandID
			if err := lockedWallet.Refund(ctx, tx, remaining, refundNo, reason); err != nil {
				return err
			}
			ok, err := funding.ConfirmBalanceRefund(ctx, tx, payID, payUser, res.ChargeOrderID, paid, paid)
			if err != nil {
				return err
			}
			if !ok {
				return ErrConflict
			}
			if err := funding.RecordChargeRefund(ctx, tx, funding.ChargeRefund{
				Number:  refundNo,
				Payment: payID,
				User:    payUser,
				Order:   res.ChargeOrderID,
				Cents:   remaining,
				Reason:  reason,
				Status:  "success",
			}); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE card_operation SET status = 'failed', failure_reason = ?, confirmed_at = ?
			 WHERE charge_order_id = ? AND kind = 'start'`,
			reason, dbtime.FormatMySQLParam(at), res.ChargeOrderID,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(
			ctx,
			"UPDATE card_charge SET active_port = NULL WHERE charge_order_id = ?",
			res.ChargeOrderID,
		); err != nil {
			return err
		}
		return nil
	}

	if payMethod != "wechat" || status != "paid" || remaining <= 0 || total <= 0 || paid > total-refunded || !txID.Valid || txID.String == "" {
		return ErrConflict
	}
	h := sha256.New()
	h.Write([]byte("start-failure\x00"))
	h.Write([]byte(res.CommandID))
	suffix := hex.EncodeToString(h.Sum(nil)[:16])
	refundNo := "RF" + suffix
	eventID := "R" + suffix
	if err := funding.RecordChargeRefund(ctx, tx, funding.ChargeRefund{
		Number:  refundNo,
		Payment: payID,
		User:    payUser,
		Order:   res.ChargeOrderID,
		Cents:   remaining,
		Reason:  reason,
		Status:  "pending",
	}); err != nil {
		return err
	}
	return eventoutbox.Enqueue(ctx, tx, eventID, "refund_required_stream", map[string]any{
		"event_id":         eventID,
		"refund_no":        refundNo,
		"payment_order_id": payID,
		"charge_order_id":  res.ChargeOrderID,
		"order_no":         res.OrderNo,
		"amount_cents":     remaining,
	})
}

type startedReply struct {
	OrderNo   string `json:"order_no"`
	CommandID string `json:"command_id"`
}

// StartSyncDispatch 按主键游标拉取待启动订单并逐笔请求 Gateway 下发设备启动命令。
func StartSyncDispatch(ctx context.Context, db *sql.DB, gw *serviceclient.Client, cursor *uint64) error {
	orders, err := PendingPaidStarts(ctx, db, *cursor)
	if err != nil {
		return fmt.Errorf("读取已支付订单失败: %w", err)
	}
	if len(orders) == 0 {
		*cursor = 0
		return nil
	}
	prev := *cursor
	for _, row := range orders {
		if row.ID <= prev || row.OrderNo == "" {
			return errors.New("待启动订单游标不一致")
		}
		prev = row.ID
	}
	var firstErr error
	for _, row := range orders {
		*cursor = row.ID
		reply, callErr := serviceclient.DoJSON[startedReply](
			ctx, gw, http.MethodPost,
			[]string{"api", "v1", "internal", "charge-orders", "start"},
			nil, map[string]string{"order_no": row.OrderNo},
		)
		if callErr != nil {
			if firstErr == nil {
				firstErr = callErr
			}
			continue
		}
		if reply.OrderNo != row.OrderNo || reply.CommandID == "" {
			if firstErr == nil {
				firstErr = errors.New("Gateway 未返回原订单的启动命令")
			}
		}
	}
	return firstErr
}

type startCommandRow struct {
	CommandID     string     `json:"command_id"`
	ChargeOrderID uint64     `json:"charge_order_id"`
	OrderNo       string     `json:"order_no"`
	DeviceID      string     `json:"device_id"`
	PortNo        uint8      `json:"port_no"`
	PortID        *int64     `json:"port_id"`
	Status        string     `json:"status"`
	ResultCode    *int16     `json:"result_code"`
	AckAt         *time.Time `json:"ack_at"`
}

type startCommandPage struct {
	Items []startCommandRow `json:"items"`
}

type compensationReply struct {
	Accepted bool `json:"accepted"`
}

// StartSyncResults 从 Gateway 拉取待同步启动回执并在 Central 提交后确认或触发补偿。
func StartSyncResults(ctx context.Context, db *sql.DB, gw *serviceclient.Client) error {
	page, err := serviceclient.DoJSON[startCommandPage](
		ctx, gw, http.MethodGet,
		[]string{"api", "v1", "internal", "start-results"},
		nil, nil,
	)
	if err != nil {
		return err
	}
	if len(page.Items) > 50 {
		return errors.New("待同步启动回执超过原有批量")
	}

	var reported []string
	failed := 0
	for _, row := range page.Items {
		res, category := row.toStartResult()
		if category == "" {
			if _, applyErr := ApplyStartResult(ctx, db, res); applyErr == nil {
				reported = append(reported, row.CommandID)
				continue
			} else if errors.Is(applyErr, ErrConflict) && res.Success {
				comp, cErr := serviceclient.DoJSON[compensationReply](
					ctx, gw, http.MethodPost,
					[]string{"api", "v1", "internal", "charge-orders", res.OrderNo, "compensate"},
					nil, map[string]string{"command_id": res.CommandID},
				)
				if cErr != nil || !comp.Accepted {
					slog.Warn("Gateway 未确认启动补偿", "order_no", res.OrderNo, "error", cErr)
				}
				category = "unknown"
			} else {
				category = "retry"
			}
		}
		failed++
		DeferSyncDelivery(ctx, gw, "start", row.CommandID, category)
	}
	if len(reported) > 0 {
		if _, err := serviceclient.DoJSON[any](
			ctx, gw, http.MethodPost,
			[]string{"api", "v1", "internal", "start-results", "mark-reported"},
			nil, map[string]any{"command_ids": reported},
		); err != nil {
			return err
		}
	}
	if failed > 0 {
		return fmt.Errorf("启动回执批次有 %d 条等待重试或核实", failed)
	}
	return nil
}

func (c startCommandRow) toStartResult() (*StartResult, string) {
	if c.PortID == nil || *c.PortID <= 0 || c.ResultCode == nil || *c.ResultCode < 0 || *c.ResultCode > 255 || c.AckAt == nil {
		return nil, "invalid"
	}
	code := uint8(*c.ResultCode)
	success := c.Status == "acked"
	if success != (code == 0) {
		return nil, "invalid"
	}
	if code > 3 {
		return nil, "unknown"
	}
	res := &StartResult{
		CommandID:     c.CommandID,
		ChargeOrderID: c.ChargeOrderID,
		OrderNo:       c.OrderNo,
		DeviceID:      c.DeviceID,
		PortNo:        c.PortNo,
		PortID:        uint64(*c.PortID),
		ResultCode:    code,
		Success:       success,
		OccurredAt:    dbtime.UTCMillis(*c.AckAt),
	}
	if !res.ValidRequest(res.OrderNo) {
		return nil, "retry"
	}
	return res, ""
}
