package internalapi

import (
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"unicode"

	mysqldriver "github.com/go-sql-driver/mysql"
	"go.laravel.com/web"

	"wattharbor/internal/gateway/store"
)

const (
	vendorMaxBodyBytes int64 = 16 << 10
	vendorUnsupported        = "当前网关仅支持 dc589 适配器与 TCP 连接"
)

func parseVendorRequest(r *web.Request) (store.VendorRequest, string) {
	var in store.VendorRequest
	if err := decodeJSONBody(r, vendorMaxBodyBytes, &in, true); err != nil {
		return store.VendorRequest{}, "厂商参数无效"
	}
	if len(in.VendorCode) < 1 || len(in.VendorCode) > 64 {
		return store.VendorRequest{}, "厂商编码须为 1–64 个字母、数字、下划线或连字符"
	}
	for i := 0; i < len(in.VendorCode); i++ {
		c := in.VendorCode[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if !ok {
			return store.VendorRequest{}, "厂商编码须为 1–64 个字母、数字、下划线或连字符"
		}
	}
	in.VendorName = strings.TrimSpace(in.VendorName)
	nameLen := runeCount(in.VendorName)
	if nameLen < 1 || nameLen > 128 {
		return store.VendorRequest{}, "厂商名称须为 1–128 个字符"
	}
	for _, ch := range in.VendorName {
		if unicode.IsControl(ch) {
			return store.VendorRequest{}, "厂商名称不能包含控制字符"
		}
	}
	if in.AdapterClass == "" || runeCount(in.AdapterClass) > 256 {
		return store.VendorRequest{}, "请选择厂商适配器"
	}
	if in.Protocol != "tcp" && in.Protocol != "mqtt" && in.Protocol != "hybrid" {
		return store.VendorRequest{}, "连接协议无效"
	}
	if in.Status != "enabled" && in.Status != "disabled" {
		return store.VendorRequest{}, "厂商状态须为 enabled 或 disabled"
	}
	return in, ""
}

func (h *handler) vendorsList(r *web.Request) *web.Response {
	params := parseQueryParams(r.URL.RawQuery)
	const missingMsg = "分页参数无效：page ≥ 1，page_size 为 1–100"
	pageSize := uint64(20)
	if raw, ok := params.first("page_size"); ok {
		v, okNum := parseUnsigned(raw)
		if !okNum || v < 1 || v > 100 {
			return badReqResp(r, missingMsg)
		}
		pageSize = v
	}
	page := uint64(1)
	if raw, ok := params.first("page"); ok {
		v, okNum := parseUnsigned(raw)
		if !okNum || v < 1 || v > 1_000_000 {
			return badReqResp(r, missingMsg)
		}
		page = v
	}
	keywordRaw, _ := params.first("keyword")
	keyword := strings.TrimSpace(keywordRaw)
	status, hasStatus := params.first("status")
	if hasStatus && status == "" {
		hasStatus = false
	}
	if runeCount(keyword) > 128 || (hasStatus && status != "enabled" && status != "disabled") {
		return badReqResp(r, "关键词过长或状态无效")
	}

	var ids []uint64
	if text, ok := params.first("ids"); ok {
		parts := strings.Split(text, ",")
		if len(parts) > 500 {
			return badReqResp(r, "厂商 ID 筛选最多 500 项")
		}
		for _, part := range parts {
			v, okNum := parseUnsigned(part)
			if !okNum || v == 0 {
				return badReqResp(r, "厂商 ID 须为正整数")
			}
			ids = append(ids, v)
		}
		slices.Sort(ids)
		ids = slices.Compact(ids)
	}

	if !hasStatus {
		status = ""
	}
	items, total, err := store.ListVendors(r.Context(), h.deps.DB, store.VendorListRequest{
		Keyword:  keyword,
		Status:   status,
		IDs:      ids,
		Page:     page,
		PageSize: pageSize,
	})
	if err != nil {
		return h.vendorErr(r, err)
	}
	return okResp(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page,
		"page_size": pageSize,
	})
}

func (h *handler) vendorsGet(r *web.Request) *web.Response {
	id, ok := parseUnsigned(r.PathValue("id"))
	if !ok || id == 0 {
		return badReqResp(r, "厂商 ID 须为正整数")
	}
	dto, err := store.VendorByID(r.Context(), h.deps.DB, id)
	if err != nil {
		return h.vendorErr(r, err)
	}
	return okResp(r, dto)
}

func (h *handler) vendorsCreate(r *web.Request) *web.Response {
	in, errMsg := parseVendorRequest(r)
	if errMsg != "" {
		return badReqResp(r, errMsg)
	}
	if !in.Supported() {
		return badReqResp(r, vendorUnsupported)
	}

	dto, err := store.CreateVendor(r.Context(), h.deps.DB, in)
	if err != nil {
		return h.vendorErr(r, err)
	}
	return okResp(r, dto)
}

func (h *handler) vendorsUpdate(r *web.Request) *web.Response {
	id, ok := parseUnsigned(r.PathValue("id"))
	if !ok || id == 0 {
		return badReqResp(r, "厂商 ID 须为正整数")
	}
	in, errMsg := parseVendorRequest(r)
	if errMsg != "" {
		return badReqResp(r, errMsg)
	}

	dto, err := store.UpdateVendor(r.Context(), h.deps.DB, id, in)
	switch {
	case errors.Is(err, store.ErrVendorCodeImmutable):
		return conflictResp(r, 2009, "厂商编码创建后不可修改")
	case errors.Is(err, store.ErrVendorInUse):
		return conflictResp(r, 2009, "厂商已有设备，适配器和连接协议不可修改")
	case errors.Is(err, store.ErrVendorUnsupported):
		return badReqResp(r, vendorUnsupported)
	case err != nil:
		return h.vendorErr(r, err)
	}
	return okResp(r, dto)
}

func (h *handler) vendorErr(r *web.Request, err error) *web.Response {
	if errors.Is(err, sql.ErrNoRows) {
		return notFoundResp(r, "厂商不存在")
	}
	var me *mysqldriver.MySQLError
	if errors.As(err, &me) && me.Number == 1062 {
		return conflictResp(r, 2009, "厂商编码已存在")
	}
	slog.Warn("厂商数据操作失败", "error", err)
	return unavailResp(r, 5003, "厂商管理暂时不可用")
}
