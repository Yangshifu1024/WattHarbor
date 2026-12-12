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

	"go.laravel.com/db"

	"wattharbor/internal/domain/payment"
	"wattharbor/internal/domain/wallet"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/outbox"
	"wattharbor/internal/platform/serviceclient"
	"wattharbor/internal/protocol/dc589"
)

// PendingOrder 描述待自动下发启动的已付清充电订单项。
type PendingOrder struct {
	ID      uint64 `db:"id" json:"id"`
	OrderNo string `db:"order_no" json:"order_no"`
}

// StartAuthorization 描述核实全额到账与冻结执行量后返给 Gateway 的启动授权。
type StartAuthorization struct {
	ChargeOrderID    uint64 `db:"charge_order_id" json:"charge_order_id"`
	OrderNo          string `db:"order_no" json:"order_no"`
	UserID           uint64 `db:"user_id" json:"user_id"`
	DeviceID         string `db:"device_id" json:"device_id"`
	PortNo           uint8  `db:"port_no" json:"port_no"`
	PaymentOrderID   uint64 `db:"payment_order_id" json:"payment_order_id"`
	ChargeMode       uint8  `db:"charge_mode" json:"charge_mode"`
	ChargeQuantity   uint16 `db:"charge_quantity" json:"charge_quantity"`
	ConsumerType     uint8  `json:"consumer_type"`
	CardNumber       uint32 `json:"card_number"`
	CardBalanceUnits uint16 `json:"card_balance_units"`
}

type authOrderEntity struct {
	ChargeOrderID  uint64 `db:"id"`
	OrderNo        string `db:"order_no"`
	UserID         uint64 `db:"user_id"`
	DeviceID       string `db:"device_id"`
	PortNo         uint8  `db:"port_no"`
	PaymentOrderID uint64 `db:"payment_order_id"`
	ChargeMode     uint8  `db:"charge_mode"`
	ChargeQuantity uint16 `db:"charge_quantity"`
}

type startCardSnapEntity struct {
	CardNo           string `db:"card_no"`
	WalletAfterCents int64  `db:"wallet_after_cents"`
}

type startPaymentLockEntity struct {
	ID        uint64 `db:"id"`
	UserID    uint64 `db:"user_id"`
	PayMethod string `db:"pay_method"`
}

type startReceiptRowEntity struct {
	ChargeOrderID uint64         `db:"charge_order_id"`
	OrderNo       sql.NullString `db:"order_no"`
	DeviceID      sql.NullString `db:"device_id"`
	PortNo        sql.NullInt64  `db:"port_no"`
	PortID        sql.NullInt64  `db:"port_id"`
	Success       bool           `db:"success"`
	ResultCode    sql.NullInt64  `db:"result_code"`
	OccurredAt    sql.NullTime   `db:"occurred_at"`
}

type rejectPaymentRowEntity struct {
	TotalCents          int64          `db:"total_cents"`
	PaidCents           int64          `db:"paid_cents"`
	RefundedCents       int64          `db:"refunded_cents"`
	WechatTransactionID sql.NullString `db:"wechat_transaction_id"`
	Status              string         `db:"status"`
}

// ErrOrderNotPaid 表示订单未付清、状态非待启动或冻结卡号无效。
var ErrOrderNotPaid = errors.New("order is not fully paid")

// ErrCardSnapshotInvalid 表示刷卡启动快照关联卡号无效。
var ErrCardSnapshotInvalid = errors.New("冻结卡号无效")

