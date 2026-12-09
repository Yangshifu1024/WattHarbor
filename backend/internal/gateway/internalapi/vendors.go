package internalapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	mysqldriver "github.com/go-sql-driver/mysql"
	"go.laravel.com/web"
)

const (
	vendorMaxBodyBytes int64 = 16 << 10
	vendorUnsupported        = "当前网关仅支持 dc589 适配器与 TCP 连接"
	vendorFieldsSQL          = `SELECT id, vendor_code, vendor_name, adapter_class, CAST(protocol AS CHAR) AS protocol,
		CAST(status AS CHAR) AS status, enabled_at, created_at, updated_at FROM vendor`
)

type vendorDTO struct {
	ID           uint64     `json:"id"`
	VendorCode   string     `json:"vendor_code"`
	VendorName   string     `json:"vendor_name"`
	AdapterClass string     `json:"adapter_class"`
	Protocol     string     `json:"protocol"`
	Status       string     `json:"status"`
	EnabledAt    *time.Time `json:"enabled_at"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

type vendorInput struct {
	VendorCode   string `json:"vendor_code"`
	VendorName   string `json:"vendor_name"`
	AdapterClass string `json:"adapter_class"`
	Protocol     string `json:"protocol"`
	Status       string `json:"status"`
}

func (v vendorInput) supported() bool {
	return v.AdapterClass == "dc589" && v.Protocol == "tcp"
}

func parseVendorInput(r *web.Request) (vendorInput, string) {
	var in vendorInput
	if err := decodeJSONBody(r, vendorMaxBodyBytes, &in, true); err != nil {
		return vendorInput{}, "厂商参数无效"
	}
	if len(in.VendorCode) < 1 || len(in.VendorCode) > 64 {
		return vendorInput{}, "厂商编码须为 1–64 个字母、数字、下划线或连字符"
	}
	for i := 0; i < len(in.VendorCode); i++ {
		c := in.VendorCode[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if !ok {
			return vendorInput{}, "厂商编码须为 1–64 个字母、数字、下划线或连字符"
		}
	}
	in.VendorName = strings.TrimSpace(in.VendorName)
	nameLen := runeCount(in.VendorName)
	if nameLen < 1 || nameLen > 128 {
		return vendorInput{}, "厂商名称须为 1–128 个字符"
	}
	for _, ch := range in.VendorName {
		if unicode.IsControl(ch) {
			return vendorInput{}, "厂商名称不能包含控制字符"
		}
	}
	if in.AdapterClass == "" || runeCount(in.AdapterClass) > 256 {
		return vendorInput{}, "请选择厂商适配器"
	}
	if in.Protocol != "tcp" && in.Protocol != "mqtt" && in.Protocol != "hybrid" {
		return vendorInput{}, "连接协议无效"
	}
	if in.Status != "enabled" && in.Status != "disabled" {
		return vendorInput{}, "厂商状态须为 enabled 或 disabled"
	}
	return in, ""
}

func scanVendor(scanner interface{ Scan(dest ...any) error }) (vendorDTO, error) {
	var dto vendorDTO
	var enabledAt sql.NullTime
	var createdAt, updatedAt time.Time
	if err := scanner.Scan(
		&dto.ID, &dto.VendorCode, &dto.VendorName, &dto.AdapterClass, &dto.Protocol,
		&dto.Status, &enabledAt, &createdAt, &updatedAt,
	); err != nil {
		return vendorDTO{}, err
	}
	if enabledAt.Valid {
		t := enabledAt.Time.UTC()
		dto.EnabledAt = &t
	}
	dto.CreatedAt = createdAt.UTC()
	dto.UpdatedAt = updatedAt.UTC()
	return dto, nil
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

	whereSQL := " WHERE deleted_at IS NULL"
	var args []any
	if keyword != "" {
		esc := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(keyword)
		pattern := "%" + esc + "%"
		whereSQL += " AND (vendor_code LIKE ? ESCAPE '!' OR vendor_name LIKE ? ESCAPE '!')"
		args = append(args, pattern, pattern)
	}
	if hasStatus {
		whereSQL += " AND status = ?"
		args = append(args, status)
	}
	if len(ids) > 0 {
		ph := make([]string, len(ids))
		for i, id := range ids {
			ph[i] = "?"
			args = append(args, id)
		}
		whereSQL += fmt.Sprintf(" AND id IN (%s)", strings.Join(ph, ", "))
	}

	var total int64
	if err := h.deps.DB.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM vendor"+whereSQL, args...).Scan(&total); err != nil {
		return h.vendorErr(r, err)
	}

	listArgs := append([]any{}, args...)
	listArgs = append(listArgs, pageSize, (page-1)*pageSize)
	rows, err := h.deps.DB.QueryContext(r.Context(), vendorFieldsSQL+whereSQL+" ORDER BY id DESC LIMIT ? OFFSET ?", listArgs...)
	if err != nil {
		return h.vendorErr(r, err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]vendorDTO, 0)
	for rows.Next() {
		dto, err := scanVendor(rows)
		if err != nil {
			return h.vendorErr(r, err)
		}
		items = append(items, dto)
	}
	if err := rows.Err(); err != nil {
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
	dto, err := scanVendor(h.deps.DB.QueryRowContext(r.Context(), vendorFieldsSQL+" WHERE deleted_at IS NULL AND id = ? LIMIT 1", id))
	if err != nil {
		return h.vendorErr(r, err)
	}
	return okResp(r, dto)
}

func (h *handler) vendorsCreate(r *web.Request) *web.Response {
	in, errMsg := parseVendorInput(r)
	if errMsg != "" {
		return badReqResp(r, errMsg)
	}
	if !in.supported() {
		return badReqResp(r, vendorUnsupported)
	}

	tx, err := h.deps.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return h.vendorErr(r, err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(
		r.Context(),
		`INSERT INTO vendor (vendor_code, vendor_name, adapter_class, protocol, status, enabled_at)
		 VALUES (?, ?, ?, ?, ?, IF(?, UTC_TIMESTAMP(3), NULL))`,
		in.VendorCode, in.VendorName, in.AdapterClass, in.Protocol, in.Status, in.Status == "enabled",
	)
	if err != nil {
		return h.vendorErr(r, err)
	}
	newID, err := res.LastInsertId()
	if err != nil {
		return h.vendorErr(r, err)
	}
	dto, err := lockVendorTx(r.Context(), tx, uint64(newID))
	if err != nil {
		return h.vendorErr(r, err)
	}
	if err := tx.Commit(); err != nil {
		return h.vendorErr(r, err)
	}
	return okResp(r, dto)
}

func (h *handler) vendorsUpdate(r *web.Request) *web.Response {
	id, ok := parseUnsigned(r.PathValue("id"))
	if !ok || id == 0 {
		return badReqResp(r, "厂商 ID 须为正整数")
	}
	in, errMsg := parseVendorInput(r)
	if errMsg != "" {
		return badReqResp(r, errMsg)
	}

	tx, err := h.deps.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return h.vendorErr(r, err)
	}
	defer func() { _ = tx.Rollback() }()

	orig, err := lockVendorTx(r.Context(), tx, id)
	if err != nil {
		return h.vendorErr(r, err)
	}
	if orig.VendorCode != in.VendorCode {
		return conflictResp(r, 2009, "厂商编码创建后不可修改")
	}
	if orig.AdapterClass != in.AdapterClass || orig.Protocol != in.Protocol {
		var refs int64
		if err := tx.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM device WHERE vendor_id = ?`, id).Scan(&refs); err != nil {
			return h.vendorErr(r, err)
		}
		if refs > 0 {
			return conflictResp(r, 2009, "厂商已有设备，适配器和连接协议不可修改")
		}
		if !in.supported() {
			return badReqResp(r, vendorUnsupported)
		}
	}

	if _, err := tx.ExecContext(
		r.Context(),
		`UPDATE vendor SET vendor_name = ?, adapter_class = ?, protocol = ?, status = ?, updated_at = UTC_TIMESTAMP(3),
		 enabled_at = IF(?, UTC_TIMESTAMP(3), enabled_at) WHERE id = ? AND deleted_at IS NULL`,
		in.VendorName, in.AdapterClass, in.Protocol, in.Status,
		in.Status == "enabled" && orig.Status != "enabled", id,
	); err != nil {
		return h.vendorErr(r, err)
	}
	dto, err := lockVendorTx(r.Context(), tx, id)
	if err != nil {
		return h.vendorErr(r, err)
	}
	if err := tx.Commit(); err != nil {
		return h.vendorErr(r, err)
	}
	return okResp(r, dto)
}

func lockVendorTx(ctx context.Context, tx *sql.Tx, id uint64) (vendorDTO, error) {
	return scanVendor(tx.QueryRowContext(ctx, vendorFieldsSQL+" WHERE deleted_at IS NULL AND id = ? LIMIT 1 FOR UPDATE", id))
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

// _ ensures strconv import stays clean when formatting vendor filters if needed.
var _ = strconv.Itoa
