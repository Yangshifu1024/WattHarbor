package adminapi

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"go.laravel.com/web"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/feedback"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/httpx"
)

// ==================== 用户评价 ====================

func (s *Service) handleFeedbackList(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermFeedbackRead); err != nil {
		return respondAuthFailure(r, err)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return httpx.Invalid(r, err.Error())
	}
	status, _ := paging.QueryFirst(raw, "status")
	keyword, _ := paging.QueryFirst(raw, "keyword")
	if (status != "" && status != "pending" && status != "processed" && status != "closed") ||
		utf8.RuneCountInString(strings.TrimSpace(keyword)) > 128 {
		return httpx.Invalid(r, "关键词过长或状态无效")
	}
	items, total, err := feedback.ListAdmin(r.Context(), s.db, page, status)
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

func (s *Service) handleFeedbackReply(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermFeedbackReply)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	fbID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}
	input, badMsg := decodeStrictJSON[feedback.ReplyRequest](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	if !input.Validate() {
		return httpx.Invalid(r, "请填写 1–2000 字回复或关闭反馈")
	}
	err = feedback.ApplyReply(r.Context(), s.db, audit.Actor{
		ID:       profile.ID,
		Username: profile.Username,
		ClientIP: s.clientIP(r),
	}, fbID, httpx.RequestID(r), input)
	if err != nil {
		if errors.Is(err, feedback.ErrConflict) {
			return httpx.Error(r, http.StatusConflict, 2009, deviceConflictMsg)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
		}
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return httpx.OK(r, map[string]bool{"saved": true})
}
