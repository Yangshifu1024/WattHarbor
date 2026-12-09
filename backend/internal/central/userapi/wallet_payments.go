package userapi

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.laravel.com/web"

	"wattharbor/internal/domain/customer"
	"wattharbor/internal/domain/device"
	"wattharbor/internal/domain/payment"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/domain/wallet"
	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/kit/paging"
)

// ==================== 扫码预支付与优惠券报价 ====================

func (s *Service) handleScanStart(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	if s.paymentProvider == nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "payment provider unavailable")
	}
	in, ok := decodeStrictJSON[payment.CheckoutInput](r, 16<<10)
	if !ok || len(in.ClientRequestID) > 36 || !device.CodeValid(in.PortID) {
		return respondBadRequest(r, "invalid payment request")
	}
	if _, err := uuid.Parse(in.ClientRequestID); err != nil {
		return respondBadRequest(r, "invalid payment request")
	}
	if in.OfferID == 0 {
		return respondBadRequest(r, "请选择后台发布的充电方案")
	}
	reply, err := payment.StartCheckout(r.Context(), s.db, s.gateway, s.paymentProvider, userID, in)
	if err != nil {
		return respondCheckoutErr(r, err)
	}
	return respondOK(r, reply)
}

func (s *Service) handleScanCouponQuote(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	in, ok := decodeStrictJSON[payment.CheckoutInput](r, 16<<10)
	if !ok || !device.CodeValid(in.PortID) {
		return respondBadRequest(r, "invalid coupon quote")
	}
	if in.ClientRequestID != "" {
		if len(in.ClientRequestID) > 36 {
			return respondBadRequest(r, "invalid coupon quote")
		}
		if _, err := uuid.Parse(in.ClientRequestID); err != nil {
			return respondBadRequest(r, "invalid coupon quote")
		}
	}
	if in.OfferID == 0 {
		return respondBadRequest(r, "请选择后台发布的充电方案")
	}
	reply, err := payment.QuoteCheckout(r.Context(), s.db, s.gateway, userID, in)
	if err != nil {
		return respondCheckoutErr(r, err)
	}
	return respondOK(r, reply)
}

