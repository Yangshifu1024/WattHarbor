package adminapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.laravel.com/web"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

const activeRuleSQL = `status = 'active' AND deleted_at IS NULL
 AND (effective_from IS NULL OR effective_from <= UTC_TIMESTAMP(3))
 AND (effective_to IS NULL OR effective_to > UTC_TIMESTAMP(3))`

type pricingTemplateItem struct {
	ID      uint64         `json:"id"`
	Version uint32         `json:"version"`
	Status  string         `json:"status"`
	Scheme  pricing.Scheme `json:"scheme"`
}

type pricingTemplateSaveInput struct {
	Scheme          pricing.Scheme `json:"scheme"`
	ExpectedVersion uint32         `json:"expected_version"`
}

type pricingTemplateStatusInput struct {
	ExpectedVersion uint32 `json:"expected_version"`
	Status          string `json:"status"`
}

type pricingPublicationInput struct {
	RequestID       string          `json:"request_id"`
	StationID       uint64          `json:"station_id"`
	DeviceID        string          `json:"device_id"`
	TemplateID      uint64          `json:"template_id"`
	TemplateVersion uint32          `json:"template_version"`
	ExpectedVersion uint32          `json:"expected_version"`
	Scheme          *pricing.Scheme `json:"scheme,omitempty"`
}

type pricingPublicationReply struct {
	ID       uint64 `json:"id"`
	Version  uint32 `json:"version"`
	Replayed bool   `json:"replayed"`
}

type pricingInheritanceInput struct {
	DeviceID        string `json:"device_id"`
	ExpectedVersion uint32 `json:"expected_version"`
}

type pricingPreviewInput struct {
	Scheme      pricing.Scheme `json:"scheme"`
	PackageID   uint64         `json:"package_id"`
	Meter       previewMeterIn `json:"meter"`
	Scenario    string         `json:"scenario"`
	WalletCents int64          `json:"wallet_cents"`
}

type previewMeterIn struct {
	ReviewRequired bool                   `json:"review_required"`
	StartedAt      *time.Time             `json:"started_at"`
	EndedAt        *time.Time             `json:"ended_at"`
	ChargedWh      uint32                 `json:"charged_wh"`
	ChargedSeconds uint32                 `json:"charged_seconds"`
	Segments       []pricing.MeterSegment `json:"segments"`
}

