package adminapi

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"go.laravel.com/web"

	"wattharbor/internal/domain/card"
	"wattharbor/internal/domain/identity/rbac"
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
	profile, err := s.requirePermission(r, rbac.PermUserRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	items, err := card.ListAdmin(r.Context(), s.db)
	if err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return httpx.OK(r, map[string]any{
		"items":       items,
		"permissions": profile.Permissions,
	})
}

func (s *Service) handleOnlineCardBind(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermOnlineCardManage)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	input, badMsg := decodeStrictJSON[adminOnlineCardBindRequest](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	cardNo := ""
	if input.CardNo != nil {
		cardNo = strings.TrimSpace(*input.CardNo)
	}
	userID, uOK := parseFlexibleDecimalUint64(input.UserID)
	reason, rOK := validCardReason(input.Reason)
	if !card.ValidCardNumber(cardNo) || !uOK || !rOK {
		return httpx.Invalid(r, "请填写32位十进制卡号、用户及核验绑定依据")
	}
	cardID, err := card.AdminBind(r.Context(), s.db, profile.ID, cardNo, userID, reason)
	if err != nil {
		return respondCardError(r, err)
	}
	return httpx.OK(r, map[string]any{"id": cardID})
}

func (s *Service) handleOnlineCardStatus(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermOnlineCardManage)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	cardID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}
	input, badMsg := decodeStrictJSON[adminOnlineCardChangeRequest](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	status := ""
	if input.Status != nil {
		status = *input.Status
	}
	reason, rOK := validCardReason(input.Reason)
	if (status != "active" && status != "lost" && status != "disabled" && status != "unbound") || !rOK {
		return httpx.Invalid(r, "卡状态与依据无效")
	}
	if err := card.AdminChangeStatus(r.Context(), s.db, profile.ID, cardID, status, reason); err != nil {
		return respondCardError(r, err)
	}
	return httpx.OK(r, map[string]any{"id": cardID})
}

func respondCardError(r *web.Request, err error) *web.Response {
	if errors.Is(err, card.ErrCardBound) || errors.Is(err, card.ErrCardUnbound) {
		return httpx.Error(r, http.StatusConflict, 2009, err.Error())
	}
	if mysql.IsUniqueViolation(err) {
		return httpx.Error(r, http.StatusConflict, 2009, "编码已存在，请使用其他编码")
	}
	if errors.Is(err, sql.ErrNoRows) {
		return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	return httpx.Error(r, http.StatusServiceUnavailable, 5003, fmt.Sprintf("数据暂时无法读取或保存，请稍后重试"))
}
