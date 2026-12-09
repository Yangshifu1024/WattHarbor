package adminapi

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.laravel.com/web"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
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
	if _, err := s.requirePermission(r, rbac.PermOrderRead); err != nil {
		return respondAuthFailure(r, err)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return httpx.Invalid(r, err.Error())
	}
	q := func(k string) string {
		v, _ := paging.QueryFirst(raw, k)
		return v
	}
	if utf8.RuneCountInString(strings.TrimSpace(q("keyword"))) > 128 || q("status") != "" {
		return httpx.Invalid(r, "关键词过长或状态无效")
	}
	orderNo := q("order_no")
	bizType := q("biz_type")
	payMethod := q("pay_method")
	payStatus := q("payment_status")
	if utf8.RuneCountInString(orderNo) > 64 ||
		(bizType != "" && bizType != "charge" && bizType != "wallet_recharge") ||
		(payMethod != "" && payMethod != "wechat" && payMethod != "balance") ||
		(payStatus != "" && payStatus != "pending" && payStatus != "paid" && payStatus != "refunded" && payStatus != "partial_refunded") {
		return httpx.Invalid(r, "支付单号、用途、支付方式或支付状态无效")
	}
	from, err1 := dbtime.ParseOptionalRFC3339(q("created_from"))
	to, err2 := dbtime.ParseOptionalRFC3339(q("created_to"))
	if err1 != nil || err2 != nil {
		return httpx.Invalid(r, "时间格式须为 ISO 8601，且在有效日期范围内")
	}
	for _, dt := range []interface{ Year() int }{from, to} {
		if dt == nil {
			continue
		}
		if (dt == from && from != nil && (from.Year() < 1000 || from.Year() > 9999)) ||
			(dt == to && to != nil && (to.Year() < 1000 || to.Year() > 9999)) {
			return httpx.Invalid(r, "时间格式须为 ISO 8601，且在有效日期范围内")
		}
	}
	if from != nil && to != nil && from.After(*to) {
		return httpx.Invalid(r, "开始时间不能晚于结束时间")
	}

	items, total, err := payment.ViewList(r.Context(), s.db, page, payment.ViewFilter{
		OrderNo:       orderNo,
		BizType:       bizType,
		PayMethod:     payMethod,
		PaymentStatus: payStatus,
		From:          from,
		To:            to,
	})
	if err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

// ==================== 后台退款队列与双签人工退款 ====================

