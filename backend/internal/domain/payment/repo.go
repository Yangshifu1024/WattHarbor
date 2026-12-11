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

	"go.laravel.com/db"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/marketing"
	"wattharbor/internal/domain/wallet"
	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/outbox"
)

var (
	// ErrConflict 表示已验证付款与原支付申请或状态不一致。
	ErrConflict = errors.New("已验证付款与原支付申请不一致")
	// ErrOrderNumber 表示充电订单号冲突或设备编号非法。
	ErrOrderNumber = errors.New("充电订单号冲突或设备编号无效")
)

// NotificationMismatchError 表示已核对本地单据，确认通知中的金额或付款身份与之不一致。
type NotificationMismatchError struct {
	paymentID uint64
	category  string
}

func (e *NotificationMismatchError) Error() string { return ErrConflict.Error() }

func (e *NotificationMismatchError) Unwrap() error { return ErrConflict }

// AuditNotificationMismatch 在入账事务退出后登记拒绝原因，供运营按通知和支付单对账。
// 记录成功后回调才可以向微信确认接收，明文报文与付款身份不进入审计。
func AuditNotificationMismatch(ctx context.Context, sqlDB *sql.DB, verified paychannel.VerifiedPayment, mismatch *NotificationMismatchError) error {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return err
	}
	return audit.WriteCtx(ctx, audit.Actor{Username: "system"}, audit.Change{
		Module:    "payment",
		Action:    "wechat_notification_mismatch",
		TargetID:  mismatch.paymentID,
		RequestID: verified.NotifyID,
		After:     map[string]string{"order_no": verified.OrderNo, "category": mismatch.category},
	})
}

// Category 返回可用于结构化日志的固定冲突类别。
func (e *NotificationMismatchError) Category() string { return e.category }

// CallbackReply 描述支付回调入账完成后的结果。
type CallbackReply struct {
	ChargeOrderID  *uint64 `json:"charge_order_id,omitempty"`
	ChargeOrderNo  *string `json:"charge_order_no,omitempty"`
	RefundRequired bool    `json:"refund_required"`
	Replayed       bool    `json:"replayed"`
}

type initialPaymentEntity struct {
	ID      uint64 `db:"id"`
	UserID  uint64 `db:"user_id"`
	BizType string `db:"biz_type"`
	Status  string `db:"status"`
}

type lockedPaymentEntity struct {
	ID          uint64         `db:"id"`
	UserID      uint64         `db:"user_id"`
	BizID       uint64         `db:"biz_id"`
	BizType     string         `db:"kind"`
	Status      string         `db:"status"`
	Transaction sql.NullString `db:"wechat_transaction_id"`
	TotalCents  int64          `db:"total_cents"`
	PaidCents   int64          `db:"paid_cents"`
}

type lockedIntentEntity struct {
	ID              string        `db:"intent_id"`
	UserID          uint64        `db:"user_id"`
	PaymentID       uint64        `db:"payment_order_id"`
	PortNo          uint8         `db:"port_no"`
	DeviceID        string        `db:"device_id"`
	PortCode        string        `db:"port_code"`
	TotalCents      int64         `db:"total_cents"`
	Discount        int64         `db:"discount_cents"`
	InsuranceFee    int64         `db:"insurance_fee_cents"`
	InsurancePayout int64         `db:"insurance_payout_cents"`
	OpenID          []byte        `db:"openid"`
	Status          string        `db:"status"`
	ExpiresAt       time.Time     `db:"expires_at"`
	OrderID         sql.NullInt64 `db:"charge_order_id"`
	CouponID        sql.NullInt64 `db:"coupon_grant_id"`
	Mode            uint8         `db:"charge_mode"`
	Quantity        uint16        `db:"charge_quantity"`
	Snapshot        string        `db:"pricing_snapshot"`
}

