package adminapi

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"go.laravel.com/web"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/fault"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/httpx"
)

// ==================== 报修工单 ====================

func parseFaultQueryParams(raw string, history bool) (paging.Page, string, string) {
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return paging.Page{}, "", err.Error()
	}
	status, _ := paging.QueryFirst(raw, "status")
	keyword, _ := paging.QueryFirst(raw, "keyword")
	allowed := status == "" || (!history && (status == "open" || status == "dispatched" || status == "fixed" || status == "closed"))
	if !allowed || utf8.RuneCountInString(strings.TrimSpace(keyword)) > 128 {
		return paging.Page{}, "", "关键词过长或状态无效"
	}
	if page.Number > 100_000 {
		if history {
			return paging.Page{}, "", "分页或报修编号无效"
		}
		return paging.Page{}, "", "分页或报修状态无效"
	}
	return page, status, ""
}

func (s *Service) handleFaultsList(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermFaultRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	page, status, badMsg := parseFaultQueryParams(r.Request.URL.RawQuery, false)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	items, total, err := fault.ListAdmin(r.Context(), s.db, profile.ID, page, status)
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

func (s *Service) handleFaultHistory(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermFaultRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	reportID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}
	page, _, badMsg := parseFaultQueryParams(r.Request.URL.RawQuery, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	items, total, err := fault.HistoryAdmin(r.Context(), s.db, profile.ID, reportID, page)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
		}
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleFaultDispatch(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermFaultDispatch)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	reportID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}
	input, badMsg := decodeStrictJSON[fault.DispatchRequest](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	err = fault.DispatchApply(r.Context(), s.db, audit.Actor{
		ID:       profile.ID,
		Username: profile.Username,
		ClientIP: s.clientIP(r),
	}, reportID, httpx.RequestID(r), input)
	if err != nil {
		return respondFaultError(r, err)
	}
	return httpx.OK(r, map[string]any{"assigned_to": input.AssignedTo, "status": "dispatched"})
}

func (s *Service) handleFaultResolve(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermFaultResolve)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	reportID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}
	input, badMsg := decodeStrictJSON[fault.ResolutionRequest](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	err = fault.ResolveApply(r.Context(), s.db, audit.Actor{
		ID:       profile.ID,
		Username: profile.Username,
		ClientIP: s.clientIP(r),
	}, reportID, httpx.RequestID(r), input)
	if err != nil {
		return respondFaultError(r, err)
	}
	return httpx.OK(r, map[string]any{"status": input.Status})
}

func respondFaultError(r *web.Request, err error) *web.Response {
	var inErr fault.InputErr
	if errors.As(err, &inErr) {
		return httpx.Invalid(r, inErr.Error())
	}
	if errors.Is(err, fault.ErrConflict) {
		return httpx.Error(r, http.StatusConflict, 2009, deviceConflictMsg)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
}