func (s *Service) handleBillingRefundsList(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermFinanceRefundRead); err != nil {
		return respondAuthFailure(r, err)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return httpx.Invalid(r, err.Error())
	}
	status, _ := paging.QueryFirst(raw, "status")
	kw, _ := paging.QueryFirst(raw, "keyword")
	if (status != "" && status != "pending" && status != "processing" && status != "success" && status != "failed" && status != "rejected") ||
		utf8.RuneCountInString(strings.TrimSpace(kw)) > 128 {
		return httpx.Invalid(r, "关键词过长或状态无效")
	}
	refundNo, _ := paging.QueryFirst(raw, "refund_no")
	if len(refundNo) > 64 {
		return httpx.Invalid(r, "退款单号过长")
	}
	items, total, err := refund.ListAdmin(r.Context(), s.db, page, status, refundNo)
	if err != nil {
		return respondBillingRefundErr(r, err, false)
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleOrderRefundsList(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermFinanceRefundRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	orderID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}
	if !profile.Permits(string(rbac.PermOrderRead)) {
		return httpx.Error(r, http.StatusForbidden, 1003, "当前权限不足")
	}
	items, err := refund.ListForOrder(r.Context(), s.db, orderID)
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
	profile, err := s.requirePermission(r, rbac.PermOrderRefundCreate)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	orderID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}
	input, badMsg := decodeStrictJSON[refund.ManualRequest](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	if !input.Valid() {
		return httpx.Invalid(r, "请填写有效请求编号、正整数退款分值和退款原因")
	}

	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return respondBillingRefundErr(r, err, true)
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(r.Context(), tx, profile, rbac.PermOrderRefundCreate)
	if err != nil {
		return respondLockedProfileError(r, err)
	}
	created, err := refund.CreateManual(r.Context(), tx, current.ID, orderID, input)
	if err != nil {
		return respondBillingRefundErr(r, err, true)
	}
	if created.NewRecordID != nil {
		if err := audit.Append(r.Context(), tx, audit.Actor{
			ID:       current.ID,
			Username: current.Username,
			ClientIP: s.clientIP(r),
		}, audit.Change{
			Module:    "refund",
			Action:    "request",
			TargetID:  *created.NewRecordID,
			RequestID: input.RequestID,
			Before:    nil,
			After:     input,
		}); err != nil {
			return respondBillingRefundErr(r, err, true)
		}
	}
	if err := tx.Commit(); err != nil {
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
	profile, err := s.requirePermission(r, perm)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	if isReview && profile.Role != string(rbac.CustomerFinance) {
		return httpx.Error(r, http.StatusForbidden, 1003, "须由拥有审核权限的客户财务人员执行")
	}
	refundNo := r.PathValue("number")
	if refundNo == "" || len(refundNo) > 64 {
		return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}

	var revIn refund.ReviewRequest
	var retryIn refundRetryRequest
	if isReview {
		var badMsg string
		revIn, badMsg = decodeStrictJSON[refund.ReviewRequest](r, true)
		if badMsg != "" {
			return httpx.Invalid(r, badMsg)
		}
		txt := revIn.Reason
		if kind == "approve" {
			txt = revIn.ApproveComment
		}
		if !refund.ValidReason(txt) {
			return httpx.Invalid(r, "请填写 1–255 字审核意见")
		}
	} else {
		var badMsg string
		retryIn, badMsg = decodeStrictJSON[refundRetryRequest](r, true)
		if badMsg != "" {
			return httpx.Invalid(r, badMsg)
		}
		if !refund.ValidReason(retryIn.Reason) {
			return httpx.Invalid(r, "请填写重试原因")
		}
	}

	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return respondBillingRefundErr(r, err, false)
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(r.Context(), tx, profile, perm)
	if err != nil {
		return respondLockedProfileError(r, err)
	}
	if isReview && current.Role != string(rbac.CustomerFinance) {
		return httpx.Error(r, http.StatusForbidden, 1003, "须由拥有审核权限的客户财务人员执行")
	}

	var (
		recordID uint64
		action   string
		after    any
		reply    any
	)
	if isReview {
		recordID, action, err = refund.ReviewManual(r.Context(), tx, refundNo, current.ID, kind == "approve", revIn)
		if err != nil {
			return respondBillingRefundErr(r, err, false)
		}
		after = revIn
		reply = map[string]any{"review_status": action}
	} else {
		recordID, err = refund.RetryManual(r.Context(), tx, refundNo)
		if err != nil {
			return respondBillingRefundErr(r, err, false)
		}
		action = "retry"
		after = map[string]string{"reason": retryIn.Reason}
		reply = map[string]bool{"scheduled": true}
	}
	if err := audit.Append(r.Context(), tx, audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: s.clientIP(r),
	}, audit.Change{
		Module:    "refund",
		Action:    action,
		TargetID:  recordID,
		RequestID: httpx.RequestID(r),
		Before:    nil,
		After:     after,
	}); err != nil {
		return respondBillingRefundErr(r, err, false)
	}
	if err := tx.Commit(); err != nil {
		return respondBillingRefundErr(r, err, false)
	}
	return httpx.OK(r, reply)
}

