package adminapi

import (
	"log/slog"
	"strings"
	"unicode/utf8"

	"go.laravel.com/web"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/httpx"
)

func (s *Service) handleAuditLogsList(r *web.Request) *web.Response {
	rawQuery := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(rawQuery, 20, 1_000_000)
	if err != nil {
		return failInvalid(err.Error())
	}
	q := func(key string) string {
		val, _ := paging.QueryFirst(rawQuery, key)
		return val
	}
	if utf8.RuneCountInString(strings.TrimSpace(q("keyword"))) > 128 || q("status") != "" {
		return failInvalid("关键词过长或状态无效")
	}
	from, err := dbtime.ParseOptionalRFC3339(q("from"))
	if err != nil {
		return failInvalid(err.Error())
	}
	to, err := dbtime.ParseOptionalRFC3339(q("to"))
	if err != nil {
		return failInvalid(err.Error())
	}

	items, total, err := audit.ListLogs(r.Context(), s.db, page, audit.LogQueryRequest{
		Module:     q("module"),
		Keyword:    strings.TrimSpace(q("keyword")),
		Action:     q("action"),
		Actor:      q("actor"),
		TargetType: q("target_type"),
		From:       from,
		To:         to,
	})
	if err != nil {
		slog.Warn("后台审计读取未完成", "error", err)
		return web.Fail(storageUnavailableError())
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}
