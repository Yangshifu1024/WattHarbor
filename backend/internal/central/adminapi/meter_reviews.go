package adminapi

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"

	"go.laravel.com/web"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/charging"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

const meterReviewConflictMsg = "计量核实状态已变化、原始数据不一致或审核人重复，请刷新后重试"

func (s *Service) handleMeterReviewsList(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermFinanceRead); err != nil {
		return respondAuthFailure(r, err)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return respondBadRequest(r, err.Error())
	}
	status, _ := paging.QueryFirst(raw, "status")
	kw, _ := paging.QueryFirst(raw, "keyword")
	kw = strings.TrimSpace(kw)
	if utf8.RuneCountInString(kw) > 128 || (status != "" && status != "pending" && status != "resolved") {
		return respondBadRequest(r, "关键词过长或状态无效")
	}
	items, total, err := charging.ListMeterReviews(r.Context(), s.db, page, status, kw)
	if err != nil {
		return respondMeterReviewErr(r, err)
	}
	return respondOK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleMeterReviewPropose(r *web.Request) *web.Response {
	return s.handleMeterReviewMutation(r, "propose")
}

func (s *Service) handleMeterReviewDecide(r *web.Request) *web.Response {
	return s.handleMeterReviewMutation(r, "decide")
}

func (s *Service) handleMeterReviewResolveAmount(r *web.Request) *web.Response {
	return s.handleMeterReviewMutation(r, "resolve_amount")
}

func (s *Service) handleMeterReviewMutation(r *web.Request, kind string) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermBillingMeterReview)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	orderID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "ID 必须为正整数")
	}
	if profile.Role != string(rbac.CustomerFinance) {
		return respondWithCode(r, http.StatusForbidden, 1003, "须由拥有审核权限的客户财务人员执行")
	}

	var prop charging.Proposal
	var dec charging.Decision
	var amt charging.ManualAmount
	switch kind {
	case "propose":
		var badMsg string
		prop, badMsg = decodeStrictJSON[charging.Proposal](r, false)
		if badMsg != "" {
			return respondBadRequest(r, badMsg)
		}
		prop.Reason = strings.TrimSpace(prop.Reason)
		if !prop.Valid() {
			return respondBadRequest(r, "请填写 UUID、核实依据及有效计量分段")
		}
	case "decide":
		var badMsg string
		dec, badMsg = decodeStrictJSON[charging.Decision](r, false)
		if badMsg != "" {
			return respondBadRequest(r, badMsg)
		}
		dec.Reason = strings.TrimSpace(dec.Reason)
		if !dec.Valid() {
			return respondBadRequest(r, "请提供审核记录、决定和拒绝依据")
		}
	case "resolve_amount":
		var badMsg string
		amt, badMsg = decodeStrictJSON[charging.ManualAmount](r, false)
		if badMsg != "" {
			return respondBadRequest(r, badMsg)
		}
		amt.Reason = strings.TrimSpace(amt.Reason)
	}

	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return respondMeterReviewErr(r, err)
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(r.Context(), tx, profile, rbac.PermBillingMeterReview)
	if err != nil {
		return respondLockedProfileError(r, err)
	}
	if current.Role != string(rbac.CustomerFinance) {
		return respondWithCode(r, http.StatusForbidden, 1003, "须由拥有审核权限的客户财务人员执行")
	}
	actor := audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: s.clientIP(r),
	}

	var reply any
	switch kind {
	case "propose":
		rev, created, pErr := charging.ProposeMeterReview(r.Context(), tx, orderID, current.ID, prop)
		if pErr != nil {
			return respondMeterReviewErr(r, pErr)
		}
		if created {
			if err := audit.Append(r.Context(), tx, actor, audit.Change{
				Module:    "meter_review",
				Action:    "propose",
				TargetID:  rev.ID,
				RequestID: prop.RequestID,
				Before:    nil,
				After:     prop,
			}); err != nil {
				return respondMeterReviewErr(r, err)
			}
		}
		reply = rev
	case "decide":
		prev, dErr := charging.DecideMeterReview(r.Context(), tx, orderID, current.ID, dec)
		if dErr != nil {
			return respondMeterReviewErr(r, dErr)
		}
		if prev != nil {
			if err := audit.Append(r.Context(), tx, actor, audit.Change{
				Module:    "meter_review",
				Action:    "decide",
				TargetID:  dec.ReviewID,
				RequestID: requestID(r),
				Before:    prev,
				After:     dec,
			}); err != nil {
				return respondMeterReviewErr(r, err)
			}
		}
		reply = map[string]bool{"approved": dec.Approve != nil && *dec.Approve}
	case "resolve_amount":
		amt.ChargeOrderID = orderID
		amt.ActorID = current.ID
		queued, rErr := charging.ResolveManualAmount(r.Context(), tx, amt)
		if rErr != nil {
			return respondMeterReviewErr(r, rErr)
		}
		if queued {
			if err := audit.Append(r.Context(), tx, actor, audit.Change{
				Module:    "manual_settlement",
				Action:    "resolve_amount",
				TargetID:  orderID,
				RequestID: amt.RequestID,
				Before:    nil,
				After:     amt,
			}); err != nil {
				return respondMeterReviewErr(r, err)
			}
		}
		reply = map[string]bool{"queued": true}
	}

	if err := tx.Commit(); err != nil {
		return respondMeterReviewErr(r, err)
	}
	return respondOK(r, reply)
}

func respondMeterReviewErr(r *web.Request, err error) *web.Response {
	switch {
	case errors.Is(err, pricing.ErrInvalid) || errors.Is(err, pricing.ErrMeter):
		return respondBadRequest(r, "计量分段须连续覆盖原始时段、总电量一致，且各段不得跨不同费率；价格快照必须有效")
	case errors.Is(err, charging.ErrFirstReviewerInvalid):
		return respondWithCode(r, http.StatusConflict, 2009, "首次核实人的账号或权限已失效，请拒绝后重新提交")
	case errors.Is(err, charging.ErrConflict):
		return respondWithCode(r, http.StatusConflict, 2009, meterReviewConflictMsg)
	case errors.Is(err, sql.ErrNoRows):
		return respondWithCode(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	case mysql.IsUniqueViolation(err):
		return respondWithCode(r, http.StatusConflict, 2009, "编码已存在，请使用其他编码")
	default:
		slog.Warn("计量复核操作未完成", "error", err)
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
}
