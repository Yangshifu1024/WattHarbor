package adminapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.laravel.com/db"
	"go.laravel.com/web"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/domain/invoice"
	"wattharbor/internal/domain/payment"
	"wattharbor/internal/domain/refund"
	"wattharbor/internal/domain/wallet"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/kit/weburl"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
)

// ==================== 后台支付单查询 ====================

func (s *Service) handlePaymentOrdersList(r *web.Request) *web.Response {
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return failInvalid(err.Error())
	}
	q := func(k string) string {
		v, _ := paging.QueryFirst(raw, k)
		return v
	}
	if utf8.RuneCountInString(strings.TrimSpace(q("keyword"))) > 128 || q("status") != "" {
		return failInvalid("关键词过长或状态无效")
	}
	orderNo := q("order_no")
	bizType := q("biz_type")
	payMethod := q("pay_method")
	payStatus := q("payment_status")
	if utf8.RuneCountInString(orderNo) > 64 ||
		(bizType != "" && bizType != "charge" && bizType != "wallet_recharge") ||
		(payMethod != "" && payMethod != "wechat" && payMethod != "balance") ||
		(payStatus != "" && payStatus != "pending" && payStatus != "paid" && payStatus != "refunded" && payStatus != "partial_refunded") {
		return failInvalid("支付单号、用途、支付方式或支付状态无效")
	}
	from, err1 := dbtime.ParseOptionalRFC3339(q("created_from"))
	to, err2 := dbtime.ParseOptionalRFC3339(q("created_to"))
	if err1 != nil || err2 != nil {
		return failInvalid("时间格式须为 ISO 8601，且在有效日期范围内")
	}
	for _, dt := range []interface{ Year() int }{from, to} {
		if dt == nil {
			continue
		}
		if (dt == from && from != nil && (from.Year() < 1000 || from.Year() > 9999)) ||
			(dt == to && to != nil && (to.Year() < 1000 || to.Year() > 9999)) {
			return failInvalid("时间格式须为 ISO 8601，且在有效日期范围内")
		}
	}
	if from != nil && to != nil && from.After(*to) {
		return failInvalid("开始时间不能晚于结束时间")
	}

	ds, denied := s.currentDataScope(r)
	if denied != nil {
		return denied
	}
	items, total, err := payment.ViewList(r.Context(), s.db, page, payment.ViewFilter{
		DataScope:     ds,
		OrderNo:       orderNo,
		Keyword:       strings.TrimSpace(q("keyword")),
		BizType:       bizType,
		PayMethod:     payMethod,
		PaymentStatus: payStatus,
		From:          from,
		To:            to,
	})
	if err != nil {
		return web.Fail(storageUnavailableError())
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

// ==================== 后台退款队列与人工退款审核 ====================

type billingRefundReply struct {
	refund.AdminQueueReply
	CanApprove bool `json:"can_approve"`
	CanReject  bool `json:"can_reject"`
	CanRetry   bool `json:"can_retry"`
}

func (s *Service) handleBillingRefundsList(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return failInvalid(err.Error())
	}
	status, _ := paging.QueryFirst(raw, "status")
	kw, _ := paging.QueryFirst(raw, "keyword")
	if (status != "" && status != "pending" && status != "processing" && status != "success" && status != "failed" && status != "rejected") ||
		utf8.RuneCountInString(strings.TrimSpace(kw)) > 128 {
		return failInvalid("关键词过长或状态无效")
	}
	refundNo, _ := paging.QueryFirst(raw, "refund_no")
	if len(refundNo) > 64 {
		return failInvalid("退款单号过长")
	}
	ds, denied := s.currentDataScope(r)
	if denied != nil {
		return denied
	}
	var reviewerID uint64
	if profile.Role == string(rbac.CustomerFinance) && profile.Permits(string(rbac.PermOrderRefundReview)) {
		reviewerID = profile.ID
	}
	items, total, err := refund.ListAdmin(r.Context(), s.db, page, status, refundNo, strings.TrimSpace(kw), reviewerID, ds)
	if err != nil {
		return respondBillingRefundErr(r, err, false)
	}
	itemsReply := make([]billingRefundReply, 0, len(items))
	for _, item := range items {
		canRetry := profile.Permits(string(rbac.PermFinanceRefundRetry)) && item.ExecutionPolicy == "automatic" &&
			item.Status == "pending" && item.FailureReason != nil && *item.FailureReason != ""
		itemsReply = append(itemsReply, billingRefundReply{AdminQueueReply: item, CanApprove: item.CanReview, CanReject: item.CanReview, CanRetry: canRetry})
	}
	return httpx.OK(r, map[string]any{
		"items":     itemsReply,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleOrderRefundsList(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	orderID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}
	if !profile.Permits(string(rbac.PermOrderRead)) {
		return failAPI(http.StatusForbidden, 1003, "当前权限不足")
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondBillingRefundErr(r, err, false)
	}
	items, err := refund.ListForOrder(r.Context(), s.db, orderID, ds)
	if err != nil {
		return respondBillingRefundErr(r, err, false)
	}
	return httpx.OK(r, map[string]any{
		"order_id": orderID,
		"total":    len(items),
		"items":    items,
	})
}

func (s *Service) handleOrderRefundCreate(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	orderID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}
	input, err := httpx.ValidateStrict[refund.ManualRequest](r, r.Limits().Body, true)
	if err != nil {
		return web.Fail(err)
	}
	if !input.Valid() {
		return failInvalid("请填写有效请求编号、正整数退款分值和退款原因")
	}

	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return respondBillingRefundErr(r, err, true)
	}
	var created refund.ManualCreated
	err = db.Transaction(mysql.ReadCommitted(txCtx), func(txCtx context.Context) error {
		current, err := identity.LockManagementProfileCtx(txCtx, profile, rbac.PermOrderRefundCreate)
		if err != nil {
			return lockedProfileError(err)
		}
		ds, err := scope.LockCtx(txCtx, current.ID)
		if err != nil {
			return err
		}
		res, err := refund.CreateManualCtx(txCtx, current.ID, orderID, input, ds)
		if err != nil {
			return err
		}
		if res.NewRecordID != nil {
			if err := audit.AppendCtx(txCtx, audit.Actor{
				ID:       current.ID,
				Username: current.Username,
				ClientIP: s.clientIP(r),
			}, audit.Change{
				Module:    "refund",
				Action:    "request",
				TargetID:  *res.NewRecordID,
				RequestID: input.RequestID,
				Before:    nil,
				After:     input,
			}); err != nil {
				return err
			}
		}
		created = res
		return nil
	})
	if err != nil {
		return respondBillingRefundErr(r, err, true)
	}
	return httpx.OK(r, map[string]any{
		"created":    created.NewRecordID != nil,
		"refund_no":  created.Number,
		"request_id": input.RequestID,
	})
}

