package payment

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/domain/device"
	"wattharbor/internal/domain/insurance"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/domain/wallet"
	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/idgen"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/outbox"
	"wattharbor/internal/platform/serviceclient"
)

const (
	// PayMethodWechat 表示微信支付（含开发模拟支付渠道）。
	PayMethodWechat = "wechat"
	// PayMethodBalance 表示使用用户钱包可用余额直接扣款支付。
	PayMethodBalance = "balance"
)

var (
	// ErrInsufficientBalance 表示钱包可用余额不足以支付当前订单。
	ErrInsufficientBalance = errors.New("钱包可用余额不足")
	// ErrWalletFrozen 表示钱包处于冻结状态，禁止余额支付。
	ErrWalletFrozen = errors.New("钱包已冻结")
)

// QuoteChangedError 表示下单提交前后台价格、保费或保障策略已变更，携带最新报价供前端提示用户确认。
type QuoteChangedError struct {
	Quote QuoteReply
}

func (e *QuoteChangedError) Error() string {
	return "充电方案或安心保障报价已更新，请确认最新金额后重试"
}

// NormalizePayMethod 校验并规范化扫码下单支付方式；空字符串默认视作 wechat。
func NormalizePayMethod(raw string) (string, bool) {
	switch strings.TrimSpace(raw) {
	case "", PayMethodWechat:
		return PayMethodWechat, true
	case PayMethodBalance:
		return PayMethodBalance, true
	default:
		return "", false
	}
}

// CheckoutRequest 描述扫码下单或优惠券报价请求参数。
type CheckoutRequest struct {
	ClientRequestID              string `json:"client_request_id"`
	PortID                       string `json:"port_id"`
	OfferID                      uint64 `json:"offer_id"`
	CouponGrantID                uint64 `json:"coupon_grant_id"`
	PayMethod                    string `json:"pay_method,omitempty"`
	BuyInsurance                 bool   `json:"buy_insurance,omitempty"`
	ExpectedTotalCents           *int64 `json:"expected_total_cents,omitempty"`
	ExpectedInsuranceFeeCents    *int64 `json:"expected_insurance_fee_cents,omitempty"`
	ExpectedInsurancePayoutCents *int64 `json:"expected_insurance_payout_cents,omitempty"`
	ExpectedPayableCents         *int64 `json:"expected_payable_cents,omitempty"`
}

func (r CheckoutRequest) hasExpectedQuote() bool {
	return r.ExpectedTotalCents != nil || r.ExpectedInsuranceFeeCents != nil || r.ExpectedInsurancePayoutCents != nil || r.ExpectedPayableCents != nil
}

// StartReply 描述 `/api/v1/user/scan/start` 响应主体。
type StartReply struct {
	IntentID             string                  `json:"intent_id"`
	MerchantOrderNo      string                  `json:"merchant_order_no"`
	PayMethod            string                  `json:"pay_method"`
	Paid                 bool                    `json:"paid"`
	ChargeOrderNo        string                  `json:"charge_order_no,omitempty"`
	PortID               string                  `json:"port_id"`
	DeviceID             string                  `json:"device_id"`
	StationID            uint64                  `json:"station_id"`
	ElectricCents        int64                   `json:"electric_cents"`
	ServiceCents         int64                   `json:"service_cents"`
	TotalCents           int64                   `json:"total_cents"`
	DiscountCents        int64                   `json:"discount_cents"`
	PayableCents         int64                   `json:"payable_cents"`
	CouponGrantID        uint64                  `json:"coupon_grant_id"`
	BuyInsurance         bool                    `json:"buy_insurance"`
	InsuranceFeeCents    int64                   `json:"insurance_fee_cents"`
	InsurancePayoutCents int64                   `json:"insurance_payout_cents"`
	PaymentParams        *paychannel.PrepayReply `json:"payment_params,omitempty"`
	ExpiresAt            time.Time               `json:"expires_at"`
}

// QuoteReply 描述 `/api/v1/user/scan/coupon-quote` 响应主体。
type QuoteReply struct {
	OfferID              uint64         `json:"offer_id,omitempty"`
	ElectricCents        int64          `json:"electric_cents"`
	ServiceCents         int64          `json:"service_cents"`
	TotalCents           int64          `json:"total_cents"`
	DiscountCents        int64          `json:"discount_cents"`
	PayableCents         int64          `json:"payable_cents"`
	CouponGrantID        uint64         `json:"coupon_grant_id"`
	SelectionReason      string         `json:"selection_reason"`
	InsuranceEnabled     bool           `json:"insurance_enabled"` // 当前套餐是否可投保。
	BuyInsurance         bool           `json:"buy_insurance"`
	InsuranceFeeCents    int64          `json:"insurance_fee_cents"`
	InsurancePayoutCents int64          `json:"insurance_payout_cents"`
	OfferInsuranceCents  int64          `json:"offer_insurance_fee_cents"`
	PolicyPayoutCents    int64          `json:"policy_payout_cents"`
	Items                []QuotedCoupon `json:"items"`

	InsurancePolicyEnabled bool `json:"insurance_policy_enabled"` // 全局和站点是否均启用保障。
}

type checkoutIntentEntity struct {
	id              string
	merchant        string
	paymentID       uint64
	openid          []byte
	portID          string
	deviceID        string
	stationID       uint64
	estimate        pricing.Estimate
	discount        int64
	couponID        uint64
	buyInsurance    bool
	insuranceFee    int64
	insurancePayout int64
	expiresAt       time.Time
}