// ApplyVerifiedPayment 在 READ COMMITTED 事务内按严格锁序完成已验签微信/模拟回调入账与权益履约。
func ApplyVerifiedPayment(ctx context.Context, sqlDB *sql.DB, verified paychannel.VerifiedPayment) (CallbackReply, error) {
	if !validVerifiedPayment(verified) {
		return CallbackReply{}, ErrConflict
	}
	at := dbtime.UTCMillis(verified.At)
	dig := VerifiedPaymentDigest(verified)

	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return CallbackReply{}, err
	}
	initPay, err := db.Table("payment_order").
		Select("id", "user_id").
		SelectRaw("CAST(biz_type AS CHAR) AS biz_type, CAST(status AS CHAR) AS status").
		WhereEq("order_no", verified.OrderNo).
		WhereEq("pay_method", "wechat").
		WhereNull("deleted_at").
		First[initialPaymentEntity](ctx)
	if db.IsNotFound(err) {
		return CallbackReply{}, ErrConflict
	}
	if err != nil {
		return CallbackReply{}, err
	}

	switch initPay.BizType {
	case "charge":
		return db.TransactionValue(mysql.ReadCommitted(ctx), func(ctx context.Context) (CallbackReply, error) {
			payment, err := lockPaymentOrderCtx(ctx, initPay.ID, verified.OrderNo)
			if err != nil {
				return CallbackReply{}, err
			}
			replayDigest, err := verifyPaymentPreconditions(payment, initPay, verified, func() (sql.NullString, bool, error) {
				return loadCallbackDigestCtx(ctx, verified.Transaction)
			})
			if err != nil {
				return CallbackReply{}, err
			}
			if payment.BizType != "charge" {
				return CallbackReply{}, ErrConflict
			}
			return applyChargePaymentCtx(ctx, payment, verified, dig, at, replayDigest)
		})
	case "wallet_recharge":
		return applyRechargePaymentCtx(ctx, initPay, verified, dig, at)
	default:
		return CallbackReply{}, ErrConflict
	}
}

func loadCallbackDigestCtx(ctx context.Context, transaction string) (sql.NullString, bool, error) {
	digest, err := db.Table("payment_callback_idempotent").
		WhereEq("wechat_transaction_id", transaction).
		Value[sql.NullString](ctx, "request_digest")
	if db.IsNotFound(err) {
		return sql.NullString{}, false, nil
	}
	if err != nil {
		return sql.NullString{}, false, err
	}
	return digest, true, nil
}

func verifyPaymentPreconditions(
	payment lockedPaymentEntity,
	initPay initialPaymentEntity,
	verified paychannel.VerifiedPayment,
	loadDigest func() (sql.NullString, bool, error),
) (sql.NullString, error) {
	if payment.UserID != initPay.UserID || payment.BizType != initPay.BizType {
		return sql.NullString{}, ErrConflict
	}
	savedDigest, hasPrev, err := loadDigest()
	if err != nil {
		return sql.NullString{}, err
	}
	alreadyPaid := payment.Status == "paid" || payment.Status == "partial_refunded" || payment.Status == "refunded"
	if alreadyPaid {
		if !savedDigest.Valid || !payment.Transaction.Valid || payment.Transaction.String != verified.Transaction || payment.PaidCents != payment.TotalCents {
			return sql.NullString{}, ErrConflict
		}
		return savedDigest, nil
	}
	if payment.Status != "initiated" || payment.BizID != 0 || payment.PaidCents != 0 || hasPrev {
		return sql.NullString{}, ErrConflict
	}
	return sql.NullString{}, nil
}

func checkPaymentNotification(paymentID uint64, verified paychannel.VerifiedPayment, cents int64, openID string, replayDigest sql.NullString) error {
	if replayDigest.Valid {
		// 已入账时先确认本地凭据与原交易一致，才能把重放中的金额或付款人差异认定为永久冲突。
		expected := verified
		expected.Cents, expected.OpenID = cents, openID
		if replayDigest.String != VerifiedPaymentDigest(expected) {
			return ErrConflict
		}
	}
	if verified.Cents != cents {
		return &NotificationMismatchError{paymentID: paymentID, category: "amount_mismatch"}
	}
	if verified.OpenID != openID {
		return &NotificationMismatchError{paymentID: paymentID, category: "payer_mismatch"}
	}
	return nil
}

func lockPaymentOrderCtx(ctx context.Context, id uint64, orderNo string) (lockedPaymentEntity, error) {
	p, err := db.Table("payment_order").
		Select("id", "user_id", "biz_id").
		SelectRaw("CAST(biz_type AS CHAR) AS kind, CAST(status AS CHAR) AS status").
		Select("wechat_transaction_id", "total_cents", "paid_cents").
		WhereEq("id", id).
		WhereEq("order_no", orderNo).
		WhereEq("pay_method", "wechat").
		WhereNull("deleted_at").
		LockForUpdate().
		First[lockedPaymentEntity](ctx)
	if db.IsNotFound(err) {
		return lockedPaymentEntity{}, ErrConflict
	}
	return p, err
}

