package payments

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	"wattharbor/internal/core/dbtime"
	"wattharbor/internal/core/paymentchannel"
	"wattharbor/internal/core/pricing"
	"wattharbor/internal/core/snowflake"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/serviceclient"
)

// CheckoutInput 描述扫码下单或优惠券报价请求参数。
type CheckoutInput struct {
	ClientRequestID string `json:"client_request_id"`
	PortID          string `json:"port_id"`
	OfferID         uint64 `json:"offer_id"`
	CouponGrantID   uint64 `json:"coupon_grant_id"`
}

// StartReply 描述 `/api/v1/user/scan/start` 响应主体。
type StartReply struct {
	IntentID        string                      `json:"intent_id"`
	MerchantOrderNo string                      `json:"merchant_order_no"`
	PortID          string                      `json:"port_id"`
	DeviceID        string                      `json:"device_id"`
	StationID       uint64                      `json:"station_id"`
	ElectricCents   int64                       `json:"electric_cents"`
	ServiceCents    int64                       `json:"service_cents"`
	TotalCents      int64                       `json:"total_cents"`
	DiscountCents   int64                       `json:"discount_cents"`
	PayableCents    int64                       `json:"payable_cents"`
	CouponGrantID   uint64                      `json:"coupon_grant_id"`
	PaymentParams   paymentchannel.PrepayParams `json:"payment_params"`
	ExpiresAt       time.Time                   `json:"expires_at"`
}

// QuoteReply 描述 `/api/v1/user/scan/coupon-quote` 响应主体。
type QuoteReply struct {
	ElectricCents   int64          `json:"electric_cents"`
	ServiceCents    int64          `json:"service_cents"`
	TotalCents      int64          `json:"total_cents"`
	DiscountCents   int64          `json:"discount_cents"`
	PayableCents    int64          `json:"payable_cents"`
	CouponGrantID   uint64         `json:"coupon_grant_id"`
	SelectionReason string         `json:"selection_reason"`
	Items           []QuotedCoupon `json:"items"`
}

type checkoutIntent struct {
	id        string
	merchant  string
	paymentID uint64
	openid    []byte
	portID    string
	deviceID  string
	stationID uint64
	estimate  pricing.Estimate
	discount  int64
	couponID  uint64
	expiresAt time.Time
}

// StartCheckout 执行扫码支付预占、优惠券锁定及渠道预支付（同 client_request_id 幂等重放）。
func StartCheckout(
	ctx context.Context,
	db *sql.DB,
	gw *serviceclient.Client,
	provider *paymentchannel.Provider,
	userID uint64,
	in CheckoutInput,
) (StartReply, error) {
	if provider == nil {
		return StartReply{}, ErrPrepayDisabled
	}
	intent, found, err := replayCheckoutIntent(ctx, db, userID, in)
	if err != nil {
		return StartReply{}, err
	}
	if !found {
		quote, err := pricing.CheckoutScanOffer(ctx, db, gw, in.PortID, in.OfferID, time.Now().UTC())
		if err != nil {
			return StartReply{}, err
		}
		intent, err = reserveCheckoutIntent(ctx, db, userID, in, quote)
		if errors.Is(err, ErrConflict) {
			intent, found, err = replayCheckoutIntent(ctx, db, userID, in)
			if err != nil {
				return StartReply{}, err
			}
			if !found {
				return StartReply{}, ErrConflict
			}
		} else if err != nil {
			return StartReply{}, err
		}
	}
	openidStr := string(intent.openid)
	if openidStr == "" {
		return StartReply{}, ErrConflict
	}
	payable, ok := PayableCents(intent.estimate.TotalCents, intent.discount)
	if !ok {
		return StartReply{}, ErrConflict
	}
	params, err := PreparePrepay(ctx, db, provider, intent.paymentID, paymentchannel.PrepayRequest{
		OrderNo:   intent.merchant,
		OpenID:    openidStr,
		Cents:     payable,
		ExpiresAt: intent.expiresAt,
	})
	if err != nil {
		return StartReply{}, fmtPrepayErr{err: err}
	}
	return StartReply{
		IntentID:        intent.id,
		MerchantOrderNo: intent.merchant,
		PortID:          intent.portID,
		DeviceID:        intent.deviceID,
		StationID:       intent.stationID,
		ElectricCents:   intent.estimate.ElectricCents,
		ServiceCents:    intent.estimate.ServiceCents,
		TotalCents:      intent.estimate.TotalCents,
		DiscountCents:   intent.discount,
		PayableCents:    payable,
		CouponGrantID:   intent.couponID,
		PaymentParams:   params,
		ExpiresAt:       intent.expiresAt,
	}, nil
}