// PendingPaidStarts 按主键游标查询支付意图、支付单和订单三方一致的待启动订单（每次最多 100 条）。
func PendingPaidStarts(ctx context.Context, sqlDB *sql.DB, afterID uint64) ([]PendingOrder, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	items, err := db.Select[PendingOrder](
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
	if items == nil {
		items = make([]PendingOrder, 0)
	}
	return items, nil
}

// AuthorizeStart 核对充电订单归属、支付到账及执行参数，并返回设备启动所需的 consumer/card 授权信息。
func AuthorizeStart(ctx context.Context, sqlDB *sql.DB, orderNo string) (*StartAuthorization, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	row, err := db.SelectOne[authOrderEntity](
		ctx,
		`SELECT c.id, c.order_no, c.user_id, c.device_id, c.port_no, p.id AS payment_order_id, c.charge_mode, c.charge_quantity
		 FROM charge_order c JOIN payment_order p ON p.id = c.payment_order_id
		 AND p.biz_type = 'charge' AND p.biz_id = c.id AND p.user_id = c.user_id AND p.status = 'paid'
		 WHERE c.order_no = ? AND c.business_status = 'pending_start' AND c.deleted_at IS NULL
		 AND p.paid_cents >= p.total_cents AND p.total_cents > 0 AND p.deleted_at IS NULL
		 AND ((c.charge_mode IN (0, 4) AND c.charge_quantity BETWEEN 1 AND 4320)
		 OR (c.charge_mode = 1 AND c.charge_quantity BETWEEN 1000 AND 65000))
		 LIMIT 1`,
		orderNo,
	)
	if db.IsNotFound(err) {
		return nil, ErrOrderNotPaid
	}
	if err != nil {
		return nil, err
	}
	auth := StartAuthorization{
		ChargeOrderID:  row.ChargeOrderID,
		OrderNo:        row.OrderNo,
		UserID:         row.UserID,
		DeviceID:       row.DeviceID,
		PortNo:         row.PortNo,
		PaymentOrderID: row.PaymentOrderID,
		ChargeMode:     row.ChargeMode,
		ChargeQuantity: row.ChargeQuantity,
	}

	card, cardErr := db.Table("card_charge").
		Select("card_no", "wallet_after_cents").
		WhereEq("charge_order_id", auth.ChargeOrderID).
		First[startCardSnapEntity](ctx)
	if db.IsNotFound(cardErr) {
		auth.ConsumerType = 2
		return &auth, nil
	}
	if cardErr != nil {
		return nil, cardErr
	}
	cardNum, parseErr := strconv.ParseUint(card.CardNo, 10, 32)
	if parseErr != nil || cardNum == 0 {
		return nil, ErrCardSnapshotInvalid
	}
	auth.ConsumerType = 3
	auth.CardNumber = uint32(cardNum)
	auth.CardBalanceUnits = dc589.CardBalanceUnits(card.WalletAfterCents)
	return &auth, nil
}

// ApplyStartResult 在 READ COMMITTED 事务中按钱包->卡会话->支付单->订单次序加锁并持久化启动回执；精确重放返回 true。
func ApplyStartResult(ctx context.Context, sqlDB *sql.DB, res *StartReply) (bool, error) {
	if res == nil || res.PortID > math.MaxInt64 || res.ResultCode > 3 || res.Success != (res.ResultCode == 0) {
		return false, ErrConflict
	}
	occurredUTC := dbtime.UTCMillis(res.OccurredAt)
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return false, err
	}

	return db.TransactionValue(mysql.ReadCommitted(ctx), func(ctx context.Context) (bool, error) {
		payInfo, err := db.SelectOne[startPaymentLockEntity](
			ctx,
			`SELECT p.id, p.user_id, CAST(p.pay_method AS CHAR) AS pay_method
			 FROM payment_order p JOIN charge_order c ON c.payment_order_id = p.id AND c.id = ?
			 WHERE p.biz_type = 'charge' AND p.biz_id = c.id AND p.user_id = c.user_id AND p.deleted_at IS NULL LIMIT 1`,
			res.ChargeOrderID,
		)
		if db.IsNotFound(err) {
			return false, ErrConflict
		}
		if err != nil {
			return false, err
		}

		var lockedWallet *wallet.LockedWallet
		if payInfo.PayMethod == "balance" {
			lockedWallet, err = wallet.LockCtx(ctx, payInfo.UserID)
			if err != nil {
				return false, err
			}
		}
		if err := lockCardCtx(ctx, res.ChargeOrderID); err != nil {
			return false, err
		}
		var rejectedPay rejectPaymentRowEntity
		if !res.Success {
			rejectedPay, err = lockRejectedStartPaymentCtx(ctx, res.ChargeOrderID, payInfo)
			if err != nil {
				return false, err
			}
		}
		order, err := lockOrderCtx(ctx, res.ChargeOrderID, res.OrderNo)
		if db.IsNotFound(err) {
			return false, ErrConflict
		}
		if err != nil {
			return false, err
		}
		if order.deviceID != res.DeviceID || order.portNo != res.PortNo || order.userID != payInfo.UserID || order.paymentOrderID == nil || *order.paymentOrderID != payInfo.ID {
			return false, ErrConflict
		}

		prev, recErr := db.Table("charge_start_receipt").
			Select("charge_order_id", "order_no", "device_id", "port_no", "port_id", "success", "result_code", "occurred_at").
			WhereEq("command_id", res.CommandID).
			First[startReceiptRowEntity](ctx)
		if recErr != nil && !db.IsNotFound(recErr) {
			return false, recErr
		}
		if recErr == nil {
			if prev.ChargeOrderID != res.ChargeOrderID ||
				!prev.OrderNo.Valid || prev.OrderNo.String != res.OrderNo ||
				!prev.DeviceID.Valid || prev.DeviceID.String != res.DeviceID ||
				!prev.PortNo.Valid || uint8(prev.PortNo.Int64) != res.PortNo ||
				!prev.PortID.Valid || uint64(prev.PortID.Int64) != res.PortID ||
				prev.Success != res.Success ||
				!prev.ResultCode.Valid || uint8(prev.ResultCode.Int64) != res.ResultCode ||
				!prev.OccurredAt.Valid || !prev.OccurredAt.Time.UTC().Equal(occurredUTC) {
				return false, ErrConflict
			}
			return true, nil
		}
		if order.businessStatus != "pending_start" {
			return false, ErrConflict
		}

		if err := db.Table("charge_start_receipt").Insert(ctx, db.Values{
			"charge_order_id": res.ChargeOrderID,
			"command_id":      res.CommandID,
			"order_no":        res.OrderNo,
			"device_id":       res.DeviceID,
			"port_no":         res.PortNo,
			"port_id":         res.PortID,
			"success":         res.Success,
			"result_code":     res.ResultCode,
			"occurred_at":     dbtime.FormatMySQLParam(occurredUTC),
		}); err != nil {
			if mysql.IsUniqueViolation(err) {
				return false, ErrConflict
			}
			return false, err
		}

		var eventName, streamName string
		if res.Success {
			if err := acceptStartCtx(ctx, res, order, occurredUTC); err != nil {
				return false, err
			}
			eventName = "start_acked"
			streamName = "charge_started_stream"
		} else {
			if err := rejectStartCtx(ctx, res, payInfo, rejectedPay, lockedWallet, order.insuranceFeeCents, occurredUTC); err != nil {
				return false, err
			}
			eventName = "start_rejected"
			streamName = "charge_start_rejected_stream"
		}

		if err := db.Table("charge_event_log").Insert(ctx, db.Values{
			"charge_order_id": res.ChargeOrderID,
			"event_id":        res.CommandID,
			"event":           eventName,
			"actor":           "gateway",
			"detail":          fmt.Sprintf("device=%s port=%d result=%d", res.DeviceID, res.PortNo, res.ResultCode),
			"occurred_at":     dbtime.FormatMySQLParam(occurredUTC),
		}); err != nil {
			return false, err
		}
		outRes := *res
		outRes.OccurredAt = occurredUTC
		if err := outbox.EnqueueCtx(ctx, res.CommandID, streamName, outRes); err != nil {
			return false, err
		}
		return false, nil
	})
}

