package adminapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.laravel.com/web"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/serviceclient"
)

// vendorItem 描述 Gateway 内网返回的设备厂商记录。
type vendorItem struct {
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

func (v vendorItem) valid() bool {
	return v.ID > 0 &&
		v.VendorCode != "" &&
		v.VendorName != "" &&
		v.AdapterClass != "" &&
		v.Protocol != "" &&
		(v.Status == "enabled" || v.Status == "disabled")
}

type vendorMutationInput struct {
	VendorCode   *string `json:"vendor_code,omitempty"`
	VendorName   *string `json:"vendor_name,omitempty"`
	AdapterClass *string `json:"adapter_class,omitempty"`
	Protocol     *string `json:"protocol,omitempty"`
	Status       *string `json:"status,omitempty"`
}

type vendorPageReply struct {
	Items    []vendorItem `json:"items"`
	Total    int64        `json:"total"`
	Page     uint32       `json:"page"`
	PageSize uint32       `json:"page_size"`
}

type gatewayWire[T any] struct {
	Code    uint16 `json:"code"`
	Message string `json:"message"`
	Data    *T     `json:"data"`
}

type gatewayRemoteError struct {
	unavailable bool
	status      int
	code        uint16
	message     string
}

func (e *gatewayRemoteError) Error() string { return e.message }

func (e *gatewayRemoteError) respond(r *web.Request) *web.Response {
	if e.unavailable {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "厂商服务暂时不可用，请稍后重试")
	}
	return httpx.WebRespond(requestID(r), e.status, e.code, e.message, nil)
}

func (s *Service) handleVendorsList(r *web.Request) *web.Response {
	return s.listVendorsOrOptions(r, false)
}

func (s *Service) handleVendorOptionsList(r *web.Request) *web.Response {
	return s.listVendorsOrOptions(r, true)
}

func (s *Service) listVendorsOrOptions(r *web.Request, options bool) *web.Response {
	perm := rbac.PermVendorRead
	if options {
		perm = rbac.PermDeviceImport
	}
	profile, err := s.requirePermission(r, perm)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return respondBadRequest(r, err.Error())
	}
	keyword, _ := paging.QueryFirst(raw, "keyword")
	status, _ := paging.QueryFirst(raw, "status")
	keywordTrim := strings.TrimSpace(keyword)
	if utf8.RuneCountInString(keywordTrim) > 128 || (status != "" && status != "enabled" && status != "disabled") {
		return respondBadRequest(r, "关键词过长或状态无效")
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if s.gateway == nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "厂商服务暂时不可用，请稍后重试")
	}

	q := url.Values{}
	q.Set("page", strconv.FormatUint(uint64(page.Number), 10))
	q.Set("page_size", strconv.FormatUint(uint64(page.Size), 10))
	q.Set("keyword", keywordTrim)
	if options {
		q.Set("status", "enabled")
	} else {
		q.Set("status", status)
	}
	if vIDs := ds.VendorIDs(); len(vIDs) > 0 {
		parts := make([]string, len(vIDs))
		for i, id := range vIDs {
			parts[i] = strconv.FormatUint(id, 10)
		}
		q.Set("ids", strings.Join(parts, ","))
	}

	reply, remoteErr := callGatewayVendor[vendorPageReply](r.Context(), s.gateway, requestID(r), http.MethodGet, []string{"api", "v1", "internal", "vendors"}, q, nil)
	if remoteErr != nil {
		return remoteErr.respond(r)
	}
	items := reply.Items
	if items == nil {
		items = []vendorItem{}
	}
	if reply.Page == 0 || reply.PageSize < 1 || reply.PageSize > 100 || reply.Total < int64(len(items)) {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "厂商服务暂时不可用，请稍后重试")
	}
	for _, row := range items {
		if !row.valid() || !ds.AllowsVendor(row.ID) || (options && row.Status != "enabled") {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "厂商服务暂时不可用，请稍后重试")
		}
	}

	perms := profile.Permissions
	if len(ds.VendorIDs()) > 0 {
		filtered := make([]string, 0, len(perms))
		for _, p := range perms {
			if p != string(rbac.PermVendorCreate) {
				filtered = append(filtered, p)
			}
		}
		perms = filtered
	}
	return respondOK(r, map[string]any{
		"items":       items,
		"total":       reply.Total,
		"page":        reply.Page,
		"page_size":   reply.PageSize,
		"permissions": perms,
	})
}

func (s *Service) handleVendorDetail(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermVendorRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	vendorID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "ID 必须为正整数")
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if !ds.AllowsVendor(vendorID) {
		return respondWithCode(r, http.StatusNotFound, 1004, "厂商不存在或不在数据范围内")
	}
	if s.gateway == nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "厂商服务暂时不可用，请稍后重试")
	}
	row, remoteErr := getGatewayVendor(r.Context(), s.gateway, requestID(r), vendorID)
	if remoteErr != nil {
		return remoteErr.respond(r)
	}
	return respondOK(r, row)
}

