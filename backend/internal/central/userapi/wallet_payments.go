package userapi

import (
	"cmp"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"

	"wattharbor/internal/domain/device"
	"wattharbor/internal/domain/payment"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/domain/wallet"
	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/httpx"
)

type fieldErrReply struct {
	Field string `json:"field"`
	Rule  string `json:"rule"`
}

func appendUUIDFieldError(fields []fieldErrReply, field, raw string) []fieldErrReply {
	if len(raw) > 36 {
		return append(fields, fieldErrReply{Field: field, Rule: "uuid"})
	}
	if _, err := uuid.Parse(raw); err != nil {
		return append(fields, fieldErrReply{Field: field, Rule: "uuid"})
	}
	return fields
}

// ==================== 扫码预支付与优惠券报价 ====================

func (s *Service) handleScanStart(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	in, err := httpx.ValidateStrict[payment.CheckoutRequest](r, 16<<10, false)
	if err != nil {
		return web.Fail(err)
	}
	payMethod, ok := payment.NormalizePayMethod(in.PayMethod)
	if !ok {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "支付方式无效"))
	}
	if payMethod == payment.PayMethodWechat && s.paymentProvider == nil {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "payment provider unavailable"))
	}
	if len(in.ClientRequestID) > 36 || !device.CodeValid(in.PortID) {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "invalid payment request"))
	}
	if _, err := uuid.Parse(in.ClientRequestID); err != nil {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "invalid payment request"))
	}
	if in.OfferID == 0 {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "请选择后台发布的充电方案"))
	}
	in.PayMethod = payMethod
	reply, err := payment.StartCheckout(r.Context(), s.db, s.gateway, s.paymentProvider, userID, in)
	if err != nil {
		return web.Fail(mapCheckoutErr(err))
	}
	return httpx.OK(r, reply)
}

func (s *Service) handleScanCouponQuote(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	in, err := httpx.ValidateStrict[payment.CheckoutRequest](r, 16<<10, false)
	if err != nil {
		return web.Fail(err)
	}
	if _, ok := payment.NormalizePayMethod(in.PayMethod); !ok {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "支付方式无效"))
	}
	if !device.CodeValid(in.PortID) {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "invalid coupon quote"))
	}
	if in.ClientRequestID != "" {
		if len(in.ClientRequestID) > 36 {
			return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "invalid coupon quote"))
		}
		if _, err := uuid.Parse(in.ClientRequestID); err != nil {
			return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "invalid coupon quote"))
		}
	}
	if in.OfferID == 0 {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "请选择后台发布的充电方案"))
	}
	reply, err := payment.QuoteCheckout(r.Context(), s.db, s.gateway, userID, in)
	if err != nil {
		return web.Fail(mapCheckoutErr(err))
	}
	return httpx.OK(r, reply)
}

func mapCheckoutErr(err error) error {
	var holdErr *payment.HoldErr
	if errors.As(err, &holdErr) {
		return httpx.NewError(http.StatusConflict, 2001, holdErr.Reason)
	}
	var changedErr *payment.QuoteChangedError
	if errors.As(err, &changedErr) {
		return httpx.NewErrorWithData(http.StatusConflict, 2012, changedErr.Error(), changedErr.Quote)
	}
	switch {
	case errors.Is(err, pricing.ErrCheckoutNotFound):
		return httpx.NewError(http.StatusNotFound, 1004, "port not found")
	case errors.Is(err, pricing.ErrCheckoutGateway):
		slog.Warn("扫码下单读取设备失败", "error", err)
		return httpx.NewError(http.StatusServiceUnavailable, 5003, "gateway unavailable")
	case errors.Is(err, pricing.ErrCheckoutPaused):
		return httpx.NewError(http.StatusConflict, 2001, "设备已暂停服务，请选择其他设备")
	case errors.Is(err, pricing.ErrCheckoutPort):
		return httpx.NewError(http.StatusConflict, 2001, "port unavailable")
	case errors.Is(err, pricing.ErrCheckoutPricing):
		return httpx.NewError(http.StatusConflict, 2004, "pricing unavailable")
	case errors.Is(err, pricing.ErrCheckoutOffer):
		return httpx.NewError(http.StatusConflict, 2004, "充电方案已下架")
	case errors.Is(err, pricing.ErrCheckoutEstimate):
		return httpx.NewError(http.StatusBadRequest, 1005, "invalid charging estimate")
	case errors.Is(err, payment.ErrPrepayDisabled), payment.IsPrepayChannelError(err):
		slog.Warn("充电预支付暂不可用", "error", err)
		return httpx.NewError(http.StatusServiceUnavailable, 3001, "payment prepay unavailable")
	case errors.Is(err, payment.ErrInsufficientBalance):
		return httpx.NewError(http.StatusConflict, 2009, "钱包可用余额不足，请先充值或改用在线支付")
	case errors.Is(err, payment.ErrWalletFrozen):
		return httpx.NewError(http.StatusConflict, 2009, "钱包已冻结，暂不可使用余额支付")
	case errors.Is(err, payment.ErrOrderNumber):
		return httpx.NewError(http.StatusConflict, 2001, "订单号冲突，请稍后重试")
	case errors.Is(err, payment.ErrConflict):
		return httpx.NewError(http.StatusConflict, 2001, "payment intent unavailable")
	default:
		slog.Warn("保存扫码支付申请失败", "error", err)
		return httpx.NewError(http.StatusServiceUnavailable, 5001, "payment storage unavailable")
	}
}

