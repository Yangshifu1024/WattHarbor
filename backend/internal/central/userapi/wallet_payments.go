package userapi

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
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
	"wattharbor/internal/platform/httpx"
)

// ==================== 扫码预支付与优惠券报价 ====================

func (s *Service) handleScanStart(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	if s.paymentProvider == nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "payment provider unavailable")
	}
	in, ok := decodeStrictJSON[payment.CheckoutRequest](r, 16<<10)
	if !ok || len(in.ClientRequestID) > 36 || !device.CodeValid(in.PortID) {
		return httpx.Invalid(r, "invalid payment request")
	}
	if _, err := uuid.Parse(in.ClientRequestID); err != nil {
		return httpx.Invalid(r, "invalid payment request")
	}
	if in.OfferID == 0 {
		return httpx.Invalid(r, "请选择后台发布的充电方案")
	}
	reply, err := payment.StartCheckout(r.Context(), s.db, s.gateway, s.paymentProvider, userID, in)
	if err != nil {
		return respondCheckoutErr(r, err)
	}
	return httpx.OK(r, reply)
}

func (s *Service) handleScanCouponQuote(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	in, ok := decodeStrictJSON[payment.CheckoutRequest](r, 16<<10)
	if !ok || !device.CodeValid(in.PortID) {
		return httpx.Invalid(r, "invalid coupon quote")
	}
	if in.ClientRequestID != "" {
		if len(in.ClientRequestID) > 36 {
			return httpx.Invalid(r, "invalid coupon quote")
		}
		if _, err := uuid.Parse(in.ClientRequestID); err != nil {
			return httpx.Invalid(r, "invalid coupon quote")
		}
	}
	if in.OfferID == 0 {
		return httpx.Invalid(r, "请选择后台发布的充电方案")
	}
	reply, err := payment.QuoteCheckout(r.Context(), s.db, s.gateway, userID, in)
	if err != nil {
		return respondCheckoutErr(r, err)
	}
	return httpx.OK(r, reply)
}

func respondCheckoutErr(r *web.Request, err error) *web.Response {
	var holdErr *payment.HoldErr
	if errors.As(err, &holdErr) {
		return httpx.Error(r, http.StatusConflict, 2001, holdErr.Reason)
	}
	switch {
	case errors.Is(err, pricing.ErrCheckoutNotFound):
		return httpx.Error(r, http.StatusNotFound, 1004, "port not found")
	case errors.Is(err, pricing.ErrCheckoutGateway):
		slog.Warn("扫码下单读取设备失败", "error", err)
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "gateway unavailable")
	case errors.Is(err, pricing.ErrCheckoutPaused):
		return httpx.Error(r, http.StatusConflict, 2001, "设备已暂停服务，请选择其他设备")
	case errors.Is(err, pricing.ErrCheckoutPort):
		return httpx.Error(r, http.StatusConflict, 2001, "port unavailable")
	case errors.Is(err, pricing.ErrCheckoutPricing):
		return httpx.Error(r, http.StatusConflict, 2004, "pricing unavailable")
	case errors.Is(err, pricing.ErrCheckoutOffer):
		return httpx.Error(r, http.StatusConflict, 2004, "充电方案已下架")
	case errors.Is(err, pricing.ErrCheckoutEstimate):
		return httpx.Invalid(r, "invalid charging estimate")
	case errors.Is(err, payment.ErrPrepayDisabled), payment.IsPrepayChannelError(err):
		slog.Warn("充电预支付暂不可用", "error", err)
		return httpx.Error(r, http.StatusServiceUnavailable, 3001, "payment prepay unavailable")
	case errors.Is(err, payment.ErrConflict):
		return httpx.Error(r, http.StatusConflict, 2001, "payment intent unavailable")
	default:
		slog.Warn("保存扫码支付申请失败", "error", err)
		return httpx.Error(r, http.StatusServiceUnavailable, 5001, "payment storage unavailable")
	}
}

// ==================== 钱包充值、模拟支付与微信回调 ====================