func lockPaymentIntentCtx(ctx context.Context, merchantOrderNo string) (lockedIntentEntity, error) {
	it, err := db.Table("charge_payment_intent").
		Select("intent_id", "user_id", "payment_order_id", "port_no", "device_id", "port_code", "total_cents", "discount_cents", "insurance_fee_cents", "insurance_payout_cents", "openid").
		SelectRaw("CAST(status AS CHAR) AS status").
		Select("expires_at", "charge_order_id", "coupon_grant_id", "charge_mode", "charge_quantity", "pricing_snapshot").
		WhereEq("merchant_order_no", merchantOrderNo).
		LockForUpdate().
		First[lockedIntentEntity](ctx)
	if db.IsNotFound(err) {
		return lockedIntentEntity{}, ErrConflict
	}
	if err != nil {
		return lockedIntentEntity{}, err
	}
	it.ExpiresAt = it.ExpiresAt.UTC()
	return it, nil
}

func applyChargePaymentCtx(ctx context.Context, payment lockedPaymentEntity, verified paychannel.VerifiedPayment, dig string, at time.Time, replayDigest sql.NullString) (CallbackReply, error) {
	intent, err := lockPaymentIntentCtx(ctx, verified.OrderNo)
	if err != nil {
		return CallbackReply{}, err
	}
	payable, ok := PayableWithInsuranceCents(intent.TotalCents, intent.Discount, intent.InsuranceFee)
	if !ok || intent.PaymentID != payment.ID || intent.UserID != payment.UserID ||
		payable != payment.TotalCents || len(intent.OpenID) == 0 || intent.Quantity == 0 || intent.PortNo == 0 {
		return CallbackReply{}, ErrConflict
	}
	refundRequired := intent.Status == "refund_required" && !intent.OrderID.Valid && payment.BizID == 0
	if replayDigest.Valid {
		paidOrder := intent.Status == "paid" && intent.OrderID.Valid && uint64(intent.OrderID.Int64) == payment.BizID && payment.BizID != 0
		if !refundRequired && !paidOrder {
			return CallbackReply{}, ErrConflict
		}
	} else if (intent.Status != "initiated" && intent.Status != "expired") || intent.OrderID.Valid {
		return CallbackReply{}, ErrConflict
	}
	if err := checkPaymentNotification(payment.ID, verified, payable, string(intent.OpenID), replayDigest); err != nil {
		return CallbackReply{}, err
	}

	if replayDigest.Valid {
		if refundRequired {
			return CallbackReply{RefundRequired: true, Replayed: true}, nil
		}
		ordNo, err := db.Table("charge_order").
			WhereEq("id", payment.BizID).
			WhereEq("payment_order_id", payment.ID).
			WhereNull("deleted_at").
			Value[string](ctx, "order_no")
		if err != nil {
			return CallbackReply{}, err
		}
		cid := payment.BizID
		return CallbackReply{
			ChargeOrderID: &cid,
			ChargeOrderNo: &ordNo,
			Replayed:      true,
		}, nil
	}

	if err := markPaymentPaidCtx(ctx, payment, verified, dig, at); err != nil {
		return CallbackReply{}, err
	}
	nowUTC := time.Now().UTC()
	if intent.Status != "initiated" || at.After(intent.ExpiresAt) || nowUTC.After(intent.ExpiresAt) {
		if intent.CouponID.Valid && intent.CouponID.Int64 > 0 {
			if err := ReleaseReservationCtx(ctx, uint64(intent.CouponID.Int64), intent.UserID, intent.ID, payment.ID); err != nil {
				return CallbackReply{}, err
			}
		}
		if err := markLatePaymentRefundCtx(ctx, intent, payment, dig, at); err != nil {
			return CallbackReply{}, err
		}
		return CallbackReply{RefundRequired: true}, nil
	}

	orderID, orderNo, err := createChargeOrderCtx(ctx, intent, payment, at)
	if err != nil {
		return CallbackReply{}, err
	}
	if intent.CouponID.Valid && intent.CouponID.Int64 > 0 {
		if err := RedeemCtx(ctx, Redemption{
			GrantID:      uint64(intent.CouponID.Int64),
			UserID:       intent.UserID,
			Payment:      payment.ID,
			IntentID:     intent.ID,
			Total:        intent.TotalCents,
			Discount:     intent.Discount,
			InsuranceFee: intent.InsuranceFee,
			OrderNo:      orderNo,
		}); err != nil {
			return CallbackReply{}, err
		}
	}

	evID := "P" + dig[:32]
	if err := db.Table("charge_event_log").Insert(ctx, db.Values{
		"charge_order_id": orderID,
		"event_id":        evID,
		"event":           "payment_confirmed",
		"actor":           "payment_callback",
		"detail":          "verified payment callback",
		"occurred_at":     dbtime.FormatMySQLParam(at),
	}); err != nil {
		return CallbackReply{}, err
	}
	if err := outbox.EnqueueCtx(ctx, evID, "charge_payment_confirmed_stream", map[string]any{
		"event_id":         evID,
		"charge_order_id":  orderID,
		"order_no":         orderNo,
		"payment_order_id": payment.ID,
	}); err != nil {
		return CallbackReply{}, err
	}
	return CallbackReply{
		ChargeOrderID: &orderID,
		ChargeOrderNo: &orderNo,
	}, nil
}