// ==================== 钱包充值、模拟支付与微信回调 ====================

func (s *Service) handleWalletRechargeCreate(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	in, err := httpx.Validate[payment.RechargeRequest](r, 16<<10)
	if err != nil {
		return web.Fail(err)
	}
	var fields []fieldErrReply
	fields = appendUUIDFieldError(fields, "request_id", in.RequestID)
	if in.AmountCents < 100 || in.AmountCents > 5_000_000 {
		fields = append(fields, fieldErrReply{Field: "amount_cents", Rule: "100..5000000"})
	}
	if len(fields) > 0 {
		// 保持字段错误列表写入 Envelope.Data 而非 Envelope.Errors 的历史契约。
		return web.Fail(httpx.NewErrorWithData(http.StatusBadRequest, 1005, "充值参数不合法", fields))
	}

	reply, err := payment.CreateRecharge(r.Context(), s.db, s.paymentProvider, userID, in)
	if err != nil {
		if errors.Is(err, payment.ErrConflict) {
			return web.Fail(httpx.NewError(http.StatusConflict, 2009, "请求号冲突或钱包已冻结"))
		}
		if errors.Is(err, sql.ErrNoRows) {
			return web.Fail(httpx.NewError(http.StatusNotFound, 1004, "记录不存在"))
		}
		if errors.Is(err, payment.ErrPrepayDisabled) {
			return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "支付渠道未配置"))
		}
		if payment.IsPrepayChannelError(err) {
			slog.Warn("充值预支付暂不可用", "error", err)
			return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "支付渠道暂不可用，请重试同一充值单"))
		}
		slog.Warn("保存充值申请失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试"))
	}
	return httpx.OK(r, reply)
}

type simConfirmRequest struct {
	MerchantOrderNo string `json:"merchant_order_no"`
}

// Rules 声明模拟支付确认中的商户单号必填与长度约束。
func (req *simConfirmRequest) Rules() validation.Rules {
	return validation.For(req,
		rule.Field(&req.MerchantOrderNo,
			rule.Message(rule.Required, "invalid payment request"),
			rule.Message(rule.Max(64), "invalid payment request"),
		),
	)
}

func (s *Service) handleDevelopmentPaymentConfirm(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	in, err := httpx.Validate[simConfirmRequest](r, 16<<10)
	if err != nil {
		return web.Fail(err)
	}
	pay, err := payment.FindUserWechatPayment(r.Context(), s.db, userID, in.MerchantOrderNo)
	if errors.Is(err, sql.ErrNoRows) {
		return web.Fail(httpx.NewError(http.StatusNotFound, 1004, "payment not found"))
	}
	if err != nil {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5001, "payment unavailable"))
	}

	providerName, err := payment.PrepayProviderName(r.Context(), s.db, pay.ID)
	if err != nil || !providerName.Valid || providerName.String != "simulation" {
		return web.Fail(httpx.NewError(http.StatusConflict, 3001, "payment is not a simulated checkout"))
	}
	if len(pay.OpenID) == 0 {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5001, "simulation persistence unavailable"))
	}
	simAppID := cmp.Or(strings.TrimSpace(s.appID), "local-simulation")

	reply, err := payment.ApplyVerifiedPayment(r.Context(), s.db, paychannel.VerifiedPayment{
		Provider:    "simulation",
		Merchant:    "local-simulation",
		App:         simAppID,
		OrderNo:     in.MerchantOrderNo,
		Transaction: "SIMH5" + in.MerchantOrderNo,
		OpenID:      string(pay.OpenID),
		Cents:       pay.TotalCents,
		At:          pay.CreatedAt.UTC(),
	})
	if err != nil {
		if errors.Is(err, payment.ErrConflict) {
			return web.Fail(httpx.NewError(http.StatusConflict, 3001, "simulation payment conflict"))
		}
		slog.Warn("模拟支付到账失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5001, "simulation persistence unavailable"))
	}
	return httpx.OK(r, reply)
}