type replayIntentRowEntity struct {
	IntentID             string        `db:"intent_id"`
	MerchantOrderNo      string        `db:"merchant_order_no"`
	PaymentOrderID       uint64        `db:"payment_order_id"`
	PayMethod            string        `db:"pay_method"`
	ChargeOrderNo        string        `db:"charge_order_no"`
	OpenID               []byte        `db:"openid"`
	PortCode             string        `db:"port_code"`
	DeviceID             string        `db:"device_id"`
	StationID            uint64        `db:"station_id"`
	ElectricCents        int64         `db:"electric_cents"`
	ServiceCents         int64         `db:"service_cents"`
	PricingSnapshot      string        `db:"pricing_snapshot"`
	DiscountCents        int64         `db:"discount_cents"`
	ExpiresAt            time.Time     `db:"expires_at"`
	Status               string        `db:"status"`
	TotalCents           int64         `db:"total_cents"`
	CouponGrantID        sql.NullInt64 `db:"coupon_grant_id"`
	OfferID              sql.NullInt64 `db:"offer_id"`
	BuyInsurance         bool          `db:"buy_insurance"`
	InsuranceFeeCents    int64         `db:"insurance_fee_cents"`
	InsurancePayoutCents int64         `db:"insurance_payout_cents"`
	PayableCents         int64         `db:"payable_cents"`
}

// StartCheckout 执行扫码支付预占、优惠券锁定及渠道预支付（或余额直接扣款），同 client_request_id 幂等重放。
func StartCheckout(
	ctx context.Context,
	sqlDB *sql.DB,
	gw *serviceclient.Client,
	provider *paychannel.Provider,
	userID uint64,
	in CheckoutRequest,
) (StartReply, error) {
	payMethod, ok := NormalizePayMethod(in.PayMethod)
	if !ok {
		return StartReply{}, ErrConflict
	}
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return StartReply{}, err
	}
	if payMethod == PayMethodBalance {
		return startBalanceCheckout(ctx, sqlDB, gw, userID, in)
	}
	if provider == nil {
		return StartReply{}, ErrPrepayDisabled
	}
	intent, found, err := replayCheckoutIntentCtx(ctx, userID, in)
	if err != nil {
		return StartReply{}, err
	}
	if !found {
		quote, err := pricing.CheckoutScanOffer(ctx, sqlDB, gw, in.PortID, in.OfferID, time.Now().UTC())
		if err != nil {
			if errors.Is(err, pricing.ErrCheckoutOffer) && in.hasExpectedQuote() {
				if latest, ok := tryBuildSupersededOfferQuote(ctx, sqlDB, gw, userID, in); ok {
					return StartReply{}, &QuoteChangedError{Quote: latest}
				}
			}
			return StartReply{}, err
		}
		intent, err = reserveOrReplayWithGatewayCtx(ctx, gw, userID, in, quote)
		if err != nil {
			return StartReply{}, err
		}
	}
	openidStr := string(intent.openid)
	if openidStr == "" {
		return StartReply{}, ErrConflict
	}
	payable, ok := PayableWithInsuranceCents(intent.estimate.TotalCents, intent.discount, intent.insuranceFee)
	if !ok {
		return StartReply{}, ErrConflict
	}
	params, err := PreparePrepay(ctx, sqlDB, provider, intent.paymentID, paychannel.PrepayRequest{
		OrderNo:   intent.merchant,
		OpenID:    openidStr,
		Cents:     payable,
		ExpiresAt: intent.expiresAt,
	})
	if err != nil {
		return StartReply{}, fmtPrepayErr{err: err}
	}
	return StartReply{
		IntentID:             intent.id,
		MerchantOrderNo:      intent.merchant,
		PayMethod:            PayMethodWechat,
		Paid:                 false,
		PortID:               intent.portID,
		DeviceID:             intent.deviceID,
		StationID:            intent.stationID,
		ElectricCents:        intent.estimate.ElectricCents,
		ServiceCents:         intent.estimate.ServiceCents,
		TotalCents:           intent.estimate.TotalCents,
		DiscountCents:        intent.discount,
		PayableCents:         payable,
		CouponGrantID:        intent.couponID,
		BuyInsurance:         intent.buyInsurance,
		InsuranceFeeCents:    intent.insuranceFee,
		InsurancePayoutCents: intent.insurancePayout,
		PaymentParams:        &params,
		ExpiresAt:            intent.expiresAt,
	}, nil
}

func resolveInsuranceSelection(pol insurance.PolicyEntity, offer pricing.Offer, wantBuy bool) (insEnabled bool, buyApplied bool, fee, payout, offerFee, policyPayout int64) {
	if pol.Enabled {
		policyPayout = pol.PayoutCents
	}
	insEnabled = pol.Enabled && offer.InsuranceFeeCents > 0
	if insEnabled {
		offerFee = offer.InsuranceFeeCents
		if wantBuy {
			buyApplied = true
			fee = offer.InsuranceFeeCents
			payout = pol.PayoutCents
		}
	}
	return insEnabled, buyApplied, fee, payout, offerFee, policyPayout
}