func markPaymentPaidCtx(ctx context.Context, payment lockedPaymentEntity, verified paychannel.VerifiedPayment, dig string, at time.Time) error {
	if err := db.Table("payment_callback_idempotent").Insert(ctx, db.Values{
		"wechat_transaction_id": verified.Transaction,
		"request_digest":        dig,
	}); err != nil {
		if mysql.IsUniqueViolation(err) {
			return ErrConflict
		}
		return err
	}
	aff, err := db.Table("payment_order").
		WhereEq("id", payment.ID).
		WhereEq("order_no", verified.OrderNo).
		WhereEq("status", "initiated").
		WhereEq("total_cents", verified.Cents).
		WhereEq("paid_cents", 0).
		Update(ctx, db.Values{
			"status":                "paid",
			"paid_cents":            verified.Cents,
			"wechat_transaction_id": verified.Transaction,
			"paid_at":               dbtime.FormatMySQLParam(at),
		})
	if err != nil {
		return err
	}
	if aff != 1 {
		return ErrConflict
	}
	return nil
}

func markLatePaymentRefundCtx(ctx context.Context, intent lockedIntentEntity, payment lockedPaymentEntity, dig string, at time.Time) error {
	aff, err := db.Table("charge_payment_intent").
		WhereEq("intent_id", intent.ID).
		WhereIn("status", []string{"initiated", "expired"}).
		WhereNull("charge_order_id").
		Update(ctx, db.Values{
			"status":  "refund_required",
			"paid_at": dbtime.FormatMySQLParam(at),
		})
	if err != nil {
		return err
	}
	if aff != 1 {
		return ErrConflict
	}
	evID := "R" + dig[:32]
	refundNo := "REF" + dig[:32]
	if err := RecordChargeRefundCtx(ctx, ChargeRefund{
		Number:       refundNo,
		Payment:      payment.ID,
		User:         intent.UserID,
		Order:        0,
		Cents:        payment.TotalCents,
		InsuranceFee: intent.InsuranceFee,
		Reason:       "payment arrived after intent expired",
		Status:       "pending",
	}); err != nil {
		return err
	}
	return outbox.EnqueueCtx(ctx, evID, "refund_required_stream", map[string]any{
		"event_id":         evID,
		"refund_no":        refundNo,
		"payment_order_id": payment.ID,
		"amount_cents":     payment.TotalCents,
	})
}

func createChargeOrderCtx(ctx context.Context, intent lockedIntentEntity, payment lockedPaymentEntity, at time.Time) (uint64, string, error) {
	orderNo, ok := ChargeOrderNo(intent.DeviceID, intent.PortNo, time.Now().UTC())
	if !ok {
		return 0, "", ErrOrderNumber
	}
	exists, err := db.Table("charge_order").
		WhereEq("order_no", orderNo).
		WhereNull("deleted_at").
		Exists(ctx)
	if err != nil {
		return 0, "", err
	}
	if exists {
		return 0, "", ErrOrderNumber
	}

	id64, err := db.Table("charge_order").InsertGetID(ctx, db.Values{
		"order_no":               orderNo,
		"user_id":                intent.UserID,
		"device_id":              intent.DeviceID,
		"port_no":                intent.PortNo,
		"port_code":              intent.PortCode,
		"payment_order_id":       payment.ID,
		"business_status":        "pending_start",
		"payment_status":         "paid",
		"charge_mode":            intent.Mode,
		"charge_quantity":        intent.Quantity,
		"discount_cents":         intent.Discount,
		"insurance_fee_cents":    intent.InsuranceFee,
		"insurance_payout_cents": intent.InsurancePayout,
	})
	if err != nil {
		return 0, "", err
	}
	if id64 <= 0 {
		return 0, "", ErrConflict
	}
	orderID := uint64(id64)
	if err := db.Table("charge_order_pricing").Insert(ctx, db.Values{
		"charge_order_id":   orderID,
		"payment_intent_id": intent.ID,
		"user_id":           intent.UserID,
		"port_code":         intent.PortCode,
		"pricing_snapshot":  intent.Snapshot,
	}); err != nil {
		return 0, "", err
	}
	affL, err := db.Table("payment_order").
		WhereEq("id", payment.ID).
		WhereEq("biz_id", 0).
		WhereEq("status", "paid").
		Update(ctx, db.Values{"biz_id": orderID})
	if err != nil {
		return 0, "", err
	}
	affC, err := db.Table("charge_payment_intent").
		WhereEq("intent_id", intent.ID).
		WhereEq("status", "initiated").
		WhereNull("charge_order_id").
		Update(ctx, db.Values{
			"status":          "paid",
			"paid_at":         dbtime.FormatMySQLParam(at),
			"charge_order_id": orderID,
		})
	if err != nil {
		return 0, "", err
	}
	if affL != 1 || affC != 1 {
		return 0, "", ErrConflict
	}
	return orderID, orderNo, nil
}