func (s *Service) handleBillingRefundApprove(r *web.Request) *web.Response {
	return s.handleBillingRefundAction(r, "approve")
}

func (s *Service) handleBillingRefundReject(r *web.Request) *web.Response {
	return s.handleBillingRefundAction(r, "reject")
}

func (s *Service) handleBillingRefundRetry(r *web.Request) *web.Response {
	return s.handleBillingRefundAction(r, "retry")
}

type refundRetryRequest struct {
	Reason string `json:"reason"`
}

func (s *Service) handleBillingRefundAction(r *web.Request, kind string) *web.Response {
	isReview := kind != "retry"
	perm := rbac.PermFinanceRefundRetry
	if isReview {
		perm = rbac.PermOrderRefundReview
	}
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	if isReview && profile.Role != string(rbac.CustomerFinance) {
		return failAPI(http.StatusForbidden, 1003, "须由拥有审核权限的客户财务人员执行")
	}
	refundNo := r.PathValue("number")
	if refundNo == "" || len(refundNo) > 64 {
		return web.Fail(notFoundError())
	}

	var revIn refund.ReviewRequest
	var retryIn refundRetryRequest
	if isReview {
		revIn, err = httpx.ValidateStrict[refund.ReviewRequest](r, r.Limits().Body, true)
		if err != nil {
			return web.Fail(err)
		}
		txt := revIn.Reason
		if kind == "approve" {
			txt = revIn.ApproveComment
		}
		if !refund.ValidReason(txt) {
			return failInvalid("请填写 1–255 字审核意见")
		}
	} else {
		retryIn, err = httpx.ValidateStrict[refundRetryRequest](r, r.Limits().Body, true)
		if err != nil {
			return web.Fail(err)
		}
		if !refund.ValidReason(retryIn.Reason) {
			return failInvalid("请填写重试原因")
		}
	}

	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return respondBillingRefundErr(r, err, false)
	}
	var reply any
	var reviewDenied bool
	err = db.Transaction(mysql.ReadCommitted(txCtx), func(txCtx context.Context) error {
		current, err := identity.LockManagementProfileCtx(txCtx, profile, perm)
		if err != nil {
			return lockedProfileError(err)
		}
		if isReview && current.Role != string(rbac.CustomerFinance) {
			return httpx.NewError(http.StatusForbidden, 1003, "须由拥有审核权限的客户财务人员执行")
		}

		ds, err := scope.LockCtx(txCtx, current.ID)
		if err != nil {
			return err
		}
		var (
			recordID uint64
			action   string
			before   any
			after    any
		)
		if isReview {
			review, err := refund.ReviewManualCtx(txCtx, refundNo, current.ID, kind == "approve", revIn, ds)
			recordID, action = review.ID, review.Status
			if errors.Is(err, refund.ErrReviewCreator) {
				// 提交拒绝审计后再应答冲突，退款状态在这一分支没有写入。
				reviewDenied = true
				action = "review_creator_conflict"
				after = map[string]string{"reason": "审核人与发起人相同"}
			} else if err != nil {
				return err
			} else {
				before = review.Previous
				after = revIn
				reply = map[string]any{"review_status": action}
			}
		} else {
			recordID, err = refund.RetryManualCtx(txCtx, refundNo, ds)
			if err != nil {
				return err
			}
			action = "retry"
			after = map[string]string{"reason": retryIn.Reason}
			reply = map[string]bool{"scheduled": true}
		}
		return audit.AppendCtx(txCtx, audit.Actor{
			ID:       current.ID,
			Username: current.Username,
			ClientIP: s.clientIP(r),
		}, audit.Change{
			Module:    "refund",
			Action:    action,
			TargetID:  recordID,
			RequestID: httpx.RequestID(r),
			Before:    before,
			After:     after,
		})
	})
	if err != nil {
		return respondBillingRefundErr(r, err, false)
	}
	if reviewDenied {
		return failAPI(http.StatusConflict, 2009, "退款发起人不能审核本人申请")
	}
	return httpx.OK(r, reply)
}