func respondBillingRefundErr(r *web.Request, err error, creating bool) *web.Response {
	if errors.Is(err, refund.ErrUnsettled) && creating {
		return httpx.Error(r, http.StatusConflict, 2000, "订单尚未完成费用结算，请结算后再申请退款")
	}
	if errors.Is(err, refund.ErrUnsettled) || errors.Is(err, refund.ErrConflict) {
		return httpx.Error(r, http.StatusConflict, 2009, deviceConflictMsg)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	if mysql.IsUniqueViolation(err) {
		return httpx.Error(r, http.StatusConflict, 2009, "编码已存在，请使用其他编码")
	}
	return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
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
	profile, err := s.requirePermission(r, rbac.PermFinanceWalletRiskReview)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return httpx.Invalid(r, err.Error())
	}
	status, _ := paging.QueryFirst(raw, "status")
	kw, _ := paging.QueryFirst(raw, "keyword")
	if (status != "" && status != "pending" && status != "reviewed") ||
		utf8.RuneCountInString(strings.TrimSpace(kw)) > 128 {
		return httpx.Invalid(r, "关键词过长或状态无效")
	}
	access := wallet.RiskAccess{
		Review:  profile.Role == string(rbac.CustomerFinance) || profile.Role == string(rbac.CustomerCS),
		Release: profile.Role == string(rbac.CustomerFinance) && profile.Permits(string(rbac.PermFinanceWalletRiskRelease)),
	}
	items, total, err := wallet.ListRisk(r.Context(), s.db, page, status == "reviewed", access)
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
	profile, err := s.requirePermission(r, rbac.PermFinanceWalletRiskReview)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	if profile.Role != string(rbac.CustomerFinance) && profile.Role != string(rbac.CustomerCS) {
		return httpx.Error(r, http.StatusForbidden, 1003, "须由财务或客服风控审核人员操作")
	}
	input, badMsg := decodeStrictJSON[walletRiskReviewRequest](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	if input.Approved == nil || !validRiskComment(input.Comment) {
		return httpx.Invalid(r, "请填写审核结论及有效依据")
	}
	reqID, ok := pathRiskRequestID(r)
	if !ok {
		return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	reply, err := wallet.ReviewRisk(r.Context(), s.db, audit.Actor{
		ID:       profile.ID,
		Username: profile.Username,
		ClientIP: s.clientIP(r),
	}, reqID, *input.Approved, input.Comment)
	if err != nil {
		return respondWalletRiskErr(r, err)
	}
	return httpx.OK(r, reply)
}

func (s *Service) handleWalletRiskRelease(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermFinanceWalletRiskRelease)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	if profile.Role != string(rbac.CustomerFinance) {
		return httpx.Error(r, http.StatusForbidden, 1003, "须由拥有审核权限的客户财务人员执行")
	}
	input, badMsg := decodeStrictJSON[walletRiskReleaseRequest](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	if !validRiskComment(input.Comment) {
		return httpx.Invalid(r, "请填写有效解冻依据")
	}
	reqID, ok := pathRiskRequestID(r)
	if !ok {
		return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	reply, err := wallet.ReleaseRisk(r.Context(), s.db, audit.Actor{
		ID:       profile.ID,
		Username: profile.Username,
		ClientIP: s.clientIP(r),
	}, reqID, input.Comment)
	if err != nil {
		return respondWalletRiskErr(r, err)
	}
	return httpx.OK(r, reply)
}

func respondWalletRiskErr(r *web.Request, err error) *web.Response {
	if errors.Is(err, wallet.ErrRefundConflict) {
		return httpx.Error(r, http.StatusConflict, 2009, deviceConflictMsg)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
}

// ==================== 后台发票管理与财务双审 ====================

type invoiceReviewRequest struct {
	InvoiceURL *string `json:"invoice_url"`
	Reason     *string `json:"reason"`
}

func (s *Service) handleBillingInvoicesList(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermFinanceRead); err != nil {
		return respondAuthFailure(r, err)
	}
	page, filters, badMsg := parseStrictListQuery(r.Request.URL.RawQuery, 20, "review_status", "keyword")
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	reviewStatus := filters["review_status"]
	if reviewStatus != "" && reviewStatus != "pending" && reviewStatus != "awaiting_second" &&
		reviewStatus != "approved" && reviewStatus != "rejected" && reviewStatus != "issued" {
		return httpx.Invalid(r, "发票审核状态无效")
	}
	keyword := strings.TrimSpace(filters["keyword"])
	if utf8.RuneCountInString(keyword) > 128 {
		return httpx.Invalid(r, "关键词过长")
	}
	items, total, err := invoice.ListAdmin(r.Context(), s.db, invoice.AdminListRequest{
		Page:         page,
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
	profile, err := s.requirePermission(r, rbac.PermInvoiceReview)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	invoiceID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}
	if profile.Role != string(rbac.CustomerFinance) {
		return httpx.Error(r, http.StatusForbidden, 1003, "须由拥有审核权限的客户财务人员执行")
	}
	input, badMsg := decodeStrictJSON[invoiceReviewRequest](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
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
		return httpx.Invalid(r, "请填写 HTTPS 发票链接或拒绝原因")
	}

	nextStatus, err := invoice.DecideAdmin(r.Context(), s.db, audit.Actor{
		ID:       profile.ID,
		Username: profile.Username,
		ClientIP: s.clientIP(r),
	}, invoiceID, httpx.RequestID(r), invoice.Decision{
		Approve: approve,
		URL:     invURL,
		Reason:  reason,
	})
	if err != nil {
		return respondBillingInvoiceErr(r, err)
	}
	return httpx.OK(r, map[string]string{"review_status": nextStatus})
}

func respondBillingInvoiceErr(r *web.Request, err error) *web.Response {
	if errors.Is(err, invoice.ErrConflict) {
		return httpx.Error(r, http.StatusConflict, 2009, deviceConflictMsg)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	if mysql.IsUniqueViolation(err) {
		return httpx.Error(r, http.StatusConflict, 2009, "编码已存在，请使用其他编码")
	}
	return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
}