func acceptStartCtx(ctx context.Context, res *StartReply, order *lockedOrderEntity, at time.Time) error {
	atParam := dbtime.FormatMySQLParam(at)
	if _, err := db.Table("card_operation").
		WhereEq("charge_order_id", res.ChargeOrderID).
		WhereEq("kind", "start").
		WhereEq("status", "confirming").
		Update(ctx, db.Values{
			"status":       "confirmed",
			"confirmed_at": atParam,
		}); err != nil {
		return err
	}
	if err := db.Table("active_port_charge").Insert(ctx, db.Values{
		"port_id":         res.PortID,
		"device_id":       res.DeviceID,
		"port_no":         res.PortNo,
		"charge_order_id": res.ChargeOrderID,
		"user_id":         order.userID,
		"started_at":      atParam,
	}); err != nil {
		if mysql.IsUniqueViolation(err) {
			return ErrConflict
		}
		return err
	}
	aff, err := db.Table("charge_order").
		WhereEq("id", res.ChargeOrderID).
		WhereEq("order_no", res.OrderNo).
		WhereEq("business_status", "pending_start").
		WhereNull("deleted_at").
		Update(ctx, db.Values{
			"business_status": "charging",
			"started_at":      atParam,
		})
	if err != nil {
		return err
	}
	if aff != 1 {
		return ErrConflict
	}
	return nil
}

