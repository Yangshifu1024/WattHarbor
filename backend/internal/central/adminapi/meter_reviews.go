package adminapi

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"

	"go.laravel.com/db"
	"go.laravel.com/web"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/charging"
	"wattharbor/internal/domain/charging/orderscope"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
)

const meterReviewConflictMsg = "计量核实状态已变化、原始数据不一致或审核人重复，请刷新后重试"

func (s *Service) handleMeterReviewsList(r *web.Request) *web.Response {
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return failInvalid(err.Error())
	}
	status, _ := paging.QueryFirst(raw, "status")
	kw, _ := paging.QueryFirst(raw, "keyword")
	kw = strings.TrimSpace(kw)
	if utf8.RuneCountInString(kw) > 128 || (status != "" && status != "pending" && status != "resolved") {
		return failInvalid("关键词过长或状态无效")
	}
	ds, denied := s.currentDataScope(r)
	if denied != nil {
		return denied
	}
	items, total, err := charging.ListMeterReviews(r.Context(), s.db, page, status, kw, ds)
	if err != nil {
		return respondMeterReviewErr(r, err)
	}
	return httpx.OK(r, map[string]any{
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
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	orderID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}
	if profile.Role != string(rbac.CustomerFinance) {
		return failAPI(http.StatusForbidden, 1003, "须由拥有审核权限的客户财务人员执行")
	}

	var prop charging.Proposal
	var dec charging.Decision
	var amt charging.ManualAmount
	switch kind {
	case "propose":
		prop, err = httpx.ValidateStrict[charging.Proposal](r, r.Limits().Body, false)
		if err != nil {
			return web.Fail(err)
		}
		prop.Reason = strings.TrimSpace(prop.Reason)
		if !prop.Valid() {
			return failInvalid("请填写 UUID、核实依据及有效计量分段")
		}
	case "decide":
		dec, err = httpx.ValidateStrict[charging.Decision](r, r.Limits().Body, false)
		if err != nil {
			return web.Fail(err)
		}
		dec.Reason = strings.TrimSpace(dec.Reason)
		if !dec.Valid() {
			return failInvalid("请提供审核记录、决定和拒绝依据")
		}
	case "resolve_amount":
		amt, err = httpx.ValidateStrict[charging.ManualAmount](r, r.Limits().Body, false)
		if err != nil {
			return web.Fail(err)
		}
		amt.Reason = strings.TrimSpace(amt.Reason)
	}

	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return respondMeterReviewErr(r, err)
	}
	var reply any
	err = db.Transaction(mysql.ReadCommitted(txCtx), func(txCtx context.Context) error {
		current, err := identity.LockManagementProfileCtx(txCtx, profile, rbac.PermBillingMeterReview)
		if err != nil {
			return lockedProfileError(err)
		}
		if current.Role != string(rbac.CustomerFinance) {
			return httpx.NewError(http.StatusForbidden, 1003, "须由拥有审核权限的客户财务人员执行")
		}
		ds, err := scope.LockCtx(txCtx, current.ID)
		if err != nil {
			return err
		}
		if !ds.Unrestricted {
			if err := orderscope.RequireCtx(txCtx, orderID, ds); err != nil {
				return err
			}
		}
		actor := audit.Actor{
			ID:       current.ID,
			Username: current.Username,
			ClientIP: s.clientIP(r),
		}

		switch kind {
		case "propose":
			rev, created, pErr := charging.ProposeMeterReviewCtx(txCtx, orderID, current.ID, prop)
			if pErr != nil {
				return pErr
			}
			if created {
				if err := audit.AppendCtx(txCtx, actor, audit.Change{
					Module:    "meter_review",
					Action:    "propose",
					TargetID:  rev.ID,
					RequestID: prop.RequestID,
					Before:    nil,
					After:     prop,
				}); err != nil {
					return err
				}
			}
			reply = rev
		case "decide":
			prev, dErr := charging.DecideMeterReviewCtx(txCtx, orderID, current.ID, dec)
			if dErr != nil {
				return dErr
			}
			if prev != nil {
				if err := audit.AppendCtx(txCtx, actor, audit.Change{
					Module:    "meter_review",
					Action:    "decide",
					TargetID:  dec.ReviewID,
					RequestID: httpx.RequestID(r),
					Before:    prev,
					After:     dec,
				}); err != nil {
					return err
				}
			}
			reply = map[string]bool{"approved": dec.Approve != nil && *dec.Approve}
		case "resolve_amount":
			amt.ChargeOrderID = orderID
			amt.ActorID = current.ID
			resolution, changed, rErr := charging.ResolveManualAmountCtx(txCtx, amt)
			if rErr != nil {
				return rErr
			}
			if changed {
				action := "resolve_amount"
				if resolution.AwaitingReview {
					action = "propose_zero_amount"
				}
				if err := audit.AppendCtx(txCtx, actor, audit.Change{
					Module:    "manual_settlement",
					Action:    action,
					TargetID:  orderID,
					RequestID: amt.RequestID,
					Before:    nil,
					After:     amt,
				}); err != nil {
					return err
				}
			}
			reply = resolution
		}
		return nil
	})
	if err != nil {
		return respondMeterReviewErr(r, err)
	}
	return httpx.OK(r, reply)
}

func respondMeterReviewErr(_ *web.Request, err error) *web.Response {
	var apiErr *httpx.APIError
	if errors.As(err, &apiErr) {
		return web.Fail(apiErr)
	}
	switch {
	case errors.Is(err, pricing.ErrInvalid) || errors.Is(err, pricing.ErrMeter):
		return failInvalid("计量分段须连续覆盖原始时段、总电量一致，且各段不得跨不同费率；价格快照必须有效")
	case errors.Is(err, charging.ErrFirstReviewerInvalid):
		return failAPI(http.StatusConflict, 2009, "首次核实人的账号或权限已失效，请拒绝后重新提交")
	case errors.Is(err, charging.ErrConflict):
		return failAPI(http.StatusConflict, 2009, meterReviewConflictMsg)
	case errors.Is(err, sql.ErrNoRows):
		return web.Fail(notFoundError())
	case mysql.IsUniqueViolation(err):
		return failAPI(http.StatusConflict, 2009, "编码已存在，请使用其他编码")
	default:
		slog.Warn("计量复核操作未完成", "error", err)
		return web.Fail(storageUnavailableError())
	}
}
