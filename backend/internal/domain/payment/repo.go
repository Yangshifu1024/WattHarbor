package payment

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"wattharbor/internal/domain/funding"
	"wattharbor/internal/domain/marketing"
	"wattharbor/internal/domain/wallet"
	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/eventoutbox"
	"wattharbor/internal/platform/mysql"
)

var (
	// ErrConflict 表示已验证付款与原支付申请或状态不一致。
	ErrConflict = errors.New("已验证付款与原支付申请不一致")
	// ErrOrderNumber 表示充电订单号冲突或设备编号非法。
	ErrOrderNumber = errors.New("充电订单号冲突或设备编号无效")
)

// CallbackReply 描述支付回调入账完成后的结果。
type CallbackReply struct {
	ChargeOrderID  *uint64 `json:"charge_order_id,omitempty"`
	ChargeOrderNo  *string `json:"charge_order_no,omitempty"`
	RefundRequired bool    `json:"refund_required"`
	Replayed       bool    `json:"replayed"`
}

type lockedPayment struct {
	id          uint64
	userID      uint64
	bizID       uint64
	bizType     string
	status      string
	transaction sql.NullString
	totalCents  int64
	paidCents   int64
}

type lockedIntent struct {
	id         string
	userID     uint64
	paymentID  uint64
	portNo     uint8
	deviceID   string
	portCode   string
	totalCents int64
	discount   int64
	openid     []byte
	status     string
	expiresAt  time.Time
	orderID    sql.NullInt64
	couponID   sql.NullInt64
	mode       uint8
	quantity   uint16
	snapshot   string
}