func buildQuoteReplyCtx(ctx context.Context, userID uint64, in CheckoutRequest, quote *pricing.CheckoutQuote, pol insurance.PolicyEntity) (QuoteReply, error) {
	insEnabled, buyApplied, insFee, insPayout, offerFee, policyPayout := resolveInsuranceSelection(pol, quote.Offer, in.BuyInsurance)
	items, err := ListForCheckoutWithInsuranceCtx(ctx, userID, quote.Estimate.TotalCents, insFee, in.CouponGrantID)
	if err != nil {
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
	payable, ok := PayableWithInsuranceCents(quote.Estimate.TotalCents, discount, insFee)
	if !ok {
		return QuoteReply{}, ErrConflict
	}
	return QuoteReply{
		OfferID:              quote.Offer.ID,
		ElectricCents:        quote.Estimate.ElectricCents,
		ServiceCents:         quote.Estimate.ServiceCents,
		TotalCents:           quote.Estimate.TotalCents,
		DiscountCents:        discount,
		PayableCents:         payable,
		CouponGrantID:        couponID,
		SelectionReason:      selReason,
		InsuranceEnabled:     insEnabled,
		BuyInsurance:         buyApplied,
		InsuranceFeeCents:    insFee,
		InsurancePayoutCents: insPayout,
		OfferInsuranceCents:  offerFee,
		PolicyPayoutCents:    policyPayout,
		Items:                items,

		InsurancePolicyEnabled: pol.Enabled,
	}, nil
}

func tryBuildSupersededOfferQuote(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client, userID uint64, in CheckoutRequest) (QuoteReply, bool) {
	scan, err := device.LookupScan(ctx, sqlDB, gw, in.PortID)
	if err != nil || scan.Kind != "port" || scan.Port == nil || scan.DeviceStatus != "enabled" {
		return QuoteReply{}, false
	}
	rule, err := pricing.LoadActiveRuleCtx(ctx, scan.StationID, scan.DeviceID)
	if err != nil {
		return QuoteReply{}, false
	}
	offers, err := rule.Scheme.Offers(rule.ID, scan.StationID, rule.Device)
	if err != nil {
		return QuoteReply{}, false
	}
	pkgID := in.OfferID % 100
	for _, off := range offers {
		if off.PackageID == pkgID {
			req := in
			req.OfferID = off.ID
			q, qErr := pricing.CheckoutScanOffer(ctx, sqlDB, gw, in.PortID, off.ID, time.Now().UTC())
			if qErr != nil {
				return QuoteReply{}, false
			}
			pol, pErr := insurance.ReadEffectivePolicyCtx(ctx, q.Station)
			if pErr != nil {
				return QuoteReply{}, false
			}
			reply, bErr := buildQuoteReplyCtx(ctx, userID, req, q, pol)
			if bErr != nil {
				return QuoteReply{}, false
			}
			return reply, true
		}
	}
	return QuoteReply{}, false
}

// QuoteCheckout 计算当前端口选中套餐下的可用优惠券与实付金额预览。
func QuoteCheckout(
	ctx context.Context,
	sqlDB *sql.DB,
	gw *serviceclient.Client,
	userID uint64,
	in CheckoutRequest,
) (QuoteReply, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return QuoteReply{}, err
	}
	quote, err := pricing.CheckoutScanOffer(ctx, sqlDB, gw, in.PortID, in.OfferID, time.Now().UTC())
	if err != nil {
		return QuoteReply{}, err
	}
	return db.TransactionValue(mysql.ReadCommitted(ctx), func(ctx context.Context) (QuoteReply, error) {
		if err := releaseCheckoutExpiredCtx(ctx, userID, "", in.CouponGrantID); err != nil {
			return QuoteReply{}, err
		}
		pol, err := insurance.ReadEffectivePolicyCtx(ctx, quote.Station)
		if err != nil {
			return QuoteReply{}, err
		}
		return buildQuoteReplyCtx(ctx, userID, in, quote, pol)
	})
}

const occupiedPortSQL = `SELECT EXISTS (SELECT 1 FROM charge_payment_intent i LEFT JOIN charge_order c ON c.id = i.charge_order_id
 WHERE i.port_code = ? AND ((i.status = 'initiated' AND i.expires_at > UTC_TIMESTAMP(3))
   OR (i.status = 'paid' AND c.business_status IN ('pending_start', 'charging'))))`

// OccupiedPortCtx 在 ctx 事务内判断指定物理端口当前是否存在未过期的待支付意图或进行中订单占用。
func OccupiedPortCtx(ctx context.Context, portID string) (bool, error) {
	return db.SelectOne[bool](ctx, occupiedPortSQL, portID)
}