func (m previewMeterIn) toPricing() pricing.Meter {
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

func (in *pricingPublicationInput) valid() bool {
	return validImportUUID(in.RequestID) &&
		in.StationID > 0 &&
		(in.DeviceID == "" || validPricingDeviceID(in.DeviceID)) &&
		((in.TemplateID == 0) != (in.Scheme == nil))
}

func (s *Service) handlePricingTemplatesList(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermPricingRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	rows, err := s.db.QueryContext(
		r.Context(),
		"SELECT id, version, CAST(status AS CHAR) AS status, spec_json FROM pricing_template WHERE deleted_at IS NULL ORDER BY id DESC",
	)
	if err != nil {
		return respondPricingError(r, err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]pricingTemplateItem, 0)
	for rows.Next() {
		var id uint64
		var ver uint32
		var status, specRaw string
		if err := rows.Scan(&id, &ver, &status, &specRaw); err != nil {
			return respondPricingError(r, err)
		}
		var env struct {
			Scheme *pricing.Scheme `json:"scheme"`
		}
		if json.Unmarshal([]byte(specRaw), &env) != nil || env.Scheme == nil {
			continue
		}
		items = append(items, pricingTemplateItem{
			ID:      id,
			Version: ver,
			Status:  status,
			Scheme:  *env.Scheme,
		})
	}
	if err := rows.Err(); err != nil {
		return respondPricingError(r, err)
	}
	return respondOK(r, map[string]any{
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
		targetID, ok = pathPositiveUint64(r, "id")
		if !ok {
			return respondBadRequest(r, "ID 必须为正整数")
		}
	}

	var (
		saveIn   pricingTemplateSaveInput
		statusIn pricingTemplateStatusInput
		isStatus = hasID && method != http.MethodPut
	)
	if !isStatus {
		var badMsg string
		saveIn, badMsg = decodeStrictJSON[pricingTemplateSaveInput](r, true)
		if badMsg != "" {
			return respondBadRequest(r, badMsg)
		}
		saveIn.Scheme.Name = strings.TrimSpace(saveIn.Scheme.Name)
		saveIn.Scheme.Normalize()
		if err := saveIn.Scheme.ValidateInput(); err != nil {
			return respondBadRequest(r, err.Error())
		}
	} else {
		var badMsg string
		statusIn, badMsg = decodeStrictJSON[pricingTemplateStatusInput](r, true)
		if badMsg != "" {
			return respondBadRequest(r, badMsg)
		}
		if method != http.MethodDelete && statusIn.Status != "active" && statusIn.Status != "disabled" {
			return respondBadRequest(r, "状态无效")
		}
	}

	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return respondPricingError(r, err)
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(r.Context(), tx, profile, perm)
	if err != nil {
		return respondLockedProfileError(r, err)
	}
	actor := audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: s.clientIP(r),
	}

	expectedVer := saveIn.ExpectedVersion
	if isStatus {
		expectedVer = statusIn.ExpectedVersion
	}

	var before any
	var nextVer uint32 = 1
	if targetID == 0 {
		before = map[string]any{
			"ID": 0, "Name": "", "Remark": "", "SpecJSON": nil, "DisplayJSON": nil, "Status": "", "Version": 0,
		}
	} else {
		before, nextVer, err = lockTemplateForUpdate(r.Context(), tx, targetID, expectedVer)
		if err != nil {
			return respondPricingError(r, err)
		}
	}

	var action string
	var after any
	var reply any
	if !isStatus {
		spec, err := pricing.FirstPackageSpec(&saveIn.Scheme)
		if err != nil {
			return respondWithCode(r, http.StatusConflict, 2009, deviceConflictMsg)
		}
		dispRaw, err := json.Marshal(saveIn.Scheme.Display)
		if err != nil {
			return respondPricingError(r, err)
		}
		if targetID == 0 {
			res, err := tx.ExecContext(
				r.Context(),
				"INSERT INTO pricing_template (name, remark, spec_json, display_json, version) VALUES (?, ?, ?, ?, ?)",
				saveIn.Scheme.Name, saveIn.Scheme.Remark, spec, string(dispRaw), nextVer,
			)
			if err != nil {
				return respondPricingError(r, err)
			}
			lastID, err := res.LastInsertId()
			if err != nil {
				return respondPricingError(r, err)
			}
			targetID = uint64(lastID)
		} else {
			if _, err := tx.ExecContext(
				r.Context(),
				"UPDATE pricing_template SET name = ?, remark = ?, spec_json = ?, display_json = ?, version = ? WHERE id = ?",
				saveIn.Scheme.Name, saveIn.Scheme.Remark, spec, string(dispRaw), nextVer, targetID,
			); err != nil {
				return respondPricingError(r, err)
			}
		}
		action = "charging_scheme.save"
		after = saveIn.Scheme
		reply = map[string]any{"id": targetID, "version": nextVer}
	} else {
		remove := method == http.MethodDelete
		nextStatus := statusIn.Status
		if remove {
			nextStatus = "disabled"
		}
		if _, err := tx.ExecContext(
			r.Context(),
			"UPDATE pricing_template SET status = ?, version = ?, deleted_at = IF(?, UTC_TIMESTAMP(3), deleted_at) WHERE id = ?",
			nextStatus, nextVer, remove, targetID,
		); err != nil {
			return respondPricingError(r, err)
		}
		action = "charging_scheme.status"
		after = statusIn
		reply = map[string]any{"id": targetID}
	}

	if err := audit.Append(r.Context(), tx, actor, audit.Change{
		Module:    "pricing_template",
		Action:    action,
		TargetID:  targetID,
		RequestID: requestID(r),
		Before:    before,
		After:     after,
	}); err != nil {
		return respondPricingError(r, err)
	}
	if err := tx.Commit(); err != nil {
		return respondPricingError(r, err)
	}
	return respondOK(r, reply)
}

func lockTemplateForUpdate(ctx context.Context, tx *sql.Tx, id uint64, expected uint32) (map[string]any, uint32, error) {
	var name, remark, specRaw, dispRaw, status string
	var ver uint32
	if err := tx.QueryRowContext(
		ctx,
		`SELECT name, remark, CAST(spec_json AS CHAR), CAST(display_json AS CHAR),
		 CAST(status AS CHAR), version FROM pricing_template WHERE id = ? AND deleted_at IS NULL FOR UPDATE`,
		id,
	).Scan(&name, &remark, &specRaw, &dispRaw, &status, &ver); err != nil {
		return nil, 0, err
	}
	if ver != expected {
		return nil, 0, &codedAccountErr{status: http.StatusConflict, code: 2009, message: deviceConflictMsg}
	}
	next := ver + 1
	if next < ver {
		return nil, 0, &codedAccountErr{status: http.StatusConflict, code: 2009, message: deviceConflictMsg}
	}
	return map[string]any{
		"ID":          id,
		"Name":        name,
		"Remark":      remark,
		"SpecJSON":    base64.StdEncoding.EncodeToString([]byte(specRaw)),
		"DisplayJSON": base64.StdEncoding.EncodeToString([]byte(dispRaw)),
		"Status":      status,
		"Version":     ver,
	}, next, nil
}

func (s *Service) handlePricingPreview(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermPricingRead); err != nil {
		return respondAuthFailure(r, err)
	}
	raw, err := readBoundedBody(r, defaultMaxBodyBytes)
	if err != nil {
		return respondBadRequest(r, "请求内容无效或包含未知字段")
	}
	var in pricingPreviewInput
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimSpace(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return respondBadRequest(r, "请求内容无效或包含未知字段")
	}
	res, err := pricing.PreviewCalculate(&in.Scheme, in.PackageID, in.Meter.toPricing(), in.Scenario, in.WalletCents)
	if err != nil {
		return respondBadRequest(r, err.Error())
	}
	return respondOK(r, res)
}