func (s *Service) handleWalletRechargeCreate(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	in, ok := httpx.DecodeJSON[payment.RechargeRequest](r, 16<<10)
	if !ok {
		return httpx.Invalid(r, "请求体无效")
	}
	type fieldErrReply struct {
		Field string `json:"field"`
		Rule  string `json:"rule"`
	}
	var fields []fieldErrReply
	if len(in.RequestID) > 36 {
		fields = append(fields, fieldErrReply{Field: "request_id", Rule: "uuid"})
	} else if _, err := uuid.Parse(in.RequestID); err != nil {
		fields = append(fields, fieldErrReply{Field: "request_id", Rule: "uuid"})
	}
	if in.AmountCents < 100 || in.AmountCents > 5_000_000 {
		fields = append(fields, fieldErrReply{Field: "amount_cents", Rule: "100..5000000"})
	}
	if len(fields) > 0 {
		return respondWithData(r, http.StatusBadRequest, 1005, "充值参数不合法", fields)
	}

	reply, err := payment.CreateRecharge(r.Context(), s.db, s.paymentProvider, userID, in)
	if err != nil {
		if errors.Is(err, payment.ErrConflict) {
			return httpx.Error(r, http.StatusConflict, 2009, "请求号冲突或钱包已冻结")
		}
		if errors.Is(err, sql.ErrNoRows) {
			return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在")
		}
		if errors.Is(err, payment.ErrPrepayDisabled) {
			return httpx.Error(r, http.StatusServiceUnavailable, 5003, "支付渠道未配置")
		}
		if payment.IsPrepayChannelError(err) {
			slog.Warn("充值预支付暂不可用", "error", err)
			return httpx.Error(r, http.StatusServiceUnavailable, 5003, "支付渠道暂不可用，请重试同一充值单")
		}
		slog.Warn("保存充值申请失败", "error", err)
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
	}
	return httpx.OK(r, reply)
}

type simConfirmRequest struct {
	MerchantOrderNo string `json:"merchant_order_no"`
}

func (s *Service) handleDevelopmentPaymentConfirm(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	in, ok := httpx.DecodeJSON[simConfirmRequest](r, 16<<10)
	if !ok || len(in.MerchantOrderNo) < 1 || len(in.MerchantOrderNo) > 64 {
		return httpx.Error(r, http.StatusBadRequest, 1005, "invalid payment request")
	}
	pay, err := payment.FindUserWechatPayment(r.Context(), s.db, userID, in.MerchantOrderNo)
	if errors.Is(err, sql.ErrNoRows) {
		return httpx.Error(r, http.StatusNotFound, 1004, "payment not found")
	}
	if err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5001, "payment unavailable")
	}

	providerName, err := payment.PrepayProviderName(r.Context(), s.db, pay.ID)
	if err != nil || !providerName.Valid || providerName.String != "simulation" {
		return httpx.Error(r, http.StatusConflict, 3001, "payment is not a simulated checkout")
	}
	if s.appID == "" || len(pay.OpenID) == 0 {
		return httpx.Error(r, http.StatusServiceUnavailable, 5001, "simulation persistence unavailable")
	}

	reply, err := payment.ApplyVerifiedPayment(r.Context(), s.db, paychannel.VerifiedPayment{
		Provider:    "simulation",
		Merchant:    "local-simulation",
		App:         s.appID,
		OrderNo:     in.MerchantOrderNo,
		Transaction: "SIMH5" + in.MerchantOrderNo,
		OpenID:      string(pay.OpenID),
		Cents:       pay.TotalCents,
		At:          pay.CreatedAt.UTC(),
	})
	if err != nil {
		if errors.Is(err, payment.ErrConflict) {
			return httpx.Error(r, http.StatusConflict, 3001, "simulation payment conflict")
		}
		slog.Warn("模拟支付到账失败", "error", err)
		return httpx.Error(r, http.StatusServiceUnavailable, 5001, "simulation persistence unavailable")
	}
	return httpx.OK(r, reply)
}

func (s *Service) handleWechatCallback(r *web.Request) *web.Response {
	if s.paymentProvider == nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "payment callback unavailable")
	}
	raw, err := httpx.ReadBoundedBody(r, 1<<20)
	if err != nil {
		return httpx.Error(r, http.StatusBadRequest, 3001, "invalid payment notification")
	}
	verified, err := s.paymentProvider.VerifyPayment(r.Context(), r.Request.Header, raw)
	if err != nil {
		return httpx.Error(r, http.StatusBadRequest, 3001, "invalid payment notification")
	}
	if _, err := payment.ApplyVerifiedPayment(r.Context(), s.db, verified); err != nil {
		if errors.Is(err, payment.ErrConflict) {
			return httpx.Error(r, http.StatusConflict, 3001, "payment does not match intent")
		}
		slog.Warn("支付通知到账失败", "error", err)
		return httpx.Error(r, http.StatusServiceUnavailable, 5001, "payment persistence unavailable")
	}
	return &web.Response{Status: http.StatusNoContent}
}

// ==================== 用户钱包只读视图与退款申请 ====================