func replayCheckoutIntentCtx(ctx context.Context, userID uint64, in CheckoutRequest) (checkoutIntentEntity, bool, error) {
	row, err := db.SelectOne[replayIntentRowEntity](
		ctx,
		`SELECT i.intent_id, i.merchant_order_no, i.payment_order_id, CAST(p.pay_method AS CHAR) AS pay_method,
		 '' AS charge_order_no, i.openid, i.port_code, i.device_id,
		 i.station_id, i.electric_cents, i.service_cents, i.pricing_snapshot, i.discount_cents, i.expires_at,
		 CAST(i.status AS CHAR) AS status, i.total_cents, i.coupon_grant_id, i.offer_id,
		 i.buy_insurance, i.insurance_fee_cents, i.insurance_payout_cents, p.total_cents AS payable_cents
		 FROM charge_payment_intent i JOIN payment_order p ON p.id = i.payment_order_id AND p.deleted_at IS NULL
		 WHERE i.user_id = ? AND i.client_request_id = ? LIMIT 1`,
		userID, in.ClientRequestID,
	)
	if db.IsNotFound(err) {
		return checkoutIntentEntity{}, false, nil
	}
	if err != nil {
		return checkoutIntentEntity{}, false, err
	}
	var cID uint64
	if row.CouponGrantID.Valid && row.CouponGrantID.Int64 > 0 {
		cID = uint64(row.CouponGrantID.Int64)
	}
	expiresAt := row.ExpiresAt.UTC()
	expPay, ok := PayableWithInsuranceCents(row.TotalCents, row.DiscountCents, row.InsuranceFeeCents)
	if row.PayMethod != PayMethodWechat ||
		row.PortCode != in.PortID ||
		cID != in.CouponGrantID ||
		row.BuyInsurance != in.BuyInsurance ||
		!row.OfferID.Valid || uint64(row.OfferID.Int64) != in.OfferID ||
		row.Status != "initiated" ||
		!expiresAt.After(time.Now().UTC()) ||
		!ok || expPay != row.PayableCents {
		return checkoutIntentEntity{}, false, ErrConflict
	}

	var snap struct {
		Estimate pricing.Estimate `json:"estimate"`
		Offer    struct {
			ID uint64 `json:"id"`
		} `json:"offer"`
	}
	if err := json.Unmarshal([]byte(row.PricingSnapshot), &snap); err != nil ||
		snap.Estimate.TotalCents != row.TotalCents ||
		snap.Offer.ID != in.OfferID {
		return checkoutIntentEntity{}, false, ErrConflict
	}
	return checkoutIntentEntity{
		id:              row.IntentID,
		merchant:        row.MerchantOrderNo,
		paymentID:       row.PaymentOrderID,
		openid:          row.OpenID,
		portID:          row.PortCode,
		deviceID:        row.DeviceID,
		stationID:       row.StationID,
		estimate:        snap.Estimate,
		discount:        row.DiscountCents,
		couponID:        cID,
		buyInsurance:    row.BuyInsurance,
		insuranceFee:    row.InsuranceFeeCents,
		insurancePayout: row.InsurancePayoutCents,
		expiresAt:       expiresAt,
	}, true, nil
}

// verifyAndResolveCheckoutInTxCtx 在写事务内复核最新计费规则、保险策略及前端期望报价，防并发改价与策略下线。
func verifyAndResolveCheckoutInTxCtx(
	ctx context.Context,
	gw *serviceclient.Client,
	userID uint64,
	in CheckoutRequest,
	quote *pricing.CheckoutQuote,
) (*pricing.CheckoutQuote, bool, int64, int64, int64, int64, error) {
	pol, err := insurance.ReadEffectivePolicyCtx(ctx, quote.Station)
	if err != nil {
		return nil, false, 0, 0, 0, 0, err
	}
	activeRule, err := pricing.LoadActiveRuleCtx(ctx, quote.Station, quote.Port.DeviceID)
	if err != nil {
		if errors.Is(err, pricing.ErrActiveRuleMissing) || errors.Is(err, pricing.ErrActiveRuleInvalid) {
			return nil, false, 0, 0, 0, 0, pricing.ErrCheckoutPricing
		}
		return nil, false, 0, 0, 0, 0, err
	}
	if activeRule.ID != quote.RuleID || activeRule.Version != quote.Version {
		if latest, qErr := pricing.CheckoutScanOffer(ctx, nil, gw, in.PortID, in.OfferID, time.Now().UTC()); qErr == nil {
			reply, bErr := buildQuoteReplyCtx(ctx, userID, in, latest, pol)
			if bErr != nil {
				return nil, false, 0, 0, 0, 0, bErr
			}
			return nil, false, 0, 0, 0, 0, &QuoteChangedError{Quote: reply}
		} else if gw != nil && errors.Is(qErr, pricing.ErrCheckoutOffer) && in.hasExpectedQuote() {
			if latest, ok := tryBuildSupersededOfferQuote(ctx, nil, gw, userID, in); ok {
				return nil, false, 0, 0, 0, 0, &QuoteChangedError{Quote: latest}
			}
		}
		return nil, false, 0, 0, 0, 0, pricing.ErrCheckoutOffer
	}

	insEnabled, buyApplied, insFee, insPayout, _, _ := resolveInsuranceSelection(pol, quote.Offer, in.BuyInsurance)
	if in.BuyInsurance && !insEnabled {
		reply, bErr := buildQuoteReplyCtx(ctx, userID, in, quote, pol)
		if bErr != nil {
			return nil, false, 0, 0, 0, 0, bErr
		}
		return nil, false, 0, 0, 0, 0, &QuoteChangedError{Quote: reply}
	}
	if (in.ExpectedTotalCents != nil && *in.ExpectedTotalCents != quote.Estimate.TotalCents) ||
		(in.ExpectedInsuranceFeeCents != nil && *in.ExpectedInsuranceFeeCents != insFee) ||
		(in.ExpectedInsurancePayoutCents != nil && *in.ExpectedInsurancePayoutCents != insPayout) {
		reply, bErr := buildQuoteReplyCtx(ctx, userID, in, quote, pol)
		if bErr != nil {
			return nil, false, 0, 0, 0, 0, bErr
		}
		return nil, false, 0, 0, 0, 0, &QuoteChangedError{Quote: reply}
	}

	var discount int64
	if in.CouponGrantID != 0 {
		discount, err = PrepareHoldWithInsuranceCtx(ctx, userID, in.CouponGrantID, quote.Estimate.TotalCents, insFee)
		if err != nil {
			return nil, false, 0, 0, 0, 0, err
		}
	}
	payable, ok := PayableWithInsuranceCents(quote.Estimate.TotalCents, discount, insFee)
	if !ok {
		return nil, false, 0, 0, 0, 0, ErrConflict
	}
	if in.ExpectedPayableCents != nil && *in.ExpectedPayableCents != payable {
		reply, bErr := buildQuoteReplyCtx(ctx, userID, in, quote, pol)
		if bErr != nil {
			return nil, false, 0, 0, 0, 0, bErr
		}
		return nil, false, 0, 0, 0, 0, &QuoteChangedError{Quote: reply}
	}
	return quote, buyApplied, insFee, insPayout, discount, payable, nil
}

