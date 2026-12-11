package adminapi

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"go.laravel.com/db"
	"go.laravel.com/web"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/domain/insurance"
	"wattharbor/internal/domain/refund"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
)

func (s *Service) handleInsuranceSettingsGet(r *web.Request) *web.Response {
	if _, _, err := s.currentAuth(r); err != nil {
		return respondAuthFailure(r, err)
	}
	setting, err := insurance.ReadGlobal(r.Context(), s.db)
	if err != nil {
		return web.Fail(storageUnavailableError())
	}
	return httpx.OK(r, setting)
}

func (s *Service) handleInsuranceSettingsUpdate(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	input, err := httpx.ValidateStrict[insurance.UpdateInsuranceSettingRequest](r, r.Limits().Body, true)
	if err != nil {
		return web.Fail(err)
	}
	if _, _, valErr := input.Validate(); valErr != nil {
		return failInvalid(valErr.Error())
	}

	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return web.Fail(storageUnavailableError())
	}
	var updated insurance.InsuranceSettingReply
	err = db.Transaction(mysql.ReadCommitted(txCtx), func(txCtx context.Context) error {
		current, err := identity.LockManagementProfileCtx(txCtx, profile, rbac.PermInsuranceConfigManage)
		if err != nil {
			return lockedProfileError(err)
		}
		ds, err := scope.LockCtx(txCtx, current.ID)
		if err != nil {
			return err
		}
		if !ds.Unrestricted {
			return httpx.NewError(http.StatusForbidden, 1003, "修改平台全局充电保险配置需要全局数据范围")
		}
		before, after, err := insurance.UpdateGlobalCtx(txCtx, current.ID, input)
		if err != nil {
			return err
		}
		updated = after
		return audit.AppendCtx(txCtx, audit.Actor{
			ID:       current.ID,
			Username: current.Username,
			ClientIP: s.clientIP(r),
		}, audit.Change{
			Module:    "insurance",
			Action:    "update",
			TargetID:  uint64(insurance.GlobalSettingID),
			RequestID: httpx.RequestID(r),
			Before:    before,
			After:     after,
		})
	})
	if err != nil {
		var apiErr *httpx.APIError
		if errors.As(err, &apiErr) {
			return web.Fail(apiErr)
		}
		if errors.Is(err, insurance.ErrInvalidSetting) {
			return failInvalid(err.Error())
		}
		return web.Fail(storageUnavailableError())
	}
	return httpx.OK(r, updated)
}

func (s *Service) handleOrderInsuranceRefundCreate(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	orderID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}
	input, err := httpx.ValidateStrict[refund.PremiumRefundRequest](r, r.Limits().Body, true)
	if err != nil {
		return web.Fail(err)
	}
	if !input.Valid() {
		return failInvalid("请填写有效的 UUID 请求编号及 1–255 字退保原因")
	}

	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return web.Fail(storageUnavailableError())
	}
	var reply refund.PremiumRefundReply
	err = db.Transaction(mysql.ReadCommitted(txCtx), func(txCtx context.Context) error {
		current, err := identity.LockManagementProfileCtx(txCtx, profile, rbac.PermInsurancePremiumRefund)
		if err != nil {
			return lockedProfileError(err)
		}
		ds, err := scope.LockCtx(txCtx, current.ID)
		if err != nil {
			return err
		}
		res, err := refund.CreateInsurancePremiumRefundCtx(txCtx, current.ID, orderID, input, ds)
		if err != nil {
			return err
		}
		if res.NewRecordID != nil {
			action := "request"
			if res.PayMethod == "balance" {
				action = "refund"
			}
			if err := audit.AppendCtx(txCtx, audit.Actor{
				ID:       current.ID,
				Username: current.Username,
				ClientIP: s.clientIP(r),
			}, audit.Change{
				Module:    "insurance_refund",
				Action:    action,
				TargetID:  *res.NewRecordID,
				RequestID: input.RequestID,
				Before:    nil,
				After: map[string]any{
					"order_id":     orderID,
					"refund_no":    res.RefundNo,
					"pay_method":   res.PayMethod,
					"refund_cents": res.RefundCents,
					"reason":       input.Reason,
				},
			}); err != nil {
				return err
			}
		}
		reply = res
		return nil
	})
	if err != nil {
		var apiErr *httpx.APIError
		if errors.As(err, &apiErr) {
			return web.Fail(apiErr)
		}
		switch {
		case errors.Is(err, refund.ErrUnsettled):
			return failAPI(http.StatusConflict, 2000, "订单尚未完成费用结算，请结算后再发起独立退保")
		case errors.Is(err, refund.ErrInvoiceActive):
			return failAPI(http.StatusConflict, 2009, "该订单已申请或已开具发票，不支持独立退保")
		case errors.Is(err, refund.ErrInsuranceAlreadyRefunded):
			return failAPI(http.StatusConflict, 2009, "该订单保费已退还或退保正在处理中")
		case errors.Is(err, refund.ErrInsuranceNotEligible):
			return failAPI(http.StatusConflict, 2009, "当前订单未投保、未启动或尚未完成，不可发起单独退保")
		case errors.Is(err, refund.ErrReviewRefundLimit):
			return failAPI(http.StatusConflict, 2009, "存在其他在途退款，当前可退保费额度不足")
		case errors.Is(err, refund.ErrConflict):
			return failAPI(http.StatusConflict, 2009, deviceConflictMsg)
		case errors.Is(err, sql.ErrNoRows):
			return web.Fail(notFoundError())
		default:
			return web.Fail(storageUnavailableError())
		}
	}
	return httpx.OK(r, reply)
}
