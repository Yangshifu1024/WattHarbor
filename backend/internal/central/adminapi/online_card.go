package adminapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.laravel.com/web"

	"wattharbor/internal/domain/card"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
)

// ==================== 在线卡后台管理 ====================

type adminOnlineCardBindRequest struct {
	CardNo *string         `json:"card_no"`
	UserID json.RawMessage `json:"user_id"`
	Reason *string         `json:"reason"`
}

type adminOnlineCardChangeRequest struct {
	Status *string `json:"status"`
	Reason *string `json:"reason"`
}

func validCardReason(raw *string) (string, bool) {
	if raw == nil {
		return "", false
	}
	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" || utf8.RuneCountInString(*raw) > 500 {
		return "", false
	}
	return *raw, true
}

func (s *Service) handleOnlineCardsList(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	page, filters, badMsg := parseStrictListQuery(r.Request.URL.RawQuery, 20, "card_no", "user_id", "status")
	if badMsg != "" {
		return failInvalid(badMsg)
	}
	status := filters["status"]
	if status != "" && status != "active" && status != "lost" && status != "disabled" && status != "unbound" {
		return failInvalid("在线卡状态无效")
	}
	cardNo := strings.TrimSpace(filters["card_no"])
	if utf8.RuneCountInString(cardNo) > 64 {
		return failInvalid("卡号过长")
	}
	var userID *uint64
	if rawUser := strings.TrimSpace(filters["user_id"]); rawUser != "" {
		parsed, pErr := strconv.ParseUint(rawUser, 10, 64)
		if pErr != nil || parsed == 0 {
			return failInvalid("用户编号必须为正整数")
		}
		userID = &parsed
	}
	items, total, err := card.ListAdmin(r.Context(), s.db, card.AdminListRequest{
		Page:   page,
		CardNo: cardNo,
		UserID: userID,
		Status: status,
	})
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

func (s *Service) handleOnlineCardBind(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	input, err := httpx.ValidateStrict[adminOnlineCardBindRequest](r, r.Limits().Body, true)
	if err != nil {
		return web.Fail(err)
	}
	cardNo := ""
	if input.CardNo != nil {
		cardNo = strings.TrimSpace(*input.CardNo)
	}
	userID, uOK := parseFlexibleDecimalUint64(input.UserID)
	reason, rOK := validCardReason(input.Reason)
	if !card.ValidCardNumber(cardNo) || !uOK || !rOK {
		return failInvalid("请填写32位十进制卡号、用户及核验绑定依据")
	}
	var cardID uint64
	err = s.scopedAdminMutation(r, profile, rbac.PermOnlineCardManage, func(ctx context.Context, current *identity.AdminProfile, _ scope.DataScope) error {
		var err error
		cardID, err = card.AdminBind(ctx, s.db, current.ID, cardNo, userID, reason)
		return err
	})
	if err != nil {
		return respondCardError(r, err)
	}
	return httpx.OK(r, map[string]any{"id": cardID})
}

func (s *Service) handleOnlineCardStatus(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	cardID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}
	input, err := httpx.ValidateStrict[adminOnlineCardChangeRequest](r, r.Limits().Body, true)
	if err != nil {
		return web.Fail(err)
	}
	status := ""
	if input.Status != nil {
		status = *input.Status
	}
	reason, rOK := validCardReason(input.Reason)
	if (status != "active" && status != "lost" && status != "disabled" && status != "unbound") || !rOK {
		return failInvalid("卡状态与依据无效")
	}
	err = s.scopedAdminMutation(r, profile, rbac.PermOnlineCardManage, func(ctx context.Context, current *identity.AdminProfile, _ scope.DataScope) error {
		return card.AdminChangeStatus(ctx, s.db, current.ID, cardID, status, reason)
	})
	if err != nil {
		return respondCardError(r, err)
	}
	return httpx.OK(r, map[string]any{"id": cardID})
}

func respondCardError(_ *web.Request, err error) *web.Response {
	var apiErr *httpx.APIError
	if errors.As(err, &apiErr) {
		return web.Fail(apiErr)
	}
	if errors.Is(err, card.ErrCardBound) || errors.Is(err, card.ErrCardUnbound) {
		return failAPI(http.StatusConflict, 2009, err.Error())
	}
	if mysql.IsUniqueViolation(err) {
		return failAPI(http.StatusConflict, 2009, "编码已存在，请使用其他编码")
	}
	if errors.Is(err, sql.ErrNoRows) {
		return web.Fail(notFoundError())
	}
	return web.Fail(storageUnavailableError())
}