func reserveOrReplayCheckoutIntentCtx(ctx context.Context, userID uint64, in CheckoutRequest, quote *pricing.CheckoutQuote) (checkoutIntentEntity, error) {
	return reserveOrReplayWithGatewayCtx(ctx, nil, userID, in, quote)
}

func reserveOrReplayWithGatewayCtx(ctx context.Context, gw *serviceclient.Client, userID uint64, in CheckoutRequest, quote *pricing.CheckoutQuote) (checkoutIntentEntity, error) {
	intent, err := reserveCheckoutIntentCtx(ctx, gw, userID, in, quote)
	var held *HoldErr
	if !errors.Is(err, ErrConflict) && !errors.As(err, &held) {
		return intent, err
	}
	// 同一请求并发重试可能先看到对方占券。核对请求身份后优先重放已提交的意图。
	replay, found, replayErr := replayCheckoutIntentCtx(ctx, userID, in)
	if replayErr != nil {
		return checkoutIntentEntity{}, replayErr
	}
	if found {
		return replay, nil
	}
	return intent, err
}

func reserveCheckoutIntentCtx(ctx context.Context, gw *serviceclient.Client, userID uint64, in CheckoutRequest, quote *pricing.CheckoutQuote) (checkoutIntentEntity, error) {
	return db.TransactionValue(mysql.ReadCommitted(ctx), func(ctx context.Context) (checkoutIntentEntity, error) {
		expiresAt := dbtime.UTCMillis(time.Now().UTC().Add(5 * time.Minute))
		intentID := uuid.NewString()
		if err := releaseCheckoutExpiredCtx(ctx, userID, quote.Port.PortID, in.CouponGrantID); err != nil {
			return checkoutIntentEntity{}, err
		}
		checkedQuote, buyApplied, insFee, insPayout, discount, payable, err := verifyAndResolveCheckoutInTxCtx(ctx, gw, userID, in, quote)
		if err != nil {
			return checkoutIntentEntity{}, err
		}
		quote = checkedQuote

		openid, err := db.Table("user").
			WhereEq("id", userID).
			WhereEq("status", "active").
			WhereNull("deleted_at").
			Value[[]byte](ctx, "openid")
		if err != nil {
			return checkoutIntentEntity{}, err
		}
		if len(openid) == 0 {
			return checkoutIntentEntity{}, ErrConflict
		}

		seq, err := idgen.NextCtx(ctx)
		if err != nil {
			return checkoutIntentEntity{}, err
		}
		merchantNo := "P" + formatUint64(seq)

		occupied, err := OccupiedPortCtx(ctx, quote.Port.PortID)
		if err != nil {
			return checkoutIntentEntity{}, err
		}
		if occupied {
			return checkoutIntentEntity{}, ErrConflict
		}

		var couponParam any
		if in.CouponGrantID > 0 {
			couponParam = in.CouponGrantID
		}
		expParam := dbtime.FormatMySQLParam(expiresAt)
		payID64, err := db.Table("payment_order").InsertGetID(ctx, db.Values{
			"order_no":        merchantNo,
			"biz_type":        "charge",
			"biz_id":          0,
			"user_id":         userID,
			"pay_method":      "wechat",
			"total_cents":     payable,
			"discount_cents":  discount,
			"coupon_grant_id": couponParam,
			"status":          "initiated",
			"expired_at":      expParam,
		})
		if err != nil {
			return checkoutIntentEntity{}, err
		}
		payID := uint64(payID64)

		if err := db.Table("charge_payment_intent").Insert(ctx, db.Values{
			"intent_id":              intentID,
			"client_request_id":      in.ClientRequestID,
			"merchant_order_no":      merchantNo,
			"payment_order_id":       payID,
			"user_id":                userID,
			"openid":                 openid,
			"device_id":              quote.Port.DeviceID,
			"port_no":                quote.Port.PortNo,
			"port_code":              quote.Port.PortID,
			"station_id":             quote.Station,
			"pricing_rule_id":        quote.RuleID,
			"pricing_rule_version":   quote.Version,
			"pricing_snapshot":       string(quote.Snapshot),
			"estimated_kwh":          0.000,
			"estimated_minutes":      quote.Estimate.EstimatedMinutes,
			"electric_cents":         quote.Estimate.ElectricCents,
			"service_cents":          quote.Estimate.ServiceCents,
			"total_cents":            quote.Estimate.TotalCents,
			"discount_cents":         discount,
			"coupon_grant_id":        couponParam,
			"charge_mode":            quote.Estimate.ChargeMode,
			"charge_quantity":        quote.Estimate.ChargeQuantity,
			"status":                 "initiated",
			"expires_at":             expParam,
			"offer_id":               in.OfferID,
			"buy_insurance":          buyApplied,
			"insurance_fee_cents":    insFee,
			"insurance_payout_cents": insPayout,
		}); err != nil {
			if mysql.IsUniqueViolation(err) {
				if strings.Contains(err.Error(), "uk_active_coupon") {
					return checkoutIntentEntity{}, &HoldErr{Reason: "该券已预占在未完成的支付中"}
				}
				return checkoutIntentEntity{}, ErrConflict
			}
			return checkoutIntentEntity{}, err
		}
		if in.CouponGrantID > 0 {
			if err := MarkReservedCtx(ctx, userID, in.CouponGrantID, intentID); err != nil {
				return checkoutIntentEntity{}, err
			}
		}
		return checkoutIntentEntity{
			id:              intentID,
			merchant:        merchantNo,
			paymentID:       payID,
			openid:          openid,
			portID:          quote.Port.PortID,
			deviceID:        quote.Port.DeviceID,
			stationID:       quote.Station,
			estimate:        quote.Estimate,
			discount:        discount,
			couponID:        in.CouponGrantID,
			buyInsurance:    buyApplied,
			insuranceFee:    insFee,
			insurancePayout: insPayout,
			expiresAt:       expiresAt,
		}, nil
	})
}

