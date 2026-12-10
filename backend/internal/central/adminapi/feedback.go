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
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/httpx"
)

// ==================== 用户评价 ====================

func (s *Service) handleFeedbackList(r *web.Request) *web.Response {
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return failInvalid(err.Error())
	}
	status, _ := paging.QueryFirst(raw, "status")
	keyword, _ := paging.QueryFirst(raw, "keyword")
	if (status != "" && status != "pending" && status != "processed" && status != "closed") ||
		utf8.RuneCountInString(strings.TrimSpace(keyword)) > 128 {
		return failInvalid("关键词过长或状态无效")
	}
	items, total, err := feedback.ListAdmin(r.Context(), s.db, page, status, strings.TrimSpace(keyword))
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

func (s *Service) handleFeedbackReply(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	fbID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}
	input, err := httpx.ValidateStrict[feedback.ReplyRequest](r, r.Limits().Body, true)
	if err != nil {
		return web.Fail(err)
	}
	if !input.Validate() {
		return failInvalid("请填写 1–2000 字回复或关闭反馈")
	}
	err = feedback.ApplyReply(r.Context(), s.db, audit.Actor{
		ID:       profile.ID,
		Username: profile.Username,
		ClientIP: s.clientIP(r),
	}, fbID, httpx.RequestID(r), input)
	if err != nil {
		if errors.Is(err, feedback.ErrConflict) {
			return failAPI(http.StatusConflict, 2009, deviceConflictMsg)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return web.Fail(notFoundError())
		}
		return web.Fail(storageUnavailableError())
	}
	return httpx.OK(r, map[string]bool{"saved": true})
}