// QuoteCheckout 计算当前端口选中套餐下的可用优惠券与实付金额预览。
func QuoteCheckout(
	ctx context.Context,
	db *sql.DB,
	gw *serviceclient.Client,
	userID uint64,
	in CheckoutInput,
) (QuoteReply, error) {
	quote, err := pricing.CheckoutScanOffer(ctx, db, gw, in.PortID, in.OfferID, time.Now().UTC())
	if err != nil {
		return QuoteReply{}, err
	}
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return QuoteReply{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := ReleaseExpired(ctx, tx, userID, ""); err != nil {
		return QuoteReply{}, err
	}
	items, err := ListForCheckout(ctx, tx, userID, quote.Estimate.TotalCents)
	if err != nil {
		return QuoteReply{}, err
	}
	if err := tx.Commit(); err != nil {
		return QuoteReply{}, err
	}

	var (
		discount  int64
		couponID  uint64
		selReason string
	)
	if in.CouponGrantID != 0 {
		var matched *QuotedCoupon
		var anyMatch *QuotedCoupon
		for i := range items {
			if items[i].GrantID == in.CouponGrantID {
				anyMatch = &items[i]
				if items[i].Usable {
					matched = &items[i]
				}
				break
			}
		}
		if matched != nil {
			discount = matched.DiscountCents
			couponID = matched.GrantID
		} else if anyMatch != nil {
			selReason = anyMatch.Reason
		} else {
			selReason = "优惠券不存在或已失效"
		}
	}
	payable, ok := PayableCents(quote.Estimate.TotalCents, discount)
	if !ok {
		return QuoteReply{}, ErrConflict
	}
	return QuoteReply{
		ElectricCents:   quote.Estimate.ElectricCents,
		ServiceCents:    quote.Estimate.ServiceCents,
		TotalCents:      quote.Estimate.TotalCents,
		DiscountCents:   discount,
		PayableCents:    payable,
		CouponGrantID:   couponID,
		SelectionReason: selReason,
		Items:           items,
	}, nil
}

// OccupiedPort 判断指定物理端口当前是否存在未过期的待支付意图或进行中订单占用。
func OccupiedPort(ctx context.Context, tx *sql.Tx, portID string) (bool, error) {
	var occupied bool
	err := tx.QueryRowContext(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM charge_payment_intent i LEFT JOIN charge_order c ON c.id = i.charge_order_id
		 WHERE i.port_code = ? AND ((i.status = 'initiated' AND i.expires_at > UTC_TIMESTAMP(3))
		   OR (i.status = 'paid' AND c.business_status IN ('pending_start', 'charging'))))`,
		portID,
	).Scan(&occupied)
	return occupied, err
}

func replayCheckoutIntent(ctx context.Context, db *sql.DB, userID uint64, in CheckoutInput) (checkoutIntent, bool, error) {
	var (
		intentID, merchantNo, portCode, devID, snapRaw, st string
		payID, stationID                                   uint64
		openid                                             []byte
		totalCents, discount, payable                      int64
		couponGrant, offerID                               sql.NullInt64
		expiresAt                                          time.Time
	)
	err := db.QueryRowContext(
		ctx,
		`SELECT i.intent_id, i.merchant_order_no, i.payment_order_id, i.openid, i.port_code, i.device_id,
		 i.station_id, i.pricing_snapshot, i.discount_cents, i.expires_at, CAST(i.status AS CHAR) AS status,
		 i.total_cents, i.coupon_grant_id, i.offer_id, p.total_cents AS payable_cents
		 FROM charge_payment_intent i JOIN payment_order p ON p.id = i.payment_order_id AND p.deleted_at IS NULL
		 WHERE i.user_id = ? AND i.client_request_id = ?`,
		userID, in.ClientRequestID,
	).Scan(
		&intentID, &merchantNo, &payID, &openid, &portCode, &devID,
		&stationID, &snapRaw, &discount, &expiresAt, &st,
		&totalCents, &couponGrant, &offerID, &payable,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return checkoutIntent{}, false, nil
	}
	if err != nil {
		return checkoutIntent{}, false, err
	}
	var cID uint64
	if couponGrant.Valid && couponGrant.Int64 > 0 {
		cID = uint64(couponGrant.Int64)
	}
	expiresAt = expiresAt.UTC()
	expPay, ok := PayableCents(totalCents, discount)
	if portCode != in.PortID ||
		cID != in.CouponGrantID ||
		!offerID.Valid || uint64(offerID.Int64) != in.OfferID ||
		st != "initiated" ||
		!expiresAt.After(time.Now().UTC()) ||
		!ok || expPay != payable {
		return checkoutIntent{}, false, ErrConflict
	}

	var snap struct {
		Estimate pricing.Estimate `json:"estimate"`
		Offer    struct {
			ID uint64 `json:"id"`
		} `json:"offer"`
	}
	if err := json.Unmarshal([]byte(snapRaw), &snap); err != nil ||
		snap.Estimate.TotalCents != totalCents ||
		snap.Offer.ID != in.OfferID {
		return checkoutIntent{}, false, ErrConflict
	}
	return checkoutIntent{
		id:        intentID,
		merchant:  merchantNo,
		paymentID: payID,
		openid:    openid,
		portID:    portCode,
		deviceID:  devID,
		stationID: stationID,
		estimate:  snap.Estimate,
		discount:  discount,
		couponID:  cID,
		expiresAt: expiresAt,
	}, true, nil
}

func reserveCheckoutIntent(ctx context.Context, db *sql.DB, userID uint64, in CheckoutInput, quote *pricing.CheckoutQuote) (checkoutIntent, error) {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return checkoutIntent{}, err
	}
	defer func() { _ = tx.Rollback() }()

	expiresAt := dbtime.UTCMillis(time.Now().UTC().Add(5 * time.Minute))
	intentID := uuid.NewString()
	if err := ReleaseExpired(ctx, tx, userID, quote.Port.PortID); err != nil {
		return checkoutIntent{}, err
	}
	var discount int64
	if in.CouponGrantID != 0 {
		discount, err = PrepareHold(ctx, tx, userID, in.CouponGrantID, quote.Estimate.TotalCents)
		if err != nil {
			return checkoutIntent{}, err
		}
	}
	payable, ok := PayableCents(quote.Estimate.TotalCents, discount)
	if !ok {
		return checkoutIntent{}, ErrConflict
	}

	var openid []byte
	err = tx.QueryRowContext(ctx, "SELECT openid FROM `user` WHERE id = ? AND status = 'active' AND deleted_at IS NULL", userID).Scan(&openid)
	if err != nil {
		return checkoutIntent{}, err
	}
	if len(openid) == 0 {
		return checkoutIntent{}, ErrConflict
	}

	seq, err := snowflake.Next(ctx, tx)
	if err != nil {
		return checkoutIntent{}, err
	}
	merchantNo := "P" + formatUint64(seq)

	occupied, err := OccupiedPort(ctx, tx, quote.Port.PortID)
	if err != nil {
		return checkoutIntent{}, err
	}
	if occupied {
		return checkoutIntent{}, ErrConflict
	}

	expParam := dbtime.FormatMySQLParam(expiresAt)
	payRes, err := tx.ExecContext(
		ctx,
		`INSERT INTO payment_order (order_no, biz_type, biz_id, user_id, pay_method, total_cents, status, expired_at, created_month)
		 VALUES (?, 'charge', 0, ?, 'wechat', ?, 'initiated', ?, UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)`,
		merchantNo, userID, payable, expParam,
	)
	if err != nil {
		return checkoutIntent{}, err
	}
	payID64, err := payRes.LastInsertId()
	if err != nil {
		return checkoutIntent{}, err
	}
	payID := uint64(payID64)

	var couponParam any
	if in.CouponGrantID > 0 {
		couponParam = in.CouponGrantID
	}
	_, err = tx.ExecContext(
		ctx,
		`INSERT INTO charge_payment_intent (intent_id, client_request_id, merchant_order_no, payment_order_id,
		 user_id, openid, device_id, port_no, port_code, station_id, pricing_rule_id, pricing_rule_version,
		 pricing_snapshot, estimated_kwh, estimated_minutes, electric_cents, service_cents, total_cents,
		 discount_cents, coupon_grant_id, charge_mode, charge_quantity, status, expires_at, offer_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0.000, ?, ?, ?, ?, ?, ?, ?, ?, 'initiated', ?, ?)`,
		intentID, in.ClientRequestID, merchantNo, payID,
		userID, openid, quote.Port.DeviceID, quote.Port.PortNo, quote.Port.PortID, quote.Station,
		quote.RuleID, quote.Version, string(quote.Snapshot), quote.Estimate.EstimatedMinutes,
		quote.Estimate.ElectricCents, quote.Estimate.ServiceCents, quote.Estimate.TotalCents,
		discount, couponParam, quote.Estimate.ChargeMode, quote.Estimate.ChargeQuantity, expParam, in.OfferID,
	)
	if err != nil {
		if mysql.IsUniqueViolation(err) {
			if strings.Contains(err.Error(), "uk_active_coupon") {
				return checkoutIntent{}, &HoldErr{Reason: "该券已预占在未完成的支付中"}
			}
			return checkoutIntent{}, ErrConflict
		}
		return checkoutIntent{}, err
	}
	if in.CouponGrantID > 0 {
		if err := MarkReserved(ctx, tx, userID, in.CouponGrantID, intentID); err != nil {
			return checkoutIntent{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return checkoutIntent{}, err
	}
	return checkoutIntent{
		id:        intentID,
		merchant:  merchantNo,
		paymentID: payID,
		openid:    openid,
		portID:    quote.Port.PortID,
		deviceID:  quote.Port.DeviceID,
		stationID: quote.Station,
		estimate:  quote.Estimate,
		discount:  discount,
		couponID:  in.CouponGrantID,
		expiresAt: expiresAt,
	}, nil
}

type fmtPrepayErr struct{ err error }

func (e fmtPrepayErr) Error() string { return e.err.Error() }
func (e fmtPrepayErr) Unwrap() error { return e.err }

// IsPrepayChannelError 判断错误是否来自下游预支付准备阶段，供接口映射 503/3001。
func IsPrepayChannelError(err error) bool {
	var target fmtPrepayErr
	return errors.As(err, &target)
}

func formatUint64(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