func (s *Service) handleWalletBalance(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	bal, err := wallet.GetUserBalance(r.Context(), s.db, userID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		slog.Warn("读取用户钱包失败", "error", err)
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "钱包暂时无法读取")
	}
	avail := max(bal.BalanceCents-bal.FrozenCents, 0)
	return httpx.OK(r, map[string]any{
		"balance_cents":   bal.BalanceCents,
		"frozen_cents":    bal.FrozenCents,
		"available_cents": avail,
		"status":          bal.Status,
	})
}

func (s *Service) handleWalletTransactions(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.Read(raw, 20)
	if err != nil {
		return httpx.Invalid(r, err.Error())
	}
	dirRaw, _ := paging.QueryFirst(raw, "direction")
	dir := strings.TrimSpace(dirRaw)
	if dir != "" && dir != "in" && dir != "out" {
		return httpx.Invalid(r, "收支方向无效")
	}
	total, err := wallet.CountUserTxns(r.Context(), s.db, userID, dir)
	if err != nil {
		slog.Warn("读取用户钱包流水计数失败", "error", err)
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "资金流水暂时无法读取")
	}
	items, err := wallet.ListUserTxns(r.Context(), s.db, userID, dir, page)
	if err != nil {
		slog.Warn("读取用户钱包流水失败", "error", err)
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "资金流水暂时无法读取")
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleWalletRecharges(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	page, err := paging.Read(r.Request.URL.RawQuery, 20)
	if err != nil {
		return httpx.Invalid(r, err.Error())
	}
	total, err := payment.CountUserRecharges(r.Context(), s.db, userID)
	if err != nil {
		slog.Warn("读取用户钱包充值计数失败", "error", err)
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
	}
	items, err := payment.ListUserRecharges(r.Context(), s.db, userID, page)
	if err != nil {
		slog.Warn("读取用户钱包充值列表失败", "error", err)
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
	}
	return httpx.OK(r, map[string]any{
		"user_id":   strconv.FormatUint(userID, 10),
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleWalletRefunds(r *web.Request) *web.Response {
	userID, authErr := s.authenticate(r)
	if authErr != customer.AuthErrNone {
		return respondAuthenticatedFailure(r, authErr)
	}
	page, err := paging.Read(r.Request.URL.RawQuery, 20)
	if err != nil {
		return httpx.Invalid(r, err.Error())
	}
	total, err := wallet.CountUserRefunds(r.Context(), s.db, userID)
	if err != nil {
		slog.Warn("读取用户钱包退款计数失败", "error", err)
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
	}
	out, err := wallet.ListUserRefunds(r.Context(), s.db, userID, page)
	if err != nil {
		slog.Warn("读取用户钱包退款列表失败", "error", err)
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
	}
	return httpx.OK(r, map[string]any{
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
	in, ok := httpx.DecodeJSON[wallet.RefundRequest](r, 16<<10)
	if !ok {
		return httpx.Invalid(r, "请求体无效")
	}
	type fieldErrReply struct {
		Field string `json:"field"`
		Rule  string `json:"rule"`
	}
	var fields []fieldErrReply
	if len(in.RequestID) > 36 {
		fields = append(fields, fieldErrReply{Field: "request_id", Rule: "uuid"})
	} else if _, err := uuid.Parse(in.RequestID); err != nil {
		fields = append(fields, fieldErrReply{Field: "request_id", Rule: "uuid"})
	}
	if in.AmountCents < 1 || in.AmountCents > 5_000_000 {
		fields = append(fields, fieldErrReply{Field: "amount_cents", Rule: "1..5000000"})
	}
	if utf8.RuneCountInString(in.Reason) > 255 {
		fields = append(fields, fieldErrReply{Field: "reason", Rule: "max_255_runes"})
	}
	if len(fields) > 0 {
		return respondWithData(r, http.StatusBadRequest, 1005, "退款参数不合法", fields)
	}

	reply, err := wallet.RequestRefund(r.Context(), s.db, userID, in)
	if err != nil {
		switch {
		case errors.Is(err, wallet.ErrRefundInsufficient):
			return httpx.Error(r, http.StatusConflict, 2009, "可用余额不足")
		case errors.Is(err, wallet.ErrRefundConflict):
			return httpx.Error(r, http.StatusConflict, 2009, "申请冲突或原充值可退额度不足")
		case errors.Is(err, wallet.ErrRefundFrozen):
			return httpx.Error(r, http.StatusConflict, 2009, "钱包已冻结，请等待审核")
		case errors.Is(err, sql.ErrNoRows):
			return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在")
		default:
			slog.Warn("保存钱包退款申请失败", "error", err)
			return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试")
		}
	}
	return httpx.OK(r, reply)
}

func respondWithData(r *web.Request, status, code int, message string, data any) *web.Response {
	raw, _ := json.Marshal(data)
	_ = raw
	return respondWithCodeAndData(r, status, code, message, data)
}