func (s *Service) handleDeviceCapabilities(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermPricingRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	raw := r.Request.URL.RawQuery
	stationID, ok := parseSingleStationQuery(raw)
	if !ok || stationID == nil {
		return respondBadRequest(r, "station_id 必须为正整数")
	}
	deviceID, _ := paging.QueryFirst(raw, "device_id")
	if !validPricingDeviceID(deviceID) {
		return respondBadRequest(r, "请选择设备")
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondPricingError(r, err)
	}
	adapter, err := requirePricingTarget(r.Context(), s.db, ds, *stationID, deviceID)
	if err != nil {
		return respondPricingError(r, err)
	}
	if adapter == "" {
		return respondWithCode(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	caps, err := pricing.ProtocolCapabilitiesForAdapter(adapter)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return respondOK(r, map[string]any{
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
	input, badMsg := decodeStrictJSON[pricingPublicationInput](r, true)
	if badMsg != "" {
		return respondBadRequest(r, badMsg)
	}
	if !input.valid() {
		return respondBadRequest(r, "请选择模板或完整方案，并提供请求编号与站点")
	}

	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return respondPricingError(r, err)
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(r.Context(), tx, profile, rbac.PermPricingRuleCreate)
	if err != nil {
		return respondLockedProfileError(r, err)
	}
	dsRead, err := scope.Read(r.Context(), tx, current.ID)
	if err != nil {
		return respondPricingError(r, err)
	}
	if _, err := requirePricingTarget(r.Context(), tx, dsRead, input.StationID, input.DeviceID); err != nil {
		return respondPricingError(r, err)
	}
	var lockedStation uint64
	if err := tx.QueryRowContext(r.Context(), "SELECT id FROM station WHERE id = ? AND deleted_at IS NULL FOR UPDATE", input.StationID).Scan(&lockedStation); err != nil {
		return respondPricingError(r, err)
	}
	dsLocked, err := scope.Lock(r.Context(), tx, current.ID)
	if err != nil {
		return respondPricingError(r, err)
	}
	if _, err := requirePricingTarget(r.Context(), tx, dsLocked, input.StationID, input.DeviceID); err != nil {
		return respondPricingError(r, err)
	}

	canonical, err := pricing.GoJSON(input)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	sum := sha256.Sum256([]byte(canonical))
	hashHex := hex.EncodeToString(sum[:])

	var priorActor, priorRule uint64
	var priorHash string
	var priorVer uint32
	err = tx.QueryRowContext(
		r.Context(),
		"SELECT actor_id, payload_hash, rule_id, version FROM pricing_publication WHERE request_id = ?",
		input.RequestID,
	).Scan(&priorActor, &priorHash, &priorRule, &priorVer)
	if err == nil {
		if priorActor != current.ID || priorHash != hashHex {
			return respondWithCode(r, http.StatusConflict, 2009, deviceConflictMsg)
		}
		if err := tx.Commit(); err != nil {
			return respondPricingError(r, err)
		}
		return respondOK(r, pricingPublicationReply{ID: priorRule, Version: priorVer, Replayed: true})
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return respondPricingError(r, err)
	}

	var scheme pricing.Scheme
	if input.Scheme != nil {
		scheme = *input.Scheme
	} else {
		var tplVer uint32
		var specRaw string
		if err := tx.QueryRowContext(
			r.Context(),
			"SELECT version, spec_json FROM pricing_template WHERE id = ? AND status = 'active' AND deleted_at IS NULL FOR SHARE",
			input.TemplateID,
		).Scan(&tplVer, &specRaw); err != nil {
			return respondPricingError(r, err)
		}
		if tplVer != input.TemplateVersion {
			return respondWithCode(r, http.StatusConflict, 2009, deviceConflictMsg)
		}
		var env struct {
			Scheme *pricing.Scheme `json:"scheme"`
		}
		if json.Unmarshal([]byte(specRaw), &env) != nil || env.Scheme == nil {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
		}
		scheme = *env.Scheme
	}
	scheme.Normalize()
	if err := scheme.ValidateInput(); err != nil {
		return respondWithCode(r, http.StatusConflict, 2009, deviceConflictMsg+": "+err.Error())
	}
	if err := checkStationRuleAdapters(r.Context(), tx, input.StationID, input.DeviceID); err != nil {
		return respondPricingError(r, err)
	}
	ver, err := latestPricingVersion(r.Context(), tx, input.StationID, input.DeviceID)
	if err != nil {
		return respondPricingError(r, err)
	}
	if ver != input.ExpectedVersion {
		return respondWithCode(r, http.StatusConflict, 2009, deviceConflictMsg)
	}
	nextVer := ver + 1
	if nextVer < ver {
		return respondWithCode(r, http.StatusConflict, 2009, deviceConflictMsg)
	}
	snapshot, err := pricing.FirstPackageSpec(&scheme)
	if err != nil {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if err := disableActivePricingRules(r.Context(), tx, input.StationID, input.DeviceID); err != nil {
		return respondPricingError(r, err)
	}

	res, err := tx.ExecContext(
		r.Context(),
		`INSERT INTO pricing_rule (name, station_id, device_id, template_id, spec_json, channel, version, status)
		 VALUES (?, ?, NULLIF(?, ''), NULLIF(?, 0), ?, 'default', ?, 'active')`,
		scheme.Name, input.StationID, input.DeviceID, input.TemplateID, snapshot, nextVer,
	)
	if err != nil {
		return respondPricingError(r, err)
	}
	ruleID, err := res.LastInsertId()
	if err != nil {
		return respondPricingError(r, err)
	}
	if _, err := tx.ExecContext(
		r.Context(),
		"INSERT INTO pricing_publication (request_id, actor_id, payload_hash, rule_id, version) VALUES (?, ?, ?, ?, ?)",
		input.RequestID, current.ID, hashHex, ruleID, nextVer,
	); err != nil {
		if mysql.IsUniqueViolation(err) {
			return respondWithCode(r, http.StatusConflict, 2009, deviceConflictMsg)
		}
		return respondPricingError(r, err)
	}
	if err := audit.Append(r.Context(), tx, audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: s.clientIP(r),
	}, audit.Change{
		Module:    "pricing_rule",
		Action:    "charging_scheme.apply",
		TargetID:  uint64(ruleID),
		RequestID: requestID(r),
		Before:    nil,
		After: map[string]any{
			"name":        scheme.Name,
			"station_id":  input.StationID,
			"device_id":   input.DeviceID,
			"template_id": input.TemplateID,
			"spec_json":   snapshot,
			"channel":     "default",
			"version":     nextVer,
			"status":      "active",
		},
	}); err != nil {
		return respondPricingError(r, err)
	}
	if err := tx.Commit(); err != nil {
		return respondPricingError(r, err)
	}
	return respondOK(r, pricingPublicationReply{ID: uint64(ruleID), Version: nextVer, Replayed: false})
}

func (s *Service) handleStationPricingGet(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermPricingRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	stationID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "ID 必须为正整数")
	}
	deviceID, _ := paging.QueryFirst(r.Request.URL.RawQuery, "device_id")

	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondPricingError(r, err)
	}
	adapter, err := requirePricingTarget(r.Context(), s.db, ds, stationID, deviceID)
	if err != nil {
		return respondPricingError(r, err)
	}
	if deviceID != "" && adapter == "" {
		return respondWithCode(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	ver, err := latestPricingVersion(r.Context(), s.db, stationID, deviceID)
	if err != nil {
		return respondPricingError(r, err)
	}
	rule, err := pricing.LoadActiveRule(r.Context(), s.db, stationID, deviceID)
	if errors.Is(err, pricing.ErrActiveRuleMissing) {
		return respondOK(r, map[string]any{
			"scheme":    nil,
			"version":   ver,
			"inherited": false,
		})
	}
	if errors.Is(err, pricing.ErrActiveRuleInvalid) {
		return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	if err != nil {
		return respondPricingError(r, err)
	}
	return respondOK(r, map[string]any{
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
	stationID, ok := pathPositiveUint64(r, "id")
	if !ok {
		return respondBadRequest(r, "ID 必须为正整数")
	}
	input, badMsg := decodeStrictJSON[pricingInheritanceInput](r, true)
	if badMsg != "" {
		return respondBadRequest(r, badMsg)
	}
	if !validPricingDeviceID(input.DeviceID) {
		return respondBadRequest(r, "请选择设备")
	}

	tx, err := mysql.BeginReadCommitted(r.Context(), s.db)
	if err != nil {
		return respondPricingError(r, err)
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(r.Context(), tx, profile, rbac.PermPricingRuleUpdate)
	if err != nil {
		return respondLockedProfileError(r, err)
	}
	dsRead, err := scope.Read(r.Context(), tx, current.ID)
	if err != nil {
		return respondPricingError(r, err)
	}
	if _, err := requirePricingTarget(r.Context(), tx, dsRead, stationID, input.DeviceID); err != nil {
		return respondPricingError(r, err)
	}
	var lockedStation uint64
	if err := tx.QueryRowContext(r.Context(), "SELECT id FROM station WHERE id = ? AND deleted_at IS NULL FOR UPDATE", stationID).Scan(&lockedStation); err != nil {
		return respondPricingError(r, err)
	}
	dsLocked, err := scope.Lock(r.Context(), tx, current.ID)
	if err != nil {
		return respondPricingError(r, err)
	}
	if _, err := requirePricingTarget(r.Context(), tx, dsLocked, stationID, input.DeviceID); err != nil {
		return respondPricingError(r, err)
	}
	if _, err := pricing.LoadActiveRule(r.Context(), tx, stationID, ""); err != nil {
		if errors.Is(err, pricing.ErrActiveRuleMissing) || errors.Is(err, pricing.ErrActiveRuleInvalid) {
			return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
		}
		return respondPricingError(r, err)
	}
	if err := checkStationRuleAdapters(r.Context(), tx, stationID, input.DeviceID); err != nil {
		return respondPricingError(r, err)
	}
	ver, err := latestPricingVersion(r.Context(), tx, stationID, input.DeviceID)
	if err != nil {
		return respondPricingError(r, err)
	}
	if ver != input.ExpectedVersion {
		return respondWithCode(r, http.StatusConflict, 2009, deviceConflictMsg)
	}
	if err := disableActivePricingRules(r.Context(), tx, stationID, input.DeviceID); err != nil {
		return respondPricingError(r, err)
	}
	if err := audit.Append(r.Context(), tx, audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: s.clientIP(r),
	}, audit.Change{
		Module:    "station",
		Action:    "charging_scheme.inherit",
		TargetID:  stationID,
		RequestID: requestID(r),
		Before:    nil,
		After:     input,
	}); err != nil {
		return respondPricingError(r, err)
	}
	if err := tx.Commit(); err != nil {
		return respondPricingError(r, err)
	}
	return respondOK(r, map[string]bool{"inherited": true})
}

func requirePricingTarget(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, ds scope.DataScope, stationID uint64, deviceID string) (string, error) {
	if !ds.AllowsStation(stationID) {
		return "", &codedAccountErr{status: http.StatusForbidden, code: 1003, message: "该站点不在您的数据范围内"}
	}
	if deviceID == "" {
		if len(ds.VendorIDs()) == 0 {
			return "", nil
		}
		return "", &codedAccountErr{status: http.StatusForbidden, code: 1003, message: "厂商数据范围受限，不能修改整站默认配置"}
	}
	var vendorID sql.NullInt64
	var adapter string
	err := q.QueryRowContext(
		ctx,
		"SELECT vendor_id, protocol_adapter FROM device_meta WHERE station_id = ? AND live_device_id = ?",
		stationID, deviceID,
	).Scan(&vendorID, &adapter)
	if errors.Is(err, sql.ErrNoRows) {
		if len(ds.VendorIDs()) > 0 {
			return "", sql.ErrNoRows
		}
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if len(ds.VendorIDs()) > 0 {
		if !vendorID.Valid || !ds.AllowsVendor(uint64(vendorID.Int64)) {
			return "", &codedAccountErr{status: http.StatusForbidden, code: 1003, message: "该设备厂商不在您的数据范围内"}
		}
	}
	return adapter, nil
}

func latestPricingVersion(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, stationID uint64, deviceID string) (uint32, error) {
	var ver uint32
	err := q.QueryRowContext(
		ctx,
		"SELECT version FROM pricing_rule WHERE station_id = ? AND device_id <=> NULLIF(?, '') ORDER BY version DESC, id DESC LIMIT 1",
		stationID, deviceID,
	).Scan(&ver)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return ver, err
}

func disableActivePricingRules(ctx context.Context, tx *sql.Tx, stationID uint64, deviceID string) error {
	rows, err := tx.QueryContext(
		ctx,
		"SELECT id FROM pricing_rule WHERE station_id = ? AND device_id <=> NULLIF(?, '') AND status = 'active' ORDER BY id",
		stationID, deviceID,
	)
	if err != nil {
		return err
	}
	var ids []uint64
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, "UPDATE pricing_rule SET status = 'disabled' WHERE id = ? AND status = 'active'", id); err != nil {
			return err
		}
	}
	return nil
}

func checkStationRuleAdapters(ctx context.Context, tx *sql.Tx, stationID uint64, deviceID string) error {
	query := "SELECT d.device_id, d.protocol_adapter FROM device_meta d WHERE d.deleted_at IS NULL AND d.station_id = ?"
	args := []any{stationID}
	if deviceID == "" {
		query += " AND d.device_id NOT IN (SELECT device_id FROM pricing_rule WHERE station_id = ? AND device_id IS NOT NULL AND " + activeRuleSQL + ")"
		args = append(args, stationID)
	} else {
		query += " AND d.live_device_id = ?"
		args = append(args, deviceID)
	}
	query += " ORDER BY d.id FOR SHARE OF d"
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	type devAdapter struct {
		id      string
		adapter string
	}
	var list []devAdapter
	for rows.Next() {
		var item devAdapter
		if err := rows.Scan(&item.id, &item.adapter); err != nil {
			return err
		}
		list = append(list, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if deviceID != "" && len(list) == 0 {
		return &codedAccountErr{status: http.StatusConflict, code: 2009, message: deviceConflictMsg + ": record not found"}
	}
	for _, item := range list {
		if _, err := pricing.ProtocolCapabilitiesForAdapter(item.adapter); err != nil {
			return &codedAccountErr{status: http.StatusConflict, code: 2009, message: fmt.Sprintf("%s: 设备%s：%s", deviceConflictMsg, item.id, err.Error())}
		}
	}
	return nil
}

func respondPricingError(r *web.Request, err error) *web.Response {
	var coded *codedAccountErr
	if errors.As(err, &coded) {
		return respondWithCode(r, coded.status, coded.code, coded.message)
	}
	if errors.Is(err, identity.ErrCredentials) || errors.Is(err, identity.ErrPermission) || errors.Is(err, identity.ErrLocked) {
		return respondAuthFailure(r, err)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return respondWithCode(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	return respondWithCode(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
}
