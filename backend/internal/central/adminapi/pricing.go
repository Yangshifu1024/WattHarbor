package adminapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"database/sql"

	"go.laravel.com/web"

	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/httpx"
)

type pricingPreviewRequest struct {
	Scheme      pricing.Scheme      `json:"scheme"`
	PackageID   uint64              `json:"package_id"`
	Meter       previewMeterRequest `json:"meter"`
	Scenario    string              `json:"scenario"`
	WalletCents int64               `json:"wallet_cents"`
}

type previewMeterRequest struct {
	ReviewRequired bool                   `json:"review_required"`
	StartedAt      *time.Time             `json:"started_at"`
	EndedAt        *time.Time             `json:"ended_at"`
	ChargedWh      uint32                 `json:"charged_wh"`
	ChargedSeconds uint32                 `json:"charged_seconds"`
	Segments       []pricing.MeterSegment `json:"segments"`
}

func (m previewMeterRequest) toPricing() pricing.Meter {
	start := pricing.GoZeroTime()
	if m.StartedAt != nil {
		start = m.StartedAt.UTC()
	}
	end := pricing.GoZeroTime()
	if m.EndedAt != nil {
		end = m.EndedAt.UTC()
	}
	segs := m.Segments
	if segs == nil {
		segs = []pricing.MeterSegment{}
	}
	return pricing.Meter{
		ReviewRequired: m.ReviewRequired,
		StartedAt:      start,
		EndedAt:        end,
		ChargedWh:      m.ChargedWh,
		ChargedSeconds: m.ChargedSeconds,
		Segments:       segs,
	}
}

func validPricingDeviceID(dev string) bool {
	return len(dev) >= 8 && len(dev) <= 32 && validDeviceIDChars(dev)
}

func validPricingPublication(in *pricing.AdminPublicationRequest) bool {
	return validImportUUID(in.RequestID) &&
		in.StationID > 0 &&
		(in.DeviceID == "" || validPricingDeviceID(in.DeviceID)) &&
		((in.TemplateID == 0) != (in.Scheme == nil))
}

// pricingOperator 汇总写操作所需的操作者资料、权限与审计上下文。
func (s *Service) pricingOperator(r *web.Request, profile *identity.AdminProfile, perm rbac.Permission) pricing.AdminOperatorRequest {
	return pricing.AdminOperatorRequest{
		Profile:   profile,
		Perm:      perm,
		ClientIP:  s.clientIP(r),
		RequestID: httpx.RequestID(r),
	}
}

func (s *Service) handlePricingTemplatesList(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermPricingRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	items, err := pricing.ListAdminTemplates(r.Context(), s.db)
	if err != nil {
		return respondPricingError(r, err)
	}
	return httpx.OK(r, map[string]any{
		"items":       items,
		"permissions": profile.Permissions,
	})
}

func (s *Service) handlePricingTemplateCreate(r *web.Request) *web.Response {
	return s.applyPricingTemplate(r, false, http.MethodPost)
}

func (s *Service) handlePricingTemplateUpdate(r *web.Request) *web.Response {
	return s.applyPricingTemplate(r, true, http.MethodPut)
}

func (s *Service) handlePricingTemplateDelete(r *web.Request) *web.Response {
	return s.applyPricingTemplate(r, true, http.MethodDelete)
}

func (s *Service) handlePricingTemplateStatus(r *web.Request) *web.Response {
	return s.applyPricingTemplate(r, true, http.MethodPost)
}

func (s *Service) applyPricingTemplate(r *web.Request, hasID bool, method string) *web.Response {
	perm := rbac.PermPricingRuleCreate
	if hasID {
		perm = rbac.PermPricingRuleUpdate
	}
	profile, err := s.requirePermission(r, perm)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	var targetID uint64
	if hasID {
		var ok bool
		targetID, ok = httpx.PathPositiveUint64(r, "id")
		if !ok {
			return httpx.Invalid(r, "ID 必须为正整数")
		}
	}

	op := s.pricingOperator(r, profile, perm)
	if method == http.MethodPut || !hasID {
		saveIn, badMsg := decodeStrictJSON[pricing.AdminTemplateSaveRequest](r, true)
		if badMsg != "" {
			return httpx.Invalid(r, badMsg)
		}
		saveIn.Scheme.Name = strings.TrimSpace(saveIn.Scheme.Name)
		saveIn.Scheme.Normalize()
		if err := saveIn.Scheme.ValidateInput(); err != nil {
			return httpx.Invalid(r, err.Error())
		}
		id, ver, err := pricing.SaveAdminTemplate(r.Context(), s.db, op, targetID, saveIn)
		if err != nil {
			return respondPricingError(r, err)
		}
		return httpx.OK(r, map[string]any{"id": id, "version": ver})
	}
	statusIn, badMsg := decodeStrictJSON[pricing.AdminTemplateStatusRequest](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	if method != http.MethodDelete && statusIn.Status != "active" && statusIn.Status != "disabled" {
		return httpx.Invalid(r, "状态无效")
	}
	if err := pricing.ChangeAdminTemplateStatus(r.Context(), s.db, op, targetID, statusIn, method == http.MethodDelete); err != nil {
		return respondPricingError(r, err)
	}
	return httpx.OK(r, map[string]any{"id": targetID})
}

func (s *Service) handlePricingPreview(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermPricingRead); err != nil {
		return respondAuthFailure(r, err)
	}
	raw, err := httpx.ReadBoundedBody(r, httpx.DefaultMaxBodyBytes)
	if err != nil {
		return httpx.Invalid(r, "请求内容无效或包含未知字段")
	}
	var in pricingPreviewRequest
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimSpace(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return httpx.Invalid(r, "请求内容无效或包含未知字段")
	}
	res, err := pricing.PreviewCalculate(&in.Scheme, in.PackageID, in.Meter.toPricing(), in.Scenario, in.WalletCents)
	if err != nil {
		return httpx.Invalid(r, err.Error())
	}
	return httpx.OK(r, res)
}