func respondCheckoutErr(r *web.Request, err error) *web.Response {
	var holdErr *payment.HoldErr
	if errors.As(err, &holdErr) {
		return respondWithCode(r, http.StatusConflict, 2001, holdErr.Reason)
	}
	switch {
	case errors.Is(err, pricing.ErrCheckoutNotFound):
		return respondWithCode(r, http.StatusNotFound, 1004, "port not found")
	case errors.Is(err, pricing.ErrCheckoutGateway):
		slog.Warn("扫码下单读取设备失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "gateway unavailable")
	case errors.Is(err, pricing.ErrCheckoutPaused):
		return respondWithCode(r, http.StatusConflict, 2001, "设备已暂停服务，请选择其他设备")
	case errors.Is(err, pricing.ErrCheckoutPort):
		return respondWithCode(r, http.StatusConflict, 2001, "port unavailable")
	case errors.Is(err, pricing.ErrCheckoutPricing):
		return respondWithCode(r, http.StatusConflict, 2004, "pricing unavailable")
	case errors.Is(err, pricing.ErrCheckoutOffer):
		return respondWithCode(r, http.StatusConflict, 2004, "充电方案已下架")
	case errors.Is(err, pricing.ErrCheckoutEstimate):
		return respondBadRequest(r, "invalid charging estimate")
	case errors.Is(err, payment.ErrPrepayDisabled), payment.IsPrepayChannelError(err):
		slog.Warn("充电预支付暂不可用", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 3001, "payment prepay unavailable")
	case errors.Is(err, payment.ErrConflict):
		return respondWithCode(r, http.StatusConflict, 2001, "payment intent unavailable")
	default:
		slog.Warn("保存扫码支付申请失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5001, "payment storage unavailable")
	}
}

// ==================== 钱包充值、模拟支付与微信回调 ====================

func (s *Service) handleWalletRechargeCreate(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	in, ok := decodeJSON[payment.RechargeInput](r, 16<<10)
	if !ok {
		return respondBadRequest(r, "请求体无效")
	}
	type fieldErr struct {
		Field string `json:"field"`
		Rule  string `json:"rule"`
	}
	var fields []fieldErr
	if len(in.RequestID) > 36 {
		fields = append(fields, fieldErr{Field: "request_id", Rule: "uuid"})
	} else if _, err := uuid.Parse(in.RequestID); err != nil {
		fields = append(fields, fieldErr{Field: "request_id", Rule: "uuid"})
	}
	if in.AmountCents < 100 || in.AmountCents > 5_000_000 {
		fields = append(fields, fieldErr{Field: "amount_cents", Rule: "100..5000000"})
	}
	if len(fields) > 0 {
		return respondWithData(r, http.StatusBadRequest, 1005, "充值参数不合法", fields)
	}

	reply, err := payment.CreateRecharge(r.Context(), s.db, s.paymentProvider, userID, in)
	if err != nil {
		if errors.Is(err, payment.ErrConflict) {
			return respondWithCode(r, http.StatusConflict, 2009, "请求号冲突或钱包已冻结")
		}
		if errors.Is(err, sql.ErrNoRows) {
			return respondWithCode(r, http.StatusNotFound, 1004, "记录不存在")
		}
		if errors.Is(err, payment.ErrPrepayDisabled) {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "支付渠道未配置")
		}
		if payment.IsPrepayChannelError(err) {
			slog.Warn("充值预支付暂不可用", "error", err)
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "支付渠道暂不可用，请重试同一充值单")
		}
		slog.Warn("保存充值申请失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
	}
	return respondOK(r, reply)
}

type simConfirmInput struct {
	MerchantOrderNo string `json:"merchant_order_no"`
}

func (s *Service) handleDevelopmentPaymentConfirm(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	in, ok := decodeJSON[simConfirmInput](r, 16<<10)
	if !ok || len(in.MerchantOrderNo) < 1 || len(in.MerchantOrderNo) > 64 {
		return respondWithCode(r, http.StatusBadRequest, 1005, "invalid payment request")
	}
	var payID uint64
	var openidBytes []byte
	var cents int64
	var createdAt time.Time
	err := s.db.QueryRowContext(
		r.Context(),
		`SELECT p.id, u.openid, p.total_cents, p.created_at FROM payment_order p
		 JOIN `+"`user`"+` u ON u.id = p.user_id AND u.deleted_at IS NULL
		 WHERE p.order_no = ? AND p.user_id = ? AND p.pay_method = 'wechat' AND p.deleted_at IS NULL LIMIT 1`,
		in.MerchantOrderNo, userID,
	).Scan(&payID, &openidBytes, &cents, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return respondWithCode(r, http.StatusNotFound, 1004, "payment not found")
	}
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5001, "payment unavailable")
	}

	var providerName sql.NullString
	err = s.db.QueryRowContext(
		r.Context(),
		"SELECT JSON_UNQUOTE(JSON_EXTRACT(params_json, '$.provider')) FROM charge_prepay WHERE payment_order_id = ?",
		payID,
	).Scan(&providerName)
	if err != nil || !providerName.Valid || providerName.String != "simulation" {
		return respondWithCode(r, http.StatusConflict, 3001, "payment is not a simulated checkout")
	}
	if s.appID == "" || len(openidBytes) == 0 {
		return respondWithCode(r, http.StatusServiceUnavailable, 5001, "simulation persistence unavailable")
	}

	reply, err := payment.ApplyVerifiedPayment(r.Context(), s.db, paychannel.VerifiedPayment{
		Provider:    "simulation",
		Merchant:    "local-simulation",
		App:         s.appID,
		OrderNo:     in.MerchantOrderNo,
		Transaction: "SIMH5" + in.MerchantOrderNo,
		OpenID:      string(openidBytes),
		Cents:       cents,
		At:          createdAt.UTC(),
	})
	if err != nil {
		if errors.Is(err, payment.ErrConflict) {
			return respondWithCode(r, http.StatusConflict, 3001, "simulation payment conflict")
		}
		slog.Warn("模拟支付到账失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5001, "simulation persistence unavailable")
	}
	return respondOK(r, reply)
}

func (s *Service) handleWechatCallback(r *web.Request) *web.Response {
	if s.paymentProvider == nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "payment callback unavailable")
	}
	raw, err := readBoundedBody(r, 1<<20)
	if err != nil {
		return respondWithCode(r, http.StatusBadRequest, 3001, "invalid payment notification")
	}
	verified, err := s.paymentProvider.VerifyPayment(r.Context(), r.Request.Header, raw)
	if err != nil {
		return respondWithCode(r, http.StatusBadRequest, 3001, "invalid payment notification")
	}
	if _, err := payment.ApplyVerifiedPayment(r.Context(), s.db, verified); err != nil {
		if errors.Is(err, payment.ErrConflict) {
			return respondWithCode(r, http.StatusConflict, 3001, "payment does not match intent")
		}
		slog.Warn("支付通知到账失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5001, "payment persistence unavailable")
	}
	return &web.Response{Status: http.StatusNoContent}
}