// ApplyVerifiedPayment 在 READ COMMITTED 事务内按严格锁序完成已验签微信/模拟回调入账与权益履约。
func ApplyVerifiedPayment(ctx context.Context, db *sql.DB, verified paychannel.VerifiedPayment) (CallbackReply, error) {
	if !validVerifiedPayment(verified) {
		return CallbackReply{}, ErrConflict
	}
	at := dbtime.UTCMillis(verified.At)
	dig := VerifiedPaymentDigest(verified)

	var payID, userID uint64
	var kind, initStatus string
	err := db.QueryRowContext(
		ctx,
		"SELECT id, user_id, CAST(biz_type AS CHAR), CAST(status AS CHAR) FROM payment_order WHERE order_no = ? AND pay_method = 'wechat' AND deleted_at IS NULL LIMIT 1",
		verified.OrderNo,
	).Scan(&payID, &userID, &kind, &initStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return CallbackReply{}, ErrConflict
	}
	if err != nil {
		return CallbackReply{}, err
	}

	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return CallbackReply{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var lockedW *wallet.LockedWallet
	if kind == "wallet_recharge" && initStatus == "initiated" {
		lockedW, err = wallet.Lock(ctx, tx, userID)
		if err != nil {
			return CallbackReply{}, err
		}
	}

	payment, err := lockPaymentOrder(ctx, tx, payID, verified.OrderNo)
	if err != nil {
		return CallbackReply{}, err
	}
	if payment.userID != userID || payment.bizType != kind || payment.totalCents != verified.Cents {
		return CallbackReply{}, ErrConflict
	}

	var savedDigest sql.NullString
	hasPrev := false
	err = tx.QueryRowContext(
		ctx,
		"SELECT request_digest FROM payment_callback_idempotent WHERE wechat_transaction_id = ?",
		verified.Transaction,
	).Scan(&savedDigest)
	if err == nil {
		hasPrev = true
		if !savedDigest.Valid || savedDigest.String != dig {
			return CallbackReply{}, ErrConflict
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return CallbackReply{}, err
	}

	alreadyPaid := payment.status == "paid" || payment.status == "partial_refunded" || payment.status == "refunded"
	if alreadyPaid {
		if !hasPrev || !payment.transaction.Valid || payment.transaction.String != verified.Transaction || payment.paidCents != verified.Cents {
			return CallbackReply{}, ErrConflict
		}
	} else if payment.status != "initiated" || payment.bizID != 0 || payment.paidCents != 0 || hasPrev {
		return CallbackReply{}, ErrConflict
	}

	var reply CallbackReply
	switch payment.bizType {
	case "charge":
		reply, err = applyChargePayment(ctx, tx, payment, verified, dig, at, alreadyPaid)
	case "wallet_recharge":
		reply, err = applyRechargePayment(ctx, tx, payment, verified, dig, at, lockedW)
	default:
		return CallbackReply{}, ErrConflict
	}
	if err != nil {
		return CallbackReply{}, err
	}
	if err := tx.Commit(); err != nil {
		return CallbackReply{}, err
	}
	return reply, nil
}

func lockPaymentOrder(ctx context.Context, tx *sql.Tx, id uint64, orderNo string) (lockedPayment, error) {
	var p lockedPayment
	err := tx.QueryRowContext(
		ctx,
		`SELECT id, user_id, biz_id, CAST(biz_type AS CHAR) AS kind, CAST(status AS CHAR) AS status,
		 wechat_transaction_id, total_cents, paid_cents FROM payment_order
		 WHERE id = ? AND order_no = ? AND pay_method = 'wechat' AND deleted_at IS NULL LIMIT 1 FOR UPDATE`,
		id, orderNo,
	).Scan(&p.id, &p.userID, &p.bizID, &p.bizType, &p.status, &p.transaction, &p.totalCents, &p.paidCents)
	if errors.Is(err, sql.ErrNoRows) {
		return lockedPayment{}, ErrConflict
	}
	return p, err
}

func lockPaymentIntent(ctx context.Context, tx *sql.Tx, merchantOrderNo string) (lockedIntent, error) {
	var it lockedIntent
	err := tx.QueryRowContext(
		ctx,
		`SELECT intent_id, user_id, payment_order_id, port_no, device_id, port_code, total_cents, discount_cents, openid,
		 CAST(status AS CHAR) AS status, expires_at, charge_order_id, coupon_grant_id, charge_mode, charge_quantity, pricing_snapshot
		 FROM charge_payment_intent WHERE merchant_order_no = ? FOR UPDATE`,
		merchantOrderNo,
	).Scan(
		&it.id, &it.userID, &it.paymentID, &it.portNo, &it.deviceID, &it.portCode, &it.totalCents, &it.discount, &it.openid,
		&it.status, &it.expiresAt, &it.orderID, &it.couponID, &it.mode, &it.quantity, &it.snapshot,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return lockedIntent{}, ErrConflict
	}
	it.expiresAt = it.expiresAt.UTC()
	return it, err
}

func applyChargePayment(ctx context.Context, tx *sql.Tx, payment lockedPayment, verified paychannel.VerifiedPayment, dig string, at time.Time, alreadyPaid bool) (CallbackReply, error) {
	intent, err := lockPaymentIntent(ctx, tx, verified.OrderNo)
	if err != nil {
		return CallbackReply{}, err
	}
	payable, ok := PayableCents(intent.totalCents, intent.discount)
	if !ok || intent.paymentID != payment.id || intent.userID != payment.userID ||
		string(intent.openid) != verified.OpenID || payable != payment.totalCents ||
		verified.Cents != payable || intent.quantity == 0 || intent.portNo == 0 {
		return CallbackReply{}, ErrConflict
	}

	if alreadyPaid {
		if intent.status == "refund_required" && !intent.orderID.Valid && payment.bizID == 0 {
			return CallbackReply{RefundRequired: true, Replayed: true}, nil
		}
		if intent.status != "paid" || !intent.orderID.Valid || uint64(intent.orderID.Int64) != payment.bizID || payment.bizID == 0 {
			return CallbackReply{}, ErrConflict
		}
		var ordNo string
		if err := tx.QueryRowContext(
			ctx,
			"SELECT order_no FROM charge_order WHERE id = ? AND payment_order_id = ? AND deleted_at IS NULL LIMIT 1",
			payment.bizID, payment.id,
		).Scan(&ordNo); err != nil {
			return CallbackReply{}, err
		}
		cid := payment.bizID
		return CallbackReply{
			ChargeOrderID: &cid,
			ChargeOrderNo: &ordNo,
			Replayed:      true,
		}, nil
	}

	if err := markPaymentPaid(ctx, tx, payment, verified, dig, at); err != nil {
		return CallbackReply{}, err
	}
	nowUTC := time.Now().UTC()
	if intent.status != "initiated" || at.After(intent.expiresAt) || nowUTC.After(intent.expiresAt) {
		if intent.couponID.Valid && intent.couponID.Int64 > 0 {
			if err := ReleaseReservation(ctx, tx, uint64(intent.couponID.Int64), intent.userID, intent.id, payment.id); err != nil {
				return CallbackReply{}, err
			}
		}
		if err := markLatePaymentRefund(ctx, tx, intent, payment, dig, at); err != nil {
			return CallbackReply{}, err
		}
		return CallbackReply{RefundRequired: true}, nil
	}

	orderID, orderNo, err := createChargeOrder(ctx, tx, intent, payment, at)
	if err != nil {
		return CallbackReply{}, err
	}
	if intent.couponID.Valid && intent.couponID.Int64 > 0 {
		if err := Redeem(ctx, tx, Redemption{
			GrantID:  uint64(intent.couponID.Int64),
			UserID:   intent.userID,
			Payment:  payment.id,
			IntentID: intent.id,
			Total:    intent.totalCents,
			Discount: intent.discount,
			OrderNo:  orderNo,
		}); err != nil {
			return CallbackReply{}, err
		}
	}

	evID := "P" + dig[:32]
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO charge_event_log (charge_order_id, event_id, event, actor, detail, occurred_at) VALUES (?, ?, 'payment_confirmed', 'payment_callback', 'verified payment callback', ?)",
		orderID, evID, dbtime.FormatMySQLParam(at),
	); err != nil {
		return CallbackReply{}, err
	}
	if err := eventoutbox.Enqueue(ctx, tx, evID, "charge_payment_confirmed_stream", map[string]any{
		"event_id":         evID,
		"charge_order_id":  orderID,
		"order_no":         orderNo,
		"payment_order_id": payment.id,
	}); err != nil {
		return CallbackReply{}, err
	}
	return CallbackReply{
		ChargeOrderID: &orderID,
		ChargeOrderNo: &orderNo,
	}, nil
}

func markPaymentPaid(ctx context.Context, tx *sql.Tx, payment lockedPayment, verified paychannel.VerifiedPayment, dig string, at time.Time) error {
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO payment_callback_idempotent (wechat_transaction_id, request_digest) VALUES (?, ?)",
		verified.Transaction, dig,
	); err != nil {
		if mysql.IsUniqueViolation(err) {
			return ErrConflict
		}
		return err
	}
	res, err := tx.ExecContext(
		ctx,
		"UPDATE payment_order SET status = 'paid', paid_cents = ?, wechat_transaction_id = ?, paid_at = ? WHERE id = ? AND order_no = ? AND status = 'initiated' AND total_cents = ? AND paid_cents = 0",
		verified.Cents, verified.Transaction, dbtime.FormatMySQLParam(at), payment.id, verified.OrderNo, verified.Cents,
	)
	if err != nil {
		return err
	}
	aff, err := res.RowsAffected()
	if err != nil || aff != 1 {
		return ErrConflict
	}
	return nil
}