func (s *Service) handleWechatCallback(r *web.Request) *web.Response {
	if s.paymentProvider == nil {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "payment callback unavailable"))
	}
	raw, err := httpx.ReadBoundedBody(r, 1<<20)
	if err != nil {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 3001, "invalid payment notification"))
	}
	verified, err := s.paymentProvider.VerifyPayment(r.Context(), r.Request.Header, raw)
	if err != nil {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 3001, "invalid payment notification"))
	}
	if _, err := payment.ApplyVerifiedPayment(r.Context(), s.db, verified); err != nil {
		//nolint:errorlint // 回滚失败时返回聚合错误，对这类未知结果必须保留重试。
		if mismatch, ok := err.(*payment.NotificationMismatchError); ok {
			if auditErr := payment.AuditNotificationMismatch(r.Context(), s.db, verified, mismatch); auditErr != nil {
				slog.Warn("支付通知拒绝审计写入失败", "notify_id", verified.NotifyID, "order_no", verified.OrderNo, "category", mismatch.Category())
				return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5001, "payment persistence unavailable"))
			}
			slog.Warn("支付通知与意向不一致，已接收且不入账",
				"notify_id", verified.NotifyID,
				"order_no", verified.OrderNo,
				"category", mismatch.Category(),
			)
			return &web.Response{Status: http.StatusNoContent}
		}
		slog.Warn("支付通知到账失败，等待重试", "notify_id", verified.NotifyID, "order_no", verified.OrderNo)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5001, "payment persistence unavailable"))
	}
	return &web.Response{Status: http.StatusNoContent}
}

// ==================== 用户钱包只读视图与退款申请 ====================

func (s *Service) handleWalletBalance(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	bal, err := wallet.GetUserBalance(r.Context(), s.db, userID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		slog.Warn("读取用户钱包失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "钱包暂时无法读取"))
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
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.Read(raw, 20)
	if err != nil {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, err.Error()))
	}
	dirRaw, _ := paging.QueryFirst(raw, "direction")
	dir := strings.TrimSpace(dirRaw)
	if dir != "" && dir != "in" && dir != "out" {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, "收支方向无效"))
	}
	total, err := wallet.CountUserTxns(r.Context(), s.db, userID, dir)
	if err != nil {
		slog.Warn("读取用户钱包流水计数失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "资金流水暂时无法读取"))
	}
	items, err := wallet.ListUserTxns(r.Context(), s.db, userID, dir, page)
	if err != nil {
		slog.Warn("读取用户钱包流水失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "资金流水暂时无法读取"))
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleWalletRecharges(r *web.Request) *web.Response {
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	page, err := paging.Read(r.Request.URL.RawQuery, 20)
	if err != nil {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, err.Error()))
	}
	total, err := payment.CountUserRecharges(r.Context(), s.db, userID)
	if err != nil {
		slog.Warn("读取用户钱包充值计数失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试"))
	}
	items, err := payment.ListUserRecharges(r.Context(), s.db, userID, page)
	if err != nil {
		slog.Warn("读取用户钱包充值列表失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试"))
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
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	page, err := paging.Read(r.Request.URL.RawQuery, 20)
	if err != nil {
		return web.Fail(httpx.NewError(http.StatusBadRequest, 1005, err.Error()))
	}
	total, err := wallet.CountUserRefunds(r.Context(), s.db, userID)
	if err != nil {
		slog.Warn("读取用户钱包退款计数失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试"))
	}
	out, err := wallet.ListUserRefunds(r.Context(), s.db, userID, page)
	if err != nil {
		slog.Warn("读取用户钱包退款列表失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试"))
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
	userID, err := s.currentUserID(r)
	if err != nil {
		return web.Fail(err)
	}
	in, err := httpx.Validate[wallet.RefundRequest](r, 16<<10)
	if err != nil {
		return web.Fail(err)
	}
	var fields []fieldErrReply
	fields = appendUUIDFieldError(fields, "request_id", in.RequestID)
	if in.AmountCents < 1 || in.AmountCents > 5_000_000 {
		fields = append(fields, fieldErrReply{Field: "amount_cents", Rule: "1..5000000"})
	}
	if utf8.RuneCountInString(in.Reason) > 255 {
		fields = append(fields, fieldErrReply{Field: "reason", Rule: "max_255_runes"})
	}
	if len(fields) > 0 {
		// 保持字段错误列表写入 Envelope.Data 而非 Envelope.Errors 的历史契约。
		return web.Fail(httpx.NewErrorWithData(http.StatusBadRequest, 1005, "退款参数不合法", fields))
	}

	reply, err := wallet.RequestRefund(r.Context(), s.db, userID, in)
	if err != nil {
		switch {
		case errors.Is(err, wallet.ErrRefundInsufficient):
			return web.Fail(httpx.NewError(http.StatusConflict, 2009, "可用余额不足"))
		case errors.Is(err, wallet.ErrRefundConflict):
			return web.Fail(httpx.NewError(http.StatusConflict, 2009, "申请冲突或原充值可退额度不足"))
		case errors.Is(err, wallet.ErrRefundFrozen):
			return web.Fail(httpx.NewError(http.StatusConflict, 2009, "钱包已冻结，请等待审核"))
		case errors.Is(err, sql.ErrNoRows):
			return web.Fail(httpx.NewError(http.StatusNotFound, 1004, "记录不存在"))
		default:
			slog.Warn("保存钱包退款申请失败", "error", err)
			return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "数据暂时无法保存，请稍后重试"))
		}
	}
	return httpx.OK(r, reply)
}