// ==================== 用户钱包只读视图与退款申请 ====================

func (s *Service) handleWalletBalance(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	var balance, frozen int64
	status := "active"
	err := s.db.QueryRowContext(
		r.Context(),
		"SELECT balance_cents, frozen_cents, CAST(status AS CHAR) FROM wallet_account WHERE user_id = ? AND deleted_at IS NULL LIMIT 1",
		userID,
	).Scan(&balance, &frozen, &status)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		slog.Warn("读取用户钱包失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "钱包暂时无法读取")
	}
	avail := max(balance-frozen, 0)
	return respondOK(r, map[string]any{
		"balance_cents":   balance,
		"frozen_cents":    frozen,
		"available_cents": avail,
		"status":          status,
	})
}

type walletTxnItem struct {
	ID                uint64    `json:"id"`
	TxnNo             string    `json:"txn_no"`
	UserID            uint64    `json:"user_id"`
	WalletAccountID   uint64    `json:"wallet_account_id"`
	Direction         string    `json:"direction"`
	AmountCents       int64     `json:"amount_cents"`
	BalanceAfterCents int64     `json:"balance_after_cents"`
	BizType           string    `json:"biz_type"`
	BizRef            *string   `json:"biz_ref"`
	Note              *string   `json:"note"`
	CreatedMonth      time.Time `json:"created_month"`
	CreatedAt         time.Time `json:"created_at"`
}

