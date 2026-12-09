package adminapi

import (
	"database/sql"
	"errors"
	"strings"
	"unicode/utf8"

	"go.laravel.com/web"

	"wattharbor/internal/domain/customer"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/httpx"
)

// ==================== 终端用户列表与详情（充值分页） ====================

func (s *Service) handleEndUsersList(r *web.Request) *web.Response {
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
	keywordRaw, _ := paging.QueryFirst(raw, "keyword")
	keyword := strings.TrimSpace(keywordRaw)
	if utf8.RuneCountInString(keyword) > 128 || (status != "" && status != "active" && status != "frozen") {
		return failInvalid("关键词过长或状态无效")
	}
	items, total, err := customer.ListAdminEndUsers(r.Context(), s.db, page, status, keyword)
	if err != nil {
		return web.Fail(storageUnavailableError())
	}
	return httpx.OK(r, map[string]any{
		"items":       items,
		"total":       total,
		"page":        page.Number,
		"page_size":   page.Size,
		"permissions": profile.Permissions,
	})
}

func (s *Service) handleEndUserDetail(r *web.Request) *web.Response {
	userID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}
	detail, err := customer.LoadAdminEndUserDetail(r.Context(), s.db, userID)
	if errors.Is(err, sql.ErrNoRows) {
		return web.Fail(notFoundError())
	}
	if err != nil {
		return web.Fail(storageUnavailableError())
	}
	return httpx.OK(r, detail)
}

func parseStrictPageOnly(raw string) (paging.Page, string) {
	if strings.ContainsRune(raw, ';') {
		return paging.Page{}, "查询参数格式无效"
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] == '%' {
			if i+2 >= len(raw) || !isHexDigit(raw[i+1]) || !isHexDigit(raw[i+2]) {
				return paging.Page{}, "查询参数格式无效"
			}
		}
	}
	if raw != "" {
		hasPage, hasSize := false, false
		for _, pair := range strings.Split(raw, "&") {
			if pair == "" {
				continue
			}
			k, v, hasEq := strings.Cut(pair, "=")
			if !hasEq || v == "" {
				return paging.Page{}, "仅支持单值 page 和 page_size 分页参数"
			}
			switch k {
			case "page":
				if hasPage {
					return paging.Page{}, "仅支持单值 page 和 page_size 分页参数"
				}
				hasPage = true
			case "page_size":
				if hasSize {
					return paging.Page{}, "仅支持单值 page 和 page_size 分页参数"
				}
				hasSize = true
			default:
				return paging.Page{}, "仅支持单值 page 和 page_size 分页参数"
			}
		}
	}
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return paging.Page{}, err.Error()
	}
	return page, ""
}

func isHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func (s *Service) handleEndUserRecharges(r *web.Request) *web.Response {
	userID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}
	page, badMsg := parseStrictPageOnly(r.Request.URL.RawQuery)
	if badMsg != "" {
		return failInvalid(badMsg)
	}
	items, total, err := customer.ListAdminRecharges(r.Context(), s.db, userID, page)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return web.Fail(notFoundError())
		}
		return web.Fail(storageUnavailableError())
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}