func respondBillingRefundErr(_ *web.Request, err error, creating bool) *web.Response {
	var apiErr *httpx.APIError
	if errors.As(err, &apiErr) {
		return web.Fail(apiErr)
	}
	if errors.Is(err, refund.ErrUnsettled) && creating {
		return failAPI(http.StatusConflict, 2000, "订单尚未完成费用结算，请结算后再申请退款")
	}
	if errors.Is(err, refund.ErrReviewRefundLimit) {
		return failAPI(http.StatusConflict, 2009, "存在其他在途退款，当前可退额度不足")
	}
	if errors.Is(err, refund.ErrUnsettled) || errors.Is(err, refund.ErrConflict) {
		return failAPI(http.StatusConflict, 2009, deviceConflictMsg)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return web.Fail(notFoundError())
	}
	if mysql.IsUniqueViolation(err) {
		return failAPI(http.StatusConflict, 2009, "编码已存在，请使用其他编码")
	}
	return web.Fail(storageUnavailableError())
}

// ==================== 后台钱包退款风控审核与解冻 ====================

type walletRiskReviewRequest struct {
	Approved *bool  `json:"approved"`
	Comment  string `json:"comment"`
}

type walletRiskReleaseRequest struct {
	Comment string `json:"comment"`
}

func validRiskComment(c string) bool {
	if strings.TrimSpace(c) == "" || utf8.RuneCountInString(c) > 255 {
		return false
	}
	for _, r := range c {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func pathRiskRequestID(r *web.Request) (string, bool) {
	v := r.PathValue("request_id")
	if len(v) < 1 || len(v) > 36 {
		return "", false
	}
	for i := 0; i < len(v); i++ {
		if v[i] > 127 {
			return "", false
		}
	}
	return v, true
}

func (s *Service) handleWalletRiskList(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return failInvalid(err.Error())
	}
	status, _ := paging.QueryFirst(raw, "status")
	kw, _ := paging.QueryFirst(raw, "keyword")
	if (status != "" && status != "pending" && status != "reviewed") ||
		utf8.RuneCountInString(strings.TrimSpace(kw)) > 128 {
		return failInvalid("关键词过长或状态无效")
	}
	access := wallet.RiskAccess{
		Review:  profile.Role == string(rbac.CustomerFinance) || profile.Role == string(rbac.CustomerCS),
		Release: profile.Role == string(rbac.CustomerFinance) && profile.Permits(string(rbac.PermFinanceWalletRiskRelease)),
	}
	items, total, err := wallet.ListRisk(r.Context(), s.db, page, status == "reviewed", access, strings.TrimSpace(kw))
	if err != nil {
		return respondWalletRiskErr(r, err)
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleWalletRiskReview(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	if profile.Role != string(rbac.CustomerFinance) && profile.Role != string(rbac.CustomerCS) {
		return failAPI(http.StatusForbidden, 1003, "须由财务或客服风控审核人员操作")
	}
	input, err := httpx.ValidateStrict[walletRiskReviewRequest](r, r.Limits().Body, true)
	if err != nil {
		return web.Fail(err)
	}
	if input.Approved == nil || !validRiskComment(input.Comment) {
		return failInvalid("请填写审核结论及有效依据")
	}
	reqID, ok := pathRiskRequestID(r)
	if !ok {
		return web.Fail(notFoundError())
	}
	var reply json.RawMessage
	err = s.scopedAdminMutation(r, profile, rbac.PermFinanceWalletRiskReview, func(ctx context.Context, current *identity.AdminProfile, _ scope.DataScope) error {
		if current.Role != string(rbac.CustomerFinance) && current.Role != string(rbac.CustomerCS) {
			return httpx.NewError(http.StatusForbidden, 1003, "当前角色无权操作该风控申请")
		}
		actor := audit.Actor{ID: current.ID, Username: current.Username, ClientIP: s.clientIP(r)}
		var err error
		reply, err = wallet.ReviewRisk(ctx, s.db, actor, reqID, *input.Approved, input.Comment)
		return err
	})
	if err != nil {
		return respondWalletRiskErr(r, err)
	}
	return httpx.OK(r, reply)
}

func (s *Service) handleWalletRiskRelease(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	if profile.Role != string(rbac.CustomerFinance) {
		return failAPI(http.StatusForbidden, 1003, "须由拥有审核权限的客户财务人员执行")
	}
	input, err := httpx.ValidateStrict[walletRiskReleaseRequest](r, r.Limits().Body, true)
	if err != nil {
		return web.Fail(err)
	}
	if !validRiskComment(input.Comment) {
		return failInvalid("请填写有效解冻依据")
	}
	reqID, ok := pathRiskRequestID(r)
	if !ok {
		return web.Fail(notFoundError())
	}
	var reply json.RawMessage
	err = s.scopedAdminMutation(r, profile, rbac.PermFinanceWalletRiskRelease, func(ctx context.Context, current *identity.AdminProfile, _ scope.DataScope) error {
		if current.Role != string(rbac.CustomerFinance) {
			return httpx.NewError(http.StatusForbidden, 1003, "当前角色无权操作该风控申请")
		}
		actor := audit.Actor{ID: current.ID, Username: current.Username, ClientIP: s.clientIP(r)}
		var err error
		reply, err = wallet.ReleaseRisk(ctx, s.db, actor, reqID, input.Comment)
		return err
	})
	if err != nil {
		return respondWalletRiskErr(r, err)
	}
	return httpx.OK(r, reply)
}

func respondWalletRiskErr(_ *web.Request, err error) *web.Response {
	var apiErr *httpx.APIError
	if errors.As(err, &apiErr) {
		return web.Fail(apiErr)
	}
	if errors.Is(err, wallet.ErrRefundConflict) {
		return failAPI(http.StatusConflict, 2009, deviceConflictMsg)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return web.Fail(notFoundError())
	}
	return web.Fail(storageUnavailableError())
}

// ==================== 后台发票管理与财务双审 ====================

type invoiceReviewRequest struct {
	InvoiceURL *string `json:"invoice_url"`
	Reason     *string `json:"reason"`
}

func (s *Service) handleBillingInvoicesList(r *web.Request) *web.Response {
	page, filters, badMsg := parseStrictListQuery(r.Request.URL.RawQuery, 20, "review_status", "keyword")
	if badMsg != "" {
		return failInvalid(badMsg)
	}
	reviewStatus := filters["review_status"]
	if reviewStatus != "" && reviewStatus != "pending" && reviewStatus != "awaiting_second" &&
		reviewStatus != "approved" && reviewStatus != "rejected" && reviewStatus != "issued" {
		return failInvalid("发票审核状态无效")
	}
	keyword := strings.TrimSpace(filters["keyword"])
	if utf8.RuneCountInString(keyword) > 128 {
		return failInvalid("关键词过长")
	}
	ds, denied := s.currentDataScope(r)
	if denied != nil {
		return denied
	}
	items, total, err := invoice.ListAdmin(r.Context(), s.db, invoice.AdminListRequest{
		Page:         page,
		DataScope:    ds,
		ReviewStatus: reviewStatus,
		Keyword:      keyword,
	})
	if err != nil {
		return respondBillingInvoiceErr(r, err)
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleBillingInvoiceApprove(r *web.Request) *web.Response {
	return s.handleBillingInvoiceDecision(r, true)
}

func (s *Service) handleBillingInvoiceReject(r *web.Request) *web.Response {
	return s.handleBillingInvoiceDecision(r, false)
}

func (s *Service) handleBillingInvoiceDecision(r *web.Request, approve bool) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	invoiceID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}
	if profile.Role != string(rbac.CustomerFinance) {
		return failAPI(http.StatusForbidden, 1003, "须由拥有审核权限的客户财务人员执行")
	}
	input, err := httpx.ValidateStrict[invoiceReviewRequest](r, r.Limits().Body, true)
	if err != nil {
		return web.Fail(err)
	}
	invURL := ""
	if input.InvoiceURL != nil {
		invURL = *input.InvoiceURL
	}
	reason := ""
	if input.Reason != nil {
		reason = *input.Reason
	}
	valid := false
	if approve {
		valid = weburl.ValidHTTPS(invURL, 512)
	} else {
		valid = strings.TrimSpace(reason) != "" && utf8.RuneCountInString(reason) <= 255
	}
	if !valid {
		return failInvalid("请填写 HTTPS 发票链接或拒绝原因")
	}

	var nextStatus string
	err = s.scopedAdminMutation(r, profile, rbac.PermInvoiceReview, func(ctx context.Context, current *identity.AdminProfile, ds scope.DataScope) error {
		if current.Role != string(rbac.CustomerFinance) {
			return httpx.NewError(http.StatusForbidden, 1003, "须由拥有审核权限的客户财务人员执行")
		}
		var err error
		nextStatus, err = invoice.DecideAdmin(ctx, s.db, audit.Actor{
			ID: current.ID, Username: current.Username, ClientIP: s.clientIP(r),
		}, invoiceID, httpx.RequestID(r), invoice.Decision{Approve: approve, URL: invURL, Reason: reason}, ds)
		return err
	})
	if err != nil {
		return respondBillingInvoiceErr(r, err)
	}
	return httpx.OK(r, map[string]string{"review_status": nextStatus})
}

func respondBillingInvoiceErr(_ *web.Request, err error) *web.Response {
	var apiErr *httpx.APIError
	if errors.As(err, &apiErr) {
		return web.Fail(apiErr)
	}
	if errors.Is(err, invoice.ErrConflict) {
		return failAPI(http.StatusConflict, 2009, deviceConflictMsg)
	}
	if errors.Is(err, invoice.ErrInvoiceFundingChanged) {
		return failAPI(http.StatusConflict, 2009, err.Error())
	}
	if errors.Is(err, sql.ErrNoRows) {
		return web.Fail(notFoundError())
	}
	if mysql.IsUniqueViolation(err) {
		return failAPI(http.StatusConflict, 2009, "编码已存在，请使用其他编码")
	}
	return web.Fail(storageUnavailableError())
}