func (s *Service) handleVendorCreate(r *web.Request) *web.Response {
	return s.saveVendor(r, false)
}

func (s *Service) handleVendorUpdate(r *web.Request) *web.Response {
	return s.saveVendor(r, true)
}

func (s *Service) saveVendor(r *web.Request, isUpdate bool) *web.Response {
	perm := rbac.PermVendorCreate
	if isUpdate {
		perm = rbac.PermVendorUpdate
	}
	profile, err := s.requirePermission(r, perm)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	var vendorID uint64
	if isUpdate {
		var ok bool
		vendorID, ok = pathPositiveUint64(r, "id")
		if !ok {
			return respondBadRequest(r, "ID 必须为正整数")
		}
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if isUpdate {
		if !ds.AllowsVendor(vendorID) {
			return respondWithCode(r, http.StatusNotFound, 1004, "厂商不存在或不在数据范围内")
		}
	} else if len(ds.VendorIDs()) > 0 {
		return respondWithCode(r, http.StatusForbidden, 1003, "创建厂商需要不受厂商数据范围限制的账号")
	}

	input, badMsg := decodeStrictJSON[vendorMutationInput](r, true)
	if badMsg != "" {
		return respondBadRequest(r, badMsg)
	}
	if s.gateway == nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "厂商服务暂时不可用，请稍后重试")
	}

	var (
		method = http.MethodPost
		segs   = []string{"api", "v1", "internal", "vendors"}
		action = "create"
		before any
		reqID  = requestID(r)
	)
	if isUpdate {
		orig, remoteErr := getGatewayVendor(r.Context(), s.gateway, reqID, vendorID)
		if remoteErr != nil {
			return remoteErr.respond(r)
		}
		method = http.MethodPut
		segs = []string{"api", "v1", "internal", "vendors", strconv.FormatUint(vendorID, 10)}
		action = "update"
		before = orig
	}

	row, remoteErr := callGatewayVendor[vendorItem](r.Context(), s.gateway, reqID, method, segs, nil, input)
	if remoteErr != nil {
		return remoteErr.respond(r)
	}
	if !row.valid() || (isUpdate && row.ID != vendorID) {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "厂商服务暂时不可用，请稍后重试")
	}

	// Gateway 已提交厂商事务，中央审计落库限时尝试且不影响已确认结果。
	auditCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	ip := s.clientIP(r)
	if tx, err := mysql.BeginReadCommitted(auditCtx, s.db); err == nil {
		if err := audit.Append(auditCtx, tx, audit.Actor{
			ID:       profile.ID,
			Username: profile.Username,
			ClientIP: ip,
		}, audit.Change{
			Module:    "vendor",
			Action:    action,
			TargetID:  row.ID,
			RequestID: reqID,
			Before:    before,
			After:     row,
		}); err == nil {
			_ = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
	}
	return respondOK(r, row)
}

func getGatewayVendor(ctx context.Context, gw *serviceclient.Client, reqID string, vendorID uint64) (*vendorItem, *gatewayRemoteError) {
	segs := []string{"api", "v1", "internal", "vendors", strconv.FormatUint(vendorID, 10)}
	row, remoteErr := callGatewayVendor[vendorItem](ctx, gw, reqID, http.MethodGet, segs, nil, nil)
	if remoteErr != nil {
		return nil, remoteErr
	}
	if !row.valid() || row.ID != vendorID {
		return nil, &gatewayRemoteError{unavailable: true}
	}
	return row, nil
}

func callGatewayVendor[T any](
	ctx context.Context,
	gw *serviceclient.Client,
	reqID string,
	method string,
	segs []string,
	query url.Values,
	body any,
) (*T, *gatewayRemoteError) {
	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, &gatewayRemoteError{unavailable: true}
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := gw.BuildRequest(ctx, method, segs, query, bodyReader)
	if err != nil {
		return nil, &gatewayRemoteError{unavailable: true}
	}
	if reqID != "" {
		req.Header.Set("X-Request-ID", reqID)
	}
	resp, err := gw.Send(req)
	if err != nil {
		return nil, &gatewayRemoteError{unavailable: true}
	}
	defer func() { _ = resp.Body.Close() }()

	const maxBytes = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil || int64(len(raw)) > maxBytes {
		return nil, &gatewayRemoteError{unavailable: true}
	}
	var wire gatewayWire[T]
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, &gatewayRemoteError{unavailable: true}
	}
	if resp.StatusCode == http.StatusOK && wire.Code == 0 && wire.Data != nil {
		return wire.Data, nil
	}
	switch resp.StatusCode {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict:
		if wire.Code != 0 && wire.Message != "" {
			return nil, &gatewayRemoteError{
				status:  resp.StatusCode,
				code:    wire.Code,
				message: wire.Message,
			}
		}
	}
	return nil, &gatewayRemoteError{unavailable: true}
}