func (s *Service) handleWalletTransactions(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.Read(raw, 20)
	if err != nil {
		return respondBadRequest(r, err.Error())
	}
	dirRaw, _ := paging.QueryFirst(raw, "direction")
	dir := strings.TrimSpace(dirRaw)
	if dir != "" && dir != "in" && dir != "out" {
		return respondBadRequest(r, "收支方向无效")
	}
	where := " FROM wallet_txn WHERE user_id = ?"
	args := []any{userID}
	if dir != "" {
		where += " AND direction = ?"
		args = append(args, dir)
	}
	var total int64
	if err := s.db.QueryRowContext(r.Context(), "SELECT COUNT(*)"+where, args...).Scan(&total); err != nil {
		slog.Warn("读取用户钱包流水计数失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "资金流水暂时无法读取")
	}
	rows, err := s.db.QueryContext(
		r.Context(),
		`SELECT id, txn_no, user_id, wallet_account_id, CAST(direction AS CHAR) AS direction,
		 amount_cents, balance_after_cents, CAST(biz_type AS CHAR) AS biz_type,
		 biz_ref, note, created_month, created_at`+where+" ORDER BY id DESC LIMIT ? OFFSET ?",
		append(args, page.Size, page.Offset())...,
	)
	if err != nil {
		slog.Warn("读取用户钱包流水失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "资金流水暂时无法读取")
	}
	defer func() { _ = rows.Close() }()

	items := make([]walletTxnItem, 0)
	for rows.Next() {
		var it walletTxnItem
		var bizRef, note sql.NullString
		var createdMonth, createdAt time.Time
		if err := rows.Scan(
			&it.ID, &it.TxnNo, &it.UserID, &it.WalletAccountID, &it.Direction,
			&it.AmountCents, &it.BalanceAfterCents, &it.BizType,
			&bizRef, &note, &createdMonth, &createdAt,
		); err != nil {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "资金流水暂时无法读取")
		}
		if bizRef.Valid {
			v := bizRef.String
			it.BizRef = &v
		}
		if note.Valid {
			v := note.String
			it.Note = &v
		}
		it.CreatedMonth = createdMonth.UTC()
		it.CreatedAt = createdAt.UTC()
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "资金流水暂时无法读取")
	}
	return respondOK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

type walletRechargeListItem struct {
	RequestID   string     `json:"request_id"`
	AmountCents int64      `json:"amount_cents"`
	Status      string     `json:"status"`
	ExpiresAt   *time.Time `json:"expires_at"`
	CreatedAt   time.Time  `json:"created_at"`
	CanPay      bool       `json:"can_pay"`
}

func (s *Service) handleWalletRecharges(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	page, err := paging.Read(r.Request.URL.RawQuery, 20)
	if err != nil {
		return respondBadRequest(r, err.Error())
	}
	var total int64
	if err := s.db.QueryRowContext(
		r.Context(),
		"SELECT COUNT(*) FROM wallet_recharge_request r JOIN payment_order p ON p.id = r.payment_order_id AND p.user_id = r.user_id WHERE r.user_id = ?",
		userID,
	).Scan(&total); err != nil {
		slog.Warn("读取用户钱包充值计数失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
	}
	rows, err := s.db.QueryContext(
		r.Context(),
		`SELECT r.request_id, r.amount_cents, r.created_at, CAST(p.status AS CHAR) AS status, p.expired_at
		 FROM wallet_recharge_request r JOIN payment_order p ON p.id = r.payment_order_id AND p.user_id = r.user_id
		 WHERE r.user_id = ? ORDER BY r.created_at DESC, r.request_id LIMIT ? OFFSET ?`,
		userID, page.Size, page.Offset(),
	)
	if err != nil {
		slog.Warn("读取用户钱包充值列表失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
	}
	defer func() { _ = rows.Close() }()

	now := time.Now().UTC()
	items := make([]walletRechargeListItem, 0)
	for rows.Next() {
		var it walletRechargeListItem
		var createdAt time.Time
		var exp sql.NullTime
		if err := rows.Scan(&it.RequestID, &it.AmountCents, &createdAt, &it.Status, &exp); err != nil {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
		}
		it.CreatedAt = createdAt.UTC()
		if exp.Valid {
			t := exp.Time.UTC()
			it.ExpiresAt = &t
			it.CanPay = it.Status == "initiated" && t.After(now)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
	}
	return respondOK(r, map[string]any{
		"user_id":   strconv.FormatUint(userID, 10),
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

type walletRefundPartItem struct {
	RefundNo      string     `json:"refund_no"`
	RefundCents   int64      `json:"refund_cents"`
	Status        string     `json:"status"`
	FailureReason *string    `json:"failure_reason"`
	CompletedAt   *time.Time `json:"completed_at"`
}

type walletRefundReviewItem struct {
	Approved bool   `json:"approved"`
	Comment  string `json:"comment"`
	ActorID  uint64 `json:"actor_id"`
}

type walletRefundListItem struct {
	RequestID     string                  `json:"request_id"`
	AmountCents   int64                   `json:"amount_cents"`
	RefundedCents int64                   `json:"refunded_cents"`
	Status        string                  `json:"status"`
	Reason        *string                 `json:"reason"`
	CreatedAt     time.Time               `json:"created_at"`
	RefundOrders  []walletRefundPartItem  `json:"refund_orders"`
	Review        *walletRefundReviewItem `json:"review,omitempty"`
}

func (s *Service) handleWalletRefunds(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	page, err := paging.Read(r.Request.URL.RawQuery, 20)
	if err != nil {
		return respondBadRequest(r, err.Error())
	}
	var total int64
	if err := s.db.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM wallet_refund_request WHERE user_id = ?", userID).Scan(&total); err != nil {
		slog.Warn("读取用户钱包退款计数失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
	}
	rows, err := s.db.QueryContext(
		r.Context(),
		`SELECT r.request_id, r.amount_cents, r.reason, r.created_at, v.approved, v.comment, v.actor_id, f.freeze_id
		 FROM wallet_refund_request r
		 LEFT JOIN wallet_risk_freeze_link f ON f.request_id = r.request_id
		 LEFT JOIN wallet_risk_review v ON v.request_id = r.request_id
		 WHERE r.user_id = ? ORDER BY r.created_at DESC, r.request_id LIMIT ? OFFSET ?`,
		userID, page.Size, page.Offset(),
	)
	if err != nil {
		slog.Warn("读取用户钱包退款列表失败", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
	}
	defer func() { _ = rows.Close() }()

	type rowWithFreeze struct {
		item   walletRefundListItem
		frozen bool
	}
	list := make([]rowWithFreeze, 0)
	var reqIDs []string
	for rows.Next() {
		var it walletRefundListItem
		var reason, revComment sql.NullString
		var revApproved sql.NullBool
		var revActor, freezeID sql.NullInt64
		var createdAt time.Time
		if err := rows.Scan(
			&it.RequestID, &it.AmountCents, &reason, &createdAt,
			&revApproved, &revComment, &revActor, &freezeID,
		); err != nil {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
		}
		it.CreatedAt = createdAt.UTC()
		it.Status = "pending"
		it.RefundOrders = []walletRefundPartItem{}
		if reason.Valid {
			v := reason.String
			it.Reason = &v
		}
		if revApproved.Valid {
			it.Review = &walletRefundReviewItem{
				Approved: revApproved.Bool,
				Comment:  revComment.String,
				ActorID:  uint64(revActor.Int64),
			}
		}
		reqIDs = append(reqIDs, it.RequestID)
		list = append(list, rowWithFreeze{item: it, frozen: freezeID.Valid})
	}
	if err := rows.Err(); err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
	}

	partsMap := make(map[string][]walletRefundPartItem)
	if len(reqIDs) > 0 {
		ph := make([]string, len(reqIDs))
		args := make([]any, 0, len(reqIDs)+1)
		args = append(args, userID)
		for i, id := range reqIDs {
			ph[i] = "?"
			args = append(args, id)
		}
		pRows, err := s.db.QueryContext(
			r.Context(),
			`SELECT p.request_id, r.refund_no, r.refund_cents, CAST(r.status AS CHAR) AS status, r.failure_reason, r.completed_at
			 FROM wallet_refund_part p JOIN refund_record r ON r.id = p.refund_record_id
			 WHERE r.user_id = ? AND p.request_id IN (`+strings.Join(ph, ",")+") ORDER BY r.id",
			args...,
		)
		if err != nil {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
		}
		defer func() { _ = pRows.Close() }()
		for pRows.Next() {
			var reqID string
			var pt walletRefundPartItem
			var failReason sql.NullString
			var compAt sql.NullTime
			if err := pRows.Scan(&reqID, &pt.RefundNo, &pt.RefundCents, &pt.Status, &failReason, &compAt); err != nil {
				return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
			}
			if failReason.Valid {
				v := failReason.String
				pt.FailureReason = &v
			}
			if compAt.Valid {
				t := compAt.Time.UTC()
				pt.CompletedAt = &t
			}
			partsMap[reqID] = append(partsMap[reqID], pt)
		}
		if err := pRows.Err(); err != nil {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
		}
	}

	out := make([]walletRefundListItem, len(list))
	for i := range list {
		it := list[i].item
		if parts, ok := partsMap[it.RequestID]; ok {
			it.RefundOrders = parts
		}
		st := "pending"
		for _, pt := range it.RefundOrders {
			switch pt.Status {
			case "success":
				it.RefundedCents += pt.RefundCents
			case "failed", "needs_review":
				st = "needs_review"
			case "processing":
				if st != "needs_review" {
					st = "processing"
				}
			}
		}
		switch {
		case list[i].frozen && it.Review == nil:
			st = "manual_review"
		case it.Review != nil && !it.Review.Approved:
			st = "rejected"
		case it.RefundedCents == it.AmountCents:
			st = "success"
		}
		it.Status = st
		out[i] = it
	}

	return respondOK(r, map[string]any{
		"user_id":   strconv.FormatUint(userID, 10),
		"items":     out,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleWalletRefundApply(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	in, ok := decodeJSON[wallet.RefundRequest](r, 16<<10)
	if !ok {
		return respondBadRequest(r, "请求体无效")
	}
	type fieldErr struct {
		Field string `json:"field"`
		Rule  string `json:"rule"`
	}
	var fields []fieldErr
	if len(in.RequestID) > 36 {
		fields = append(fields, fieldErr{Field: "request_id", Rule: "uuid"})
	} else if _, err := uuid.Parse(in.RequestID); err != nil {
		fields = append(fields, fieldErr{Field: "request_id", Rule: "uuid"})
	}
	if in.AmountCents < 1 || in.AmountCents > 5_000_000 {
		fields = append(fields, fieldErr{Field: "amount_cents", Rule: "1..5000000"})
	}
	if utf8.RuneCountInString(in.Reason) > 255 {
		fields = append(fields, fieldErr{Field: "reason", Rule: "max_255_runes"})
	}
	if len(fields) > 0 {
		return respondWithData(r, http.StatusBadRequest, 1005, "退款参数不合法", fields)
	}

	reply, err := wallet.RequestRefund(r.Context(), s.db, userID, in)
	if err != nil {
		switch {
		case errors.Is(err, wallet.ErrRefundInsufficient):
			return respondWithCode(r, http.StatusConflict, 2009, "可用余额不足")
		case errors.Is(err, wallet.ErrRefundConflict):
			return respondWithCode(r, http.StatusConflict, 2009, "申请冲突或原充值可退额度不足")
		case errors.Is(err, wallet.ErrRefundFrozen):
			return respondWithCode(r, http.StatusConflict, 2009, "钱包已冻结，请等待审核")
		case errors.Is(err, sql.ErrNoRows):
			return respondWithCode(r, http.StatusNotFound, 1004, "记录不存在")
		default:
			slog.Warn("保存钱包退款申请失败", "error", err)
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
		}
	}
	return respondOK(r, reply)
}

func respondWithData(r *web.Request, status, code int, message string, data any) *web.Response {
	raw, _ := json.Marshal(data)
	_ = raw
	return respondWithCodeAndData(r, status, code, message, data)
}