type fmtPrepayErr struct{ err error }

func startBalanceCheckout(
	ctx context.Context,
	sqlDB *sql.DB,
	gw *serviceclient.Client,
	userID uint64,
	in CheckoutRequest,
) (StartReply, error) {
	if reply, found, err := replayBalanceCheckoutCtx(ctx, userID, in); err != nil {
		return StartReply{}, err
	} else if found {
		return reply, nil
	}
	quote, err := pricing.CheckoutScanOffer(ctx, sqlDB, gw, in.PortID, in.OfferID, time.Now().UTC())
	if err != nil {
		if errors.Is(err, pricing.ErrCheckoutOffer) && in.hasExpectedQuote() {
			if latest, ok := tryBuildSupersededOfferQuote(ctx, sqlDB, gw, userID, in); ok {
				return StartReply{}, &QuoteChangedError{Quote: latest}
			}
		}
		return StartReply{}, err
	}
	reply, err := reserveBalanceCheckoutCtx(ctx, gw, userID, in, quote)
	var held *HoldErr
	if errors.Is(err, ErrConflict) || errors.As(err, &held) {
		if replayed, found, rErr := replayBalanceCheckoutCtx(ctx, userID, in); rErr != nil {
			return StartReply{}, rErr
		} else if found {
			return replayed, nil
		}
	}
	return reply, err
}

func replayBalanceCheckoutCtx(ctx context.Context, userID uint64, in CheckoutRequest) (StartReply, bool, error) {
	row, err := db.SelectOne[replayIntentRowEntity](
		ctx,
		`SELECT i.intent_id, i.merchant_order_no, i.payment_order_id, CAST(p.pay_method AS CHAR) AS pay_method,
		 COALESCE(c.order_no, '') AS charge_order_no, i.openid, i.port_code, i.device_id,
		 i.station_id, i.electric_cents, i.service_cents, i.pricing_snapshot, i.discount_cents, i.expires_at,
		 CAST(i.status AS CHAR) AS status, i.total_cents, i.coupon_grant_id, i.offer_id,
		 i.buy_insurance, i.insurance_fee_cents, i.insurance_payout_cents, p.total_cents AS payable_cents
		 FROM charge_payment_intent i
		 JOIN payment_order p ON p.id = i.payment_order_id AND p.deleted_at IS NULL
		 LEFT JOIN charge_order c ON c.id = i.charge_order_id AND c.deleted_at IS NULL
		 WHERE i.user_id = ? AND i.client_request_id = ? LIMIT 1`,
		userID, in.ClientRequestID,
	)
	if db.IsNotFound(err) {
		return StartReply{}, false, nil
	}
	if err != nil {
		return StartReply{}, false, err
	}
	var cID uint64
	if row.CouponGrantID.Valid && row.CouponGrantID.Int64 > 0 {
		cID = uint64(row.CouponGrantID.Int64)
	}
	expPay, ok := PayableWithInsuranceCents(row.TotalCents, row.DiscountCents, row.InsuranceFeeCents)
	if row.PayMethod != PayMethodBalance ||
		row.PortCode != in.PortID ||
		cID != in.CouponGrantID ||
		row.BuyInsurance != in.BuyInsurance ||
		!row.OfferID.Valid || uint64(row.OfferID.Int64) != in.OfferID ||
		row.Status != "paid" ||
		row.ChargeOrderNo == "" ||
		!ok || expPay != row.PayableCents {
		return StartReply{}, false, ErrConflict
	}
	var snap struct {
		Estimate pricing.Estimate `json:"estimate"`
		Offer    struct {
			ID uint64 `json:"id"`
		} `json:"offer"`
	}
	if err := json.Unmarshal([]byte(row.PricingSnapshot), &snap); err != nil ||
		snap.Estimate.TotalCents != row.TotalCents ||
		snap.Offer.ID != in.OfferID {
		return StartReply{}, false, ErrConflict
	}
	return StartReply{
		IntentID:             row.IntentID,
		MerchantOrderNo:      row.MerchantOrderNo,
		PayMethod:            PayMethodBalance,
		Paid:                 true,
		ChargeOrderNo:        row.ChargeOrderNo,
		PortID:               row.PortCode,
		DeviceID:             row.DeviceID,
		StationID:            row.StationID,
		ElectricCents:        row.ElectricCents,
		ServiceCents:         row.ServiceCents,
		TotalCents:           row.TotalCents,
		DiscountCents:        row.DiscountCents,
		PayableCents:         row.PayableCents,
		CouponGrantID:        cID,
		BuyInsurance:         row.BuyInsurance,
		InsuranceFeeCents:    row.InsuranceFeeCents,
		InsurancePayoutCents: row.InsurancePayoutCents,
		ExpiresAt:            row.ExpiresAt.UTC(),
	}, true, nil
}