// lockRejectedStartPaymentCtx 在锁定订单前读取退款所需的支付事实，沿用结算与渠道退款的锁序。
func lockRejectedStartPaymentCtx(ctx context.Context, orderID uint64, pay startPaymentLockEntity) (rejectPaymentRowEntity, error) {
	row, err := db.Table("payment_order").
		Select("total_cents", "paid_cents", "refunded_cents", "wechat_transaction_id").
		SelectRaw("CAST(status AS CHAR) AS status").
		WhereEq("id", pay.ID).
		WhereEq("biz_type", "charge").
		WhereEq("biz_id", orderID).
		WhereEq("user_id", pay.UserID).
		WhereEq("pay_method", pay.PayMethod).
		WhereNull("deleted_at").
		LockForUpdate().
		First[rejectPaymentRowEntity](ctx)
	if db.IsNotFound(err) {
		return rejectPaymentRowEntity{}, ErrConflict
	}
	return row, err
}

func rejectStartCtx(ctx context.Context, res *StartReply, pay startPaymentLockEntity, payRow rejectPaymentRowEntity, lockedWallet *wallet.LockedWallet, insuranceFeeCents int64, at time.Time) error {
	payID, payUser, payMethod := pay.ID, pay.UserID, pay.PayMethod
	reason := fmt.Sprintf("device START rejected: %d", res.ResultCode)
	aff, err := db.Table("charge_order").
		WhereEq("id", res.ChargeOrderID).
		WhereEq("order_no", res.OrderNo).
		WhereEq("business_status", "pending_start").
		WhereNull("deleted_at").
		Update(ctx, db.Values{
			"business_status": "failed",
			"failure_reason":  reason,
		})
	if err != nil {
		return err
	}
	if aff != 1 {
		return ErrConflict
	}

	if payRow.RefundedCents < 0 || payRow.RefundedCents > payRow.PaidCents || payRow.PaidCents > payRow.TotalCents {
		return ErrConflict
	}
	remaining := payRow.PaidCents - payRow.RefundedCents
	if payRow.RefundedCents == 0 && remaining == payRow.PaidCents && payRow.PaidCents > 0 {
		restored, rErr := payment.RestoreFullRefundCtx(ctx, payID, payUser, res.OrderNo)
		if rErr != nil {
			if errors.Is(rErr, payment.ErrConflict) {
				return ErrConflict
			}
			return rErr
		}
		if restored {
			if _, err := db.Table("charge_order").
				WhereEq("id", res.ChargeOrderID).
				WhereEq("order_no", res.OrderNo).
				Update(ctx, db.Values{"discount_cents": 0}); err != nil {
				return err
			}
			if _, err := db.Table("payment_order").
				WhereEq("id", payID).
				Update(ctx, db.Values{
					"discount_cents":  0,
					"coupon_grant_id": nil,
				}); err != nil {
				return err
			}
		}
	}

	if lockedWallet != nil {
		if remaining > 0 {
			refundNo := "CSF" + res.CommandID
			if err := lockedWallet.RefundCtx(ctx, remaining, refundNo, reason); err != nil {
				return err
			}
			ok, err := payment.ConfirmBalanceRefundCtx(ctx, payID, payUser, res.ChargeOrderID, payRow.PaidCents, payRow.PaidCents)
			if err != nil {
				return err
			}
			if !ok {
				return ErrConflict
			}
			if err := payment.RecordChargeRefundCtx(ctx, payment.ChargeRefund{
				Number:       refundNo,
				Payment:      payID,
				User:         payUser,
				Order:        res.ChargeOrderID,
				Cents:        remaining,
				InsuranceFee: min(insuranceFeeCents, remaining),
				Reason:       reason,
				Status:       "success",
			}); err != nil {
				return err
			}
		}
		if _, err := db.Table("card_operation").
			WhereEq("charge_order_id", res.ChargeOrderID).
			WhereEq("kind", "start").
			Update(ctx, db.Values{
				"status":         "failed",
				"failure_reason": reason,
				"confirmed_at":   dbtime.FormatMySQLParam(at),
			}); err != nil {
			return err
		}
		_, err := db.Table("card_charge").
			WhereEq("charge_order_id", res.ChargeOrderID).
			Update(ctx, db.Values{"active_port": nil})
		return err
	}

	if payMethod != "wechat" || payRow.Status != "paid" || remaining <= 0 || payRow.TotalCents <= 0 || payRow.PaidCents > payRow.TotalCents-payRow.RefundedCents || !payRow.WechatTransactionID.Valid || payRow.WechatTransactionID.String == "" {
		return ErrConflict
	}
	h := sha256.New()
	h.Write([]byte("start-failure\x00"))
	h.Write([]byte(res.CommandID))
	suffix := hex.EncodeToString(h.Sum(nil)[:16])
	refundNo := "RF" + suffix
	eventID := "R" + suffix
	if err := payment.RecordChargeRefundCtx(ctx, payment.ChargeRefund{
		Number:       refundNo,
		Payment:      payID,
		User:         payUser,
		Order:        res.ChargeOrderID,
		Cents:        remaining,
		InsuranceFee: min(insuranceFeeCents, remaining),
		Reason:       reason,
		Status:       "pending",
	}); err != nil {
		return err
	}
	return outbox.EnqueueCtx(ctx, eventID, "refund_required_stream", map[string]any{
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
func StartSyncDispatch(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client, cursor *uint64) error {
	orders, err := PendingPaidStarts(ctx, sqlDB, *cursor)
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

type startCommandEntity struct {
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
	Items []startCommandEntity `json:"items"`
}

type compensationReply struct {
	Accepted bool `json:"accepted"`
}

// StartSyncResults 从 Gateway 拉取待同步启动回执并在 Central 提交后确认或触发补偿。
func StartSyncResults(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client) error {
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
			if _, applyErr := ApplyStartResult(ctx, sqlDB, res); applyErr == nil {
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
		if err := DeferSyncDelivery(ctx, gw, "start", row.CommandID, category); err != nil {
			slog.Warn("Gateway 未确认启动回执退避", "command_id", row.CommandID, "category", category, "error", err)
		}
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

func (c startCommandEntity) toStartResult() (*StartReply, string) {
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
	res := &StartReply{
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