func (s *Service) handleDeviceCapabilities(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermPricingRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	raw := r.Request.URL.RawQuery
	stationID, ok := parseSingleStationQuery(raw)
	if !ok || stationID == nil {
		return httpx.Invalid(r, "station_id 必须为正整数")
	}
	deviceID, _ := paging.QueryFirst(raw, "device_id")
	if !validPricingDeviceID(deviceID) {
		return httpx.Invalid(r, "请选择设备")
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondPricingError(r, err)
	}
	adapter, err := pricing.RequireAdminTarget(r.Context(), s.db, ds, *stationID, deviceID)
	if err != nil {
		return respondPricingError(r, err)
	}
	if adapter == "" {
		return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	caps, err := pricing.ProtocolCapabilitiesForAdapter(adapter)
	if err != nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return httpx.OK(r, map[string]any{
		"protocol_adapter":        adapter,
		"reports_energy":          caps.ReportsEnergy,
		"reports_segmented_power": caps.ReportsSegmentedPower,
		"capabilities":            caps,
	})
}

func (s *Service) handlePricingApply(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermPricingRuleCreate)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	input, badMsg := decodeStrictJSON[pricing.AdminPublicationRequest](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	if !validPricingPublication(&input) {
		return httpx.Invalid(r, "请选择模板或完整方案，并提供请求编号与站点")
	}
	reply, err := pricing.PublishAdminRule(r.Context(), s.db, s.pricingOperator(r, profile, rbac.PermPricingRuleCreate), input)
	if err != nil {
		return respondPricingError(r, err)
	}
	return httpx.OK(r, reply)
}

func (s *Service) handleStationPricingGet(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermPricingRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	stationID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}
	deviceID, _ := paging.QueryFirst(r.Request.URL.RawQuery, "device_id")

	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondPricingError(r, err)
	}
	adapter, err := pricing.RequireAdminTarget(r.Context(), s.db, ds, stationID, deviceID)
	if err != nil {
		return respondPricingError(r, err)
	}
	if deviceID != "" && adapter == "" {
		return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	ver, err := pricing.LatestRuleVersion(r.Context(), s.db, stationID, deviceID)
	if err != nil {
		return respondPricingError(r, err)
	}
	rule, err := pricing.LoadActiveRule(r.Context(), s.db, stationID, deviceID)
	if errors.Is(err, pricing.ErrActiveRuleMissing) {
		return httpx.OK(r, map[string]any{
			"scheme":    nil,
			"version":   ver,
			"inherited": false,
		})
	}
	if errors.Is(err, pricing.ErrActiveRuleInvalid) {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if err != nil {
		return respondPricingError(r, err)
	}
	return httpx.OK(r, map[string]any{
		"scheme":      rule.Scheme,
		"version":     ver,
		"rule_id":     rule.ID,
		"inherited":   deviceID != "" && rule.Device == "",
		"permissions": profile.Permissions,
	})
}

func (s *Service) handleStationPricingInherit(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermPricingRuleUpdate)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	stationID, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}
	input, badMsg := decodeStrictJSON[pricing.AdminInheritanceRequest](r, true)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	if !validPricingDeviceID(input.DeviceID) {
		return httpx.Invalid(r, "请选择设备")
	}
	if err := pricing.InheritAdminStationRule(r.Context(), s.db, s.pricingOperator(r, profile, rbac.PermPricingRuleUpdate), stationID, input); err != nil {
		return respondPricingError(r, err)
	}
	return httpx.OK(r, map[string]bool{"inherited": true})
}

// respondPricingError 将资费用例错误映射为 HTTP 响应；锁定操作者资料失败沿用 respondLockedProfileError。
func respondPricingError(r *web.Request, err error) *web.Response {
	var lockErr *pricing.AdminProfileLockError
	if errors.As(err, &lockErr) {
		return respondLockedProfileError(r, lockErr.Err)
	}
	var conflict *pricing.AdminConflictError
	if errors.As(err, &conflict) {
		return httpx.Error(r, http.StatusConflict, 2009, deviceConflictMsg+conflict.Suffix)
	}
	var forbidden *pricing.AdminForbiddenError
	if errors.As(err, &forbidden) {
		return httpx.Error(r, http.StatusForbidden, 1003, forbidden.Message)
	}
	var coded *codedAccountErr
	if errors.As(err, &coded) {
		return httpx.Error(r, coded.status, coded.code, coded.message)
	}
	if errors.Is(err, identity.ErrCredentials) || errors.Is(err, identity.ErrPermission) || errors.Is(err, identity.ErrLocked) {
		return respondAuthFailure(r, err)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
}