func occupiedPortExcludingIntentCtx(ctx context.Context, portID, intentID string) (bool, error) {
	return db.SelectOne[bool](
		ctx,
		`SELECT EXISTS (SELECT 1 FROM charge_payment_intent i LEFT JOIN charge_order c ON c.id = i.charge_order_id
		 WHERE i.port_code = ? AND i.intent_id <> ? AND ((i.status = 'initiated' AND i.expires_at > UTC_TIMESTAMP(3))
		   OR (i.status = 'paid' AND c.business_status IN ('pending_start', 'charging'))))`,
		portID, intentID,
	)
}

func reserveBalanceCheckoutCtx(ctx context.Context, gw *serviceclient.Client, userID uint64, in CheckoutRequest, quote *pricing.CheckoutQuote) (StartReply, error) {
	return db.TransactionValue(mysql.ReadCommitted(ctx), func(ctx context.Context) (StartReply, error) {
		nowUTC := dbtime.UTCMillis(time.Now().UTC())
		nowParam := dbtime.FormatMySQLParam(nowUTC)
		expiresAt := dbtime.UTCMillis(nowUTC.Add(5 * time.Minute))
		expParam := dbtime.FormatMySQLParam(expiresAt)
		intentID := uuid.NewString()

		// 按全仓资金事务锁序优先锁定用户钱包，再释放过期预占与锁定优惠券。
		lockedW, err := wallet.LockCtx(ctx, userID)
		if db.IsNotFound(err) {
			return StartReply{}, ErrInsufficientBalance
		}
		if err != nil {
			return StartReply{}, err
		}
		if !lockedW.Active() {
			return StartReply{}, ErrWalletFrozen
		}
		if err := releaseCheckoutExpiredCtx(ctx, userID, quote.Port.PortID, in.CouponGrantID); err != nil {
			return StartReply{}, err
		}
		checkedQuote, buyApplied, insFee, insPayout, discount, payable, err := verifyAndResolveCheckoutInTxCtx(ctx, gw, userID, in, quote)
		if err != nil {
			return StartReply{}, err
		}
		quote = checkedQuote
		if lockedW.Available() < payable {
			return StartReply{}, ErrInsufficientBalance
		}

		openid, err := db.Table("user").
			WhereEq("id", userID).
			WhereEq("status", "active").
			WhereNull("deleted_at").
			Value[[]byte](ctx, "openid")
		if db.IsNotFound(err) {
			return StartReply{}, ErrConflict
		}
		if err != nil {
			return StartReply{}, err
		}

		occupied, err := OccupiedPortCtx(ctx, quote.Port.PortID)
		if err != nil {
			return StartReply{}, err
		}
		if occupied {
			return StartReply{}, ErrConflict
		}

		seq, err := idgen.NextCtx(ctx)
		if err != nil {
			return StartReply{}, err
		}
		merchantNo := "P" + formatUint64(seq)
		orderNo, ok := ChargeOrderNo(quote.Port.DeviceID, quote.Port.PortNo, nowUTC)
		if !ok {
			return StartReply{}, ErrOrderNumber
		}
		orderExists, err := db.Table("charge_order").
			WhereEq("order_no", orderNo).
			WhereNull("deleted_at").
			Exists(ctx)
		if err != nil {
			return StartReply{}, err
		}
		if orderExists {
			return StartReply{}, ErrOrderNumber
		}

		var couponParam any
		if in.CouponGrantID > 0 {
			couponParam = in.CouponGrantID
		}
		payID64, err := db.Table("payment_order").InsertGetID(ctx, db.Values{
			"order_no":        merchantNo,
			"biz_type":        "charge",
			"biz_id":          0,
			"user_id":         userID,
			"pay_method":      PayMethodBalance,
			"total_cents":     payable,
			"paid_cents":      payable,
			"discount_cents":  discount,
			"coupon_grant_id": couponParam,
			"status":          "paid",
			"paid_at":         nowParam,
			"expired_at":      expParam,
		})
		if err != nil {
			return StartReply{}, err
		}
		payID := uint64(payID64)

		if err := db.Table("charge_payment_intent").Insert(ctx, db.Values{
			"intent_id":              intentID,
			"client_request_id":      in.ClientRequestID,
			"merchant_order_no":      merchantNo,
			"payment_order_id":       payID,
			"user_id":                userID,
			"openid":                 openid,
			"device_id":              quote.Port.DeviceID,
			"port_no":                quote.Port.PortNo,
			"port_code":              quote.Port.PortID,
			"station_id":             quote.Station,
			"pricing_rule_id":        quote.RuleID,
			"pricing_rule_version":   quote.Version,
			"pricing_snapshot":       string(quote.Snapshot),
			"estimated_kwh":          0.000,
			"estimated_minutes":      quote.Estimate.EstimatedMinutes,
			"electric_cents":         quote.Estimate.ElectricCents,
			"service_cents":          quote.Estimate.ServiceCents,
			"total_cents":            quote.Estimate.TotalCents,
			"discount_cents":         discount,
			"coupon_grant_id":        couponParam,
			"charge_mode":            quote.Estimate.ChargeMode,
			"charge_quantity":        quote.Estimate.ChargeQuantity,
			"status":                 "initiated",
			"expires_at":             expParam,
			"offer_id":               in.OfferID,
			"buy_insurance":          buyApplied,
			"insurance_fee_cents":    insFee,
			"insurance_payout_cents": insPayout,
		}); err != nil {
			if mysql.IsUniqueViolation(err) {
				if strings.Contains(err.Error(), "uk_active_coupon") {
					return StartReply{}, &HoldErr{Reason: "该券已预占在未完成的支付中"}
				}
				return StartReply{}, ErrConflict
			}
			return StartReply{}, err
		}

		// 并发双余额下单时若另一方恰好刚切为 paid，复用排除自身后的占用复检拦截。
		otherOccupied, err := occupiedPortExcludingIntentCtx(ctx, quote.Port.PortID, intentID)
		if err != nil {
			return StartReply{}, err
		}
		if otherOccupied {
			return StartReply{}, ErrConflict
		}

		if err := lockedW.DebitChargeCtx(ctx, payable, merchantNo, "scan balance charge"); err != nil {
			if errors.Is(err, wallet.ErrInvalidBalance) {
				return StartReply{}, ErrInsufficientBalance
			}
			return StartReply{}, err
		}

		orderID64, err := db.Table("charge_order").InsertGetID(ctx, db.Values{
			"order_no":               orderNo,
			"user_id":                userID,
			"device_id":              quote.Port.DeviceID,
			"port_no":                quote.Port.PortNo,
			"port_code":              quote.Port.PortID,
			"payment_order_id":       payID,
			"business_status":        "pending_start",
			"payment_status":         "paid",
			"charge_mode":            quote.Estimate.ChargeMode,
			"charge_quantity":        quote.Estimate.ChargeQuantity,
			"discount_cents":         discount,
			"insurance_fee_cents":    insFee,
			"insurance_payout_cents": insPayout,
		})
		if err != nil {
			return StartReply{}, err
		}
		if orderID64 <= 0 {
			return StartReply{}, ErrConflict
		}
		orderID := uint64(orderID64)

		if err := db.Table("charge_order_pricing").Insert(ctx, db.Values{
			"charge_order_id":   orderID,
			"payment_intent_id": intentID,
			"user_id":           userID,
			"port_code":         quote.Port.PortID,
			"pricing_snapshot":  string(quote.Snapshot),
		}); err != nil {
			return StartReply{}, err
		}

		affP, err := db.Table("payment_order").
			WhereEq("id", payID).
			WhereEq("biz_id", 0).
			WhereEq("status", "paid").
			Update(ctx, db.Values{"biz_id": orderID})
		if err != nil {
			return StartReply{}, err
		}
		affI, err := db.Table("charge_payment_intent").
			WhereEq("intent_id", intentID).
			WhereEq("status", "initiated").
			WhereNull("charge_order_id").
			Update(ctx, db.Values{
				"status":          "paid",
				"paid_at":         nowParam,
				"charge_order_id": orderID,
			})
		if err != nil {
			return StartReply{}, err
		}
		if affP != 1 || affI != 1 {
			return StartReply{}, ErrConflict
		}

		if in.CouponGrantID > 0 {
			if err := MarkReservedCtx(ctx, userID, in.CouponGrantID, intentID); err != nil {
				return StartReply{}, err
			}
			if err := RedeemCtx(ctx, Redemption{
				GrantID:      in.CouponGrantID,
				UserID:       userID,
				Payment:      payID,
				IntentID:     intentID,
				Total:        quote.Estimate.TotalCents,
				Discount:     discount,
				InsuranceFee: insFee,
				OrderNo:      orderNo,
			}); err != nil {
				return StartReply{}, err
			}
		}

		evID := "B" + strings.ReplaceAll(intentID, "-", "")[:32]
		if err := db.Table("charge_event_log").Insert(ctx, db.Values{
			"charge_order_id": orderID,
			"event_id":        evID,
			"event":           "payment_confirmed",
			"actor":           "wallet_balance",
			"detail":          "wallet balance payment confirmed",
			"occurred_at":     nowParam,
		}); err != nil {
			return StartReply{}, err
		}
		if err := outbox.EnqueueCtx(ctx, evID, "charge_payment_confirmed_stream", map[string]any{
			"event_id":         evID,
			"charge_order_id":  orderID,
			"order_no":         orderNo,
			"payment_order_id": payID,
		}); err != nil {
			return StartReply{}, err
		}

		return StartReply{
			IntentID:             intentID,
			MerchantOrderNo:      merchantNo,
			PayMethod:            PayMethodBalance,
			Paid:                 true,
			ChargeOrderNo:        orderNo,
			PortID:               quote.Port.PortID,
			DeviceID:             quote.Port.DeviceID,
			StationID:            quote.Station,
			ElectricCents:        quote.Estimate.ElectricCents,
			ServiceCents:         quote.Estimate.ServiceCents,
			TotalCents:           quote.Estimate.TotalCents,
			DiscountCents:        discount,
			PayableCents:         payable,
			CouponGrantID:        in.CouponGrantID,
			BuyInsurance:         buyApplied,
			InsuranceFeeCents:    insFee,
			InsurancePayoutCents: insPayout,
			ExpiresAt:            expiresAt,
		}, nil
	})
}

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