func markLatePaymentRefund(ctx context.Context, tx *sql.Tx, intent lockedIntent, payment lockedPayment, dig string, at time.Time) error {
	res, err := tx.ExecContext(
		ctx,
		"UPDATE charge_payment_intent SET status = 'refund_required', paid_at = ? WHERE intent_id = ? AND status IN ('initiated', 'expired') AND charge_order_id IS NULL",
		dbtime.FormatMySQLParam(at), intent.id,
	)
	if err != nil {
		return err
	}
	if aff, _ := res.RowsAffected(); aff != 1 {
		return ErrConflict
	}
	evID := "R" + dig[:32]
	refundNo := "REF" + dig[:32]
	if err := funding.RecordChargeRefund(ctx, tx, funding.ChargeRefund{
		Number:  refundNo,
		Payment: payment.id,
		User:    intent.userID,
		Order:   0,
		Cents:   payment.totalCents,
		Reason:  "payment arrived after intent expired",
		Status:  "pending",
	}); err != nil {
		return err
	}
	return eventoutbox.Enqueue(ctx, tx, evID, "refund_required_stream", map[string]any{
		"event_id":         evID,
		"refund_no":        refundNo,
		"payment_order_id": payment.id,
		"amount_cents":     payment.totalCents,
	})
}

func createChargeOrder(ctx context.Context, tx *sql.Tx, intent lockedIntent, payment lockedPayment, at time.Time) (uint64, string, error) {
	orderNo, ok := ChargeOrderNo(intent.deviceID, intent.portNo, time.Now().UTC())
	if !ok {
		return 0, "", ErrOrderNumber
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM charge_order WHERE order_no = ? AND deleted_at IS NULL)", orderNo).Scan(&exists); err != nil {
		return 0, "", err
	}
	if exists {
		return 0, "", ErrOrderNumber
	}

	res, err := tx.ExecContext(
		ctx,
		`INSERT INTO charge_order (order_no, user_id, device_id, port_no, port_code, payment_order_id,
		 business_status, payment_status, charge_mode, charge_quantity, discount_cents, created_month)
		 VALUES (?, ?, ?, ?, ?, ?, 'pending_start', 'paid', ?, ?, ?, UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)`,
		orderNo, intent.userID, intent.deviceID, intent.portNo, intent.portCode, payment.id, intent.mode, intent.quantity, intent.discount,
	)
	if err != nil {
		return 0, "", err
	}
	id64, err := res.LastInsertId()
	if err != nil || id64 <= 0 {
		return 0, "", ErrConflict
	}
	orderID := uint64(id64)
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO charge_order_pricing (charge_order_id, payment_intent_id, user_id, port_code, pricing_snapshot) VALUES (?, ?, ?, ?, ?)",
		orderID, intent.id, intent.userID, intent.portCode, intent.snapshot,
	); err != nil {
		return 0, "", err
	}
	linkedRes, err := tx.ExecContext(
		ctx,
		"UPDATE payment_order SET biz_id = ? WHERE id = ? AND biz_id = 0 AND status = 'paid'",
		orderID, payment.id,
	)
	if err != nil {
		return 0, "", err
	}
	changedRes, err := tx.ExecContext(
		ctx,
		"UPDATE charge_payment_intent SET status = 'paid', paid_at = ?, charge_order_id = ? WHERE intent_id = ? AND status = 'initiated' AND charge_order_id IS NULL",
		dbtime.FormatMySQLParam(at), orderID, intent.id,
	)
	if err != nil {
		return 0, "", err
	}
	affL, _ := linkedRes.RowsAffected()
	affC, _ := changedRes.RowsAffected()
	if affL != 1 || affC != 1 {
		return 0, "", ErrConflict
	}
	return orderID, orderNo, nil
}