type rechargeReqLockEntity struct {
	RequestID   string `db:"request_id"`
	UserID      uint64 `db:"user_id"`
	AmountCents int64  `db:"amount_cents"`
}

func applyRechargePaymentCtx(ctx context.Context, initPay initialPaymentEntity, verified paychannel.VerifiedPayment, dig string, at time.Time) (CallbackReply, error) {
	return db.TransactionValue(mysql.ReadCommitted(ctx), func(ctx context.Context) (CallbackReply, error) {
		var lockedW *wallet.LockedWallet
		if initPay.Status == "initiated" {
			var err error
			lockedW, err = wallet.LockCtx(ctx, initPay.UserID)
			if err != nil {
				return CallbackReply{}, err
			}
		}

		payment, err := lockPaymentOrderCtx(ctx, initPay.ID, verified.OrderNo)
		if err != nil {
			return CallbackReply{}, err
		}

		replayDigest, err := verifyPaymentPreconditions(payment, initPay, verified, func() (sql.NullString, bool, error) {
			return loadCallbackDigestCtx(ctx, verified.Transaction)
		})
		if err != nil {
			return CallbackReply{}, err
		}
		if payment.BizType != "wallet_recharge" {
			return CallbackReply{}, ErrConflict
		}

		req, err := db.Table("wallet_recharge_request").
			Select("request_id", "user_id", "amount_cents").
			WhereEq("payment_order_id", payment.ID).
			LockForUpdate().
			First[rechargeReqLockEntity](ctx)
		if db.IsNotFound(err) {
			return CallbackReply{}, ErrConflict
		}
		if err != nil {
			return CallbackReply{}, err
		}
		openIDBytes, err := db.Table("user").
			WhereEq("id", req.UserID).
			WhereNull("deleted_at").
			Value[[]byte](ctx, "openid")
		if db.IsNotFound(err) {
			return CallbackReply{}, ErrConflict
		}
		if err != nil {
			return CallbackReply{}, err
		}
		if payment.UserID != req.UserID || req.AmountCents != payment.TotalCents || len(openIDBytes) == 0 {
			return CallbackReply{}, ErrConflict
		}
		if !replayDigest.Valid && lockedW == nil {
			return CallbackReply{}, ErrConflict
		}
		if err := checkPaymentNotification(payment.ID, verified, req.AmountCents, string(openIDBytes), replayDigest); err != nil {
			return CallbackReply{}, err
		}
		if replayDigest.Valid {
			return CallbackReply{Replayed: true}, nil
		}

		if err := markPaymentPaidCtx(ctx, payment, verified, dig, at); err != nil {
			return CallbackReply{}, err
		}

		firstRecharge, err := lockedW.CreditRechargeCtx(ctx, req.AmountCents, req.RequestID, "RC"+strings.ToUpper(dig[:32]))
		if err != nil {
			return CallbackReply{}, err
		}
		if firstRecharge {
			if err := marketing.GrantForCtx(ctx, "first_recharge", req.UserID, "recharge:"+req.RequestID, req.AmountCents, at); err != nil {
				return CallbackReply{}, err
			}
		}
		evID := "W" + dig[:32]
		if err := outbox.EnqueueCtx(ctx, evID, "wallet_recharge_settled_stream", map[string]any{
			"event_id":            evID,
			"user_id":             req.UserID,
			"payment_order_id":    payment.ID,
			"recharge_request_id": req.RequestID,
			"amount_cents":        req.AmountCents,
		}); err != nil {
			return CallbackReply{}, err
		}
		return CallbackReply{}, nil
	})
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