func applyRechargePayment(ctx context.Context, tx *sql.Tx, payment lockedPayment, verified paychannel.VerifiedPayment, dig string, at time.Time, w *wallet.LockedWallet) (CallbackReply, error) {
	var reqID string
	var userID uint64
	var cents int64
	err := tx.QueryRowContext(
		ctx,
		"SELECT request_id, user_id, amount_cents FROM wallet_recharge_request WHERE payment_order_id = ? LIMIT 1 FOR UPDATE",
		payment.id,
	).Scan(&reqID, &userID, &cents)
	if errors.Is(err, sql.ErrNoRows) {
		return CallbackReply{}, ErrConflict
	}
	if err != nil {
		return CallbackReply{}, err
	}
	var openIDBytes []byte
	err = tx.QueryRowContext(ctx, "SELECT openid FROM `user` WHERE id = ? AND deleted_at IS NULL", userID).Scan(&openIDBytes)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return CallbackReply{}, err
	}
	if payment.userID != userID || cents != verified.Cents || string(openIDBytes) != verified.OpenID {
		return CallbackReply{}, ErrConflict
	}
	if payment.status != "initiated" {
		return CallbackReply{Replayed: true}, nil
	}
	if w == nil {
		return CallbackReply{}, ErrConflict
	}
	if err := markPaymentPaid(ctx, tx, payment, verified, dig, at); err != nil {
		return CallbackReply{}, err
	}
	firstRecharge, err := w.CreditRecharge(ctx, tx, cents, reqID, "RC"+strings.ToUpper(dig[:32]))
	if err != nil {
		return CallbackReply{}, err
	}
	if firstRecharge {
		if err := marketing.GrantFor(ctx, tx, "first_recharge", userID, "recharge:"+reqID, cents, at); err != nil {
			return CallbackReply{}, err
		}
	}
	evID := "W" + dig[:32]
	if err := eventoutbox.Enqueue(ctx, tx, evID, "wallet_recharge_settled_stream", map[string]any{
		"event_id":            evID,
		"user_id":             userID,
		"payment_order_id":    payment.id,
		"recharge_request_id": reqID,
		"amount_cents":        cents,
	}); err != nil {
		return CallbackReply{}, err
	}
	return CallbackReply{}, nil
}

func validVerifiedPayment(v paychannel.VerifiedPayment) bool {
	for _, s := range []string{v.Provider, v.Merchant, v.App, v.OrderNo, v.Transaction, v.OpenID} {
		if s == "" || strings.ContainsRune(s, '\x00') {
			return false
		}
	}
	return len(v.OrderNo) <= 64 &&
		len(v.Transaction) <= 64 &&
		v.Cents > 0 &&
		v.At.Unix() != -62_135_596_800 &&
		!v.At.After(time.Now().UTC().Add(5*time.Minute))
}

// VerifiedPaymentDigest 使用 7 个固定字段（\x00 分隔）计算 SHA-256 幂等摘要，兼容重放通知。
func VerifiedPaymentDigest(v paychannel.VerifiedPayment) string {
	payload := strings.Join([]string{
		v.Provider,
		v.Merchant,
		v.App,
		v.OpenID,
		v.OrderNo,
		v.Transaction,
		fmt.Sprintf("%d", v.Cents),
	}, "\x00")
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

var beijingZone = time.FixedZone("Asia/Shanghai", 8*3600)

// ChargeOrderNo 按北京时间格式化生成 `CYYYYMMDDHHMMSS<device><port:02>` 订单号。
func ChargeOrderNo(device string, port uint8, nowUTC time.Time) (string, bool) {
	if device == "" || port < 1 || port > 99 {
		return "", false
	}
	for _, r := range device {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' {
			return "", false
		}
	}
	bj := nowUTC.UTC().In(beijingZone)
	num := fmt.Sprintf(
		"C%04d%02d%02d%02d%02d%02d%s%02d",
		bj.Year(), int(bj.Month()), bj.Day(), bj.Hour(), bj.Minute(), bj.Second(), device, port,
	)
	if len(num) > 64 {
		return "", false
	}
	return num, true
}
