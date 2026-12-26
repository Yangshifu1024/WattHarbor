package adminapi

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/web"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/device"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
)

const (
	batchConfigSyncConcurrency = 5
	batchConfigSyncTimeout     = 30 * time.Second
	deviceConfigTargetMissing  = "目标设备或模板不存在或无访问权限"
)

func auditConfigStateSnapshot(state device.DeviceConfigStateEntity) map[string]any {
	out := map[string]any{
		"device_id":            state.DeviceID,
		"desired_version":      state.DesiredVersion,
		"sync_status":          state.SyncStatus,
		"source_template_id":   state.SourceTemplateID,
		"source_template_name": state.SourceTemplateName,
	}
	if state.Desired != nil {
		out["desired"] = state.Desired.AuditSnapshot()
	}
	return out
}

func (s *Service) buildDeviceConfigReply(ctx context.Context, dev device.AdminEntity) (device.DeviceConfigReply, error) {
	adapter := dev.ProtocolAdapter
	if adapter == "" {
		adapter = "dc589"
	}
	state, err := device.FindConfigState(ctx, s.db, dev.DeviceID, adapter)
	if err != nil {
		return device.DeviceConfigReply{}, err
	}
	online := false
	if s.gateway != nil {
		if summaries := device.ReadSummaries(ctx, s.gateway, []string{dev.DeviceID}); len(summaries) > 0 {
			if sum, ok := summaries[dev.DeviceID]; ok {
				online = sum.Online
			}
		}
	}
	charging, err := device.HasActiveCharging(ctx, s.db, dev.DeviceID)
	if err != nil {
		return device.DeviceConfigReply{}, err
	}
	return device.DeviceConfigReply{
		DeviceID:                     state.DeviceID,
		ProtocolAdapter:              state.ProtocolAdapter,
		Online:                       online,
		HasChargingPort:              charging,
		DesiredVersion:               state.DesiredVersion,
		Desired:                      state.Desired,
		Defaults:                     device.DefaultDeviceConfigSpec(),
		SourceTemplateID:             state.SourceTemplateID,
		SourceTemplateName:           state.SourceTemplateName,
		ReportedLocal:                state.ReportedLocal,
		ReportedRemovePowerDeciwatts: state.ReportedRemovePowerDeciwatts,
		ReportedAt:                   state.ReportedAt,
		SyncStatus:                   state.SyncStatus,
		LocalSyncStatus:              state.LocalSyncStatus,
		RemovePowerSyncStatus:        state.RemovePowerSyncStatus,
		HeartbeatSyncStatus:          state.HeartbeatSyncStatus,
		SyncedVersion:                state.SyncedVersion,
		LastErrorCode:                state.LastErrorCode,
		LastErrorMsg:                 state.LastErrorMsg,
		LastSyncedAt:                 state.LastSyncedAt,
		UpdatedAt:                    state.UpdatedAt,
	}, nil
}

func (s *Service) handleDeviceConfigGet(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	deviceID := strings.TrimSpace(r.PathValue("id"))
	if deviceID == "" || len(deviceID) > 64 {
		return failInvalid("设备编号无效")
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondDeviceConfigError(r, err)
	}
	dev, err := device.FindAdmin(r.Context(), s.db, deviceID, ds, false)
	if err != nil {
		return respondDeviceConfigError(r, err)
	}
	if dev.ProtocolAdapter != "" && dev.ProtocolAdapter != "dc589" {
		return failInvalid(device.ErrUnsupportedProtocol.Error())
	}
	reply, err := s.buildDeviceConfigReply(r.Context(), dev)
	if err != nil {
		return respondDeviceConfigError(r, err)
	}
	return httpx.OK(r, reply)
}

func (s *Service) handleDeviceConfigSave(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	deviceID := strings.TrimSpace(r.PathValue("id"))
	if deviceID == "" || len(deviceID) > 64 {
		return failInvalid("设备编号无效")
	}
	input, err := httpx.ValidateStrict[device.SaveDeviceConfigRequest](r, r.Limits().Body, true)
	if err != nil {
		return web.Fail(err)
	}
	spec, expectedVersion, bad := input.ParseAndValidate()
	if bad != "" {
		return failInvalid(bad)
	}

	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return respondDeviceConfigError(r, err)
	}
	var dev device.AdminEntity
	err = db.Transaction(mysql.ReadCommitted(txCtx), func(txCtx context.Context) error {
		current, err := identity.LockManagementProfileCtx(txCtx, profile, rbac.PermDeviceOperate)
		if err != nil {
			return lockedProfileError(err)
		}
		ds, err := scope.ReadCtx(txCtx, current.ID)
		if err != nil {
			return err
		}
		row, err := device.FindAdminCtx(txCtx, deviceID, ds, true)
		if err != nil {
			return err
		}
		dsLocked, err := scope.LockCtx(txCtx, current.ID)
		if err != nil {
			return err
		}
		if !dsLocked.AllowsDevice(row.StationID, row.VendorID) {
			return notFoundError()
		}
		if row.ProtocolAdapter != "" && row.ProtocolAdapter != "dc589" {
			return httpx.NewError(http.StatusBadRequest, 1005, device.ErrUnsupportedProtocol.Error())
		}
		if row.Status == "retired" {
			return httpx.NewError(http.StatusConflict, 2009, deviceConflictMsg)
		}

		var (
			tplID   *uint64
			tplName *string
		)
		if input.SourceTemplateID != nil && *input.SourceTemplateID > 0 {
			tpl, err := device.FindConfigTemplateCtx(txCtx, *input.SourceTemplateID, false)
			if err != nil {
				return err
			}
			id := tpl.ID
			name := tpl.Name
			tplID = &id
			tplName = &name
		}

		before, after, err := device.SaveDesiredConfigCtx(
			txCtx, current.ID, row.DeviceID, "dc589", spec, expectedVersion, tplID, tplName,
		)
		if err != nil {
			return err
		}
		if err := audit.AppendCtx(txCtx, audit.Actor{
			ID:       current.ID,
			Username: current.Username,
			ClientIP: s.clientIP(r),
		}, audit.Change{
			Module:    "device",
			Action:    "device.config.update",
			TargetID:  row.ID,
			RequestID: httpx.RequestID(r),
			Before:    auditConfigStateSnapshot(before),
			After:     auditConfigStateSnapshot(after),
		}); err != nil {
			return err
		}
		dev = row
		return nil
	})
	if err != nil {
		return respondDeviceConfigError(r, err)
	}

	if s.gateway != nil {
		if _, serr := device.TriggerConfigSync(r.Context(), s.gateway, dev.DeviceID, false); serr != nil {
			slog.Warn("保存期望配置后触发 Gateway 同步失败，已保留待同步状态", "device", dev.DeviceID, "error", serr)
		}
	}
	reply, err := s.buildDeviceConfigReply(r.Context(), dev)
	if err != nil {
		return respondDeviceConfigError(r, err)
	}
	return httpx.OK(r, reply)
}

func (s *Service) handleDeviceConfigReadLive(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	deviceID := strings.TrimSpace(r.PathValue("id"))
	if deviceID == "" || len(deviceID) > 64 {
		return failInvalid("设备编号无效")
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondDeviceConfigError(r, err)
	}
	dev, err := device.FindAdmin(r.Context(), s.db, deviceID, ds, false)
	if err != nil {
		return respondDeviceConfigError(r, err)
	}
	if dev.ProtocolAdapter != "" && dev.ProtocolAdapter != "dc589" {
		return failInvalid(device.ErrUnsupportedProtocol.Error())
	}
	if _, err := device.ReadLiveConfig(r.Context(), s.gateway, dev.DeviceID); err != nil {
		return respondDeviceConfigError(r, err)
	}
	reply, err := s.buildDeviceConfigReply(r.Context(), dev)
	if err != nil {
		return respondDeviceConfigError(r, err)
	}
	return httpx.OK(r, reply)
}

func (s *Service) handleDeviceConfigRetry(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	deviceID := strings.TrimSpace(r.PathValue("id"))
	if deviceID == "" || len(deviceID) > 64 {
		return failInvalid("设备编号无效")
	}
	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return respondDeviceConfigError(r, err)
	}
	var dev device.AdminEntity
	err = db.Transaction(mysql.ReadCommitted(txCtx), func(txCtx context.Context) error {
		current, err := identity.LockManagementProfileCtx(txCtx, profile, rbac.PermDeviceOperate)
		if err != nil {
			return lockedProfileError(err)
		}
		ds, err := scope.ReadCtx(txCtx, current.ID)
		if err != nil {
			return err
		}
		row, err := device.FindAdminCtx(txCtx, deviceID, ds, true)
		if err != nil {
			return err
		}
		dsLocked, err := scope.LockCtx(txCtx, current.ID)
		if err != nil {
			return err
		}
		if !dsLocked.AllowsDevice(row.StationID, row.VendorID) {
			return notFoundError()
		}
		if row.ProtocolAdapter != "" && row.ProtocolAdapter != "dc589" {
			return httpx.NewError(http.StatusBadRequest, 1005, device.ErrUnsupportedProtocol.Error())
		}
		after, err := device.ResetConfigSyncPendingCtx(txCtx, current.ID, row.DeviceID, "dc589")
		if err != nil {
			if errors.Is(err, device.ErrInvalidConfig) {
				return httpx.NewError(http.StatusBadRequest, 1005, "设备尚未保存期望参数，无法重试下发")
			}
			return err
		}
		if err := audit.AppendCtx(txCtx, audit.Actor{
			ID:       current.ID,
			Username: current.Username,
			ClientIP: s.clientIP(r),
		}, audit.Change{
			Module:    "device",
			Action:    "device.config.retry",
			TargetID:  row.ID,
			RequestID: httpx.RequestID(r),
			After:     auditConfigStateSnapshot(after),
		}); err != nil {
			return err
		}
		dev = row
		return nil
	})
	if err != nil {
		return respondDeviceConfigError(r, err)
	}

	if s.gateway == nil {
		return respondDeviceConfigError(r, &device.GatewayServiceError{
			HTTPStatus: http.StatusServiceUnavailable,
			Code:       5003,
			Message:    "设备网关未配置，无法执行重试下发",
		})
	}
	if _, serr := device.TriggerConfigSync(r.Context(), s.gateway, dev.DeviceID, true); serr != nil {
		slog.Warn("手动重试下发设备参数时 Gateway 同步失败", "device", dev.DeviceID, "error", serr)
		return respondDeviceConfigError(r, serr)
	}
	reply, err := s.buildDeviceConfigReply(r.Context(), dev)
	if err != nil {
		return respondDeviceConfigError(r, err)
	}
	return httpx.OK(r, reply)
}

func (s *Service) appendRemoteControlAudit(
	r *web.Request,
	actor *identity.AdminProfile,
	dev device.AdminEntity,
	actionName string,
	useNewUpgradeID bool,
	upgradeID string,
	accepted bool,
	reason string,
) {
	if actor == nil || dev.ID == 0 {
		return
	}
	after := map[string]any{
		"device_id":          dev.DeviceID,
		"action":             actionName,
		"use_new_upgrade_id": useNewUpgradeID,
		"upgrade_id":         upgradeID,
		"accepted":           accepted,
	}
	if reason != "" {
		after["reason"] = reason
	}
	auditBaseCtx, auditCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer auditCancel()
	auditTxCtx, aerr := mysql.EnsureContext(auditBaseCtx, s.db)
	if aerr == nil {
		aerr = db.Transaction(mysql.ReadCommitted(auditTxCtx), func(txCtx context.Context) error {
			return audit.AppendCtx(txCtx, audit.Actor{
				ID:       actor.ID,
				Username: actor.Username,
				ClientIP: s.clientIP(r),
			}, audit.Change{
				Module:    "device",
				Action:    "device.remote_control",
				TargetID:  dev.ID,
				RequestID: httpx.RequestID(r),
				After:     after,
			})
		})
	}
	if aerr != nil {
		slog.Error("记录设备远程控制审计日志失败",
			"request_id", httpx.RequestID(r),
			"actor_id", actor.ID,
			"device_id", dev.DeviceID,
			"action", actionName,
			"accepted", accepted,
			"error", aerr,
		)
	}
}

func (s *Service) handleDeviceRemoteControl(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	deviceID := strings.TrimSpace(r.PathValue("id"))
	if deviceID == "" || len(deviceID) > 64 {
		return failInvalid("设备编号无效")
	}
	input, err := httpx.ValidateStrict[device.DeviceRemoteControlRequest](r, r.Limits().Body, true)
	if err != nil {
		return web.Fail(err)
	}
	cmd, actionName, bad := input.ParseCommand()
	if bad != "" {
		return failInvalid(bad)
	}

	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return respondDeviceConfigError(r, err)
	}
	var dev device.AdminEntity
	var actor *identity.AdminProfile
	err = db.Transaction(mysql.ReadCommitted(txCtx), func(txCtx context.Context) error {
		current, err := identity.LockManagementProfileCtx(txCtx, profile, rbac.PermDeviceOperate)
		if err != nil {
			return lockedProfileError(err)
		}
		ds, err := scope.ReadCtx(txCtx, current.ID)
		if err != nil {
			return err
		}
		row, err := device.FindAdminCtx(txCtx, deviceID, ds, false)
		if err != nil {
			return err
		}
		dsLocked, err := scope.LockCtx(txCtx, current.ID)
		if err != nil {
			return err
		}
		if !dsLocked.AllowsDevice(row.StationID, row.VendorID) {
			return notFoundError()
		}
		dev = row
		actor = current
		if row.ProtocolAdapter != "" && row.ProtocolAdapter != "dc589" {
			return httpx.NewError(http.StatusBadRequest, 1005, device.ErrUnsupportedProtocol.Error())
		}
		if row.Status == "retired" {
			return httpx.NewError(http.StatusConflict, 2009, deviceConflictMsg)
		}
		charging, err := device.HasActiveChargingCtx(txCtx, row.DeviceID)
		if err != nil {
			return err
		}
		if charging {
			return device.ErrDeviceCharging
		}
		return nil
	})
	if err != nil {
		if actor != nil && dev.ID > 0 {
			s.appendRemoteControlAudit(r, actor, dev, actionName, cmd.UseNewUpgradeID, cmd.UpgradeID, false, err.Error())
		}
		return respondDeviceConfigError(r, err)
	}

	reply, err := device.TriggerRemoteControl(r.Context(), s.gateway, dev.DeviceID, cmd)
	if err != nil {
		s.appendRemoteControlAudit(r, actor, dev, actionName, cmd.UseNewUpgradeID, cmd.UpgradeID, false, err.Error())
		return respondDeviceConfigError(r, err)
	}

	s.appendRemoteControlAudit(r, actor, dev, actionName, cmd.UseNewUpgradeID, cmd.UpgradeID, reply.Accepted, "")
	return httpx.OK(r, reply)
}

func formatBatchSyncError(err error) (online bool, msg string) {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true, "批量同步已超时，已保留待同步状态，请稍后重试或等待设备重连自动补发"
	}
	var gwErr *device.GatewayServiceError
	if errors.As(err, &gwErr) {
		if gwErr.HTTPStatus == http.StatusConflict && gwErr.Code == 2001 {
			return false, "设备当前离线，已保存期望参数并记为待同步"
		}
		if gwErr.Message != "" {
			return true, gwErr.Message
		}
		return true, "设备网关同步异常，已保留待同步状态，请稍后重试"
	}
	return true, "同步请求异常，已保留待同步状态，请稍后重试"
}

func (s *Service) handleDeviceBatchConfig(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	input, err := httpx.ValidateStrict[device.BatchApplyConfigRequest](r, r.Limits().Body, true)
	if err != nil {
		return web.Fail(err)
	}
	if bad := input.ValidateTargetsAndSource(); bad != "" {
		return failInvalid(bad)
	}

	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return respondDeviceConfigError(r, err)
	}
	var (
		targets []device.AdminEntity
		tplID   *uint64
		tplName *string
	)
	err = db.Transaction(mysql.ReadCommitted(txCtx), func(txCtx context.Context) error {
		current, err := identity.LockManagementProfileCtx(txCtx, profile, rbac.PermDeviceOperate)
		if err != nil {
			return lockedProfileError(err)
		}
		ds, err := scope.ReadCtx(txCtx, current.ID)
		if err != nil {
			return err
		}
		var spec device.DeviceConfigSpec
		if input.TemplateID != nil && *input.TemplateID > 0 {
			tpl, err := device.FindConfigTemplateCtx(txCtx, *input.TemplateID, false)
			if err != nil {
				return err
			}
			if err := tpl.Config.Validate(); err != nil {
				return err
			}
			spec = tpl.Config
			id := tpl.ID
			name := tpl.Name
			tplID = &id
			tplName = &name
		} else {
			spec = *input.Config
		}

		rows, err := device.ResolveBatchTargetDevicesCtx(txCtx, ds, input.DeviceIDs, input.StationID)
		if err != nil {
			return err
		}
		dsLocked, err := scope.LockCtx(txCtx, current.ID)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if !dsLocked.AllowsDevice(row.StationID, row.VendorID) {
				return notFoundError()
			}
		}
		if err := device.BatchSaveDesiredConfigCtx(txCtx, current.ID, rows, spec, tplID, tplName); err != nil {
			return err
		}
		ids := make([]string, len(rows))
		for i, row := range rows {
			ids[i] = row.DeviceID
		}
		if err := audit.AppendCtx(txCtx, audit.Actor{
			ID:       current.ID,
			Username: current.Username,
			ClientIP: s.clientIP(r),
		}, audit.Change{
			Module:    "device",
			Action:    "device.config.batch_apply",
			TargetID:  rows[0].ID,
			RequestID: httpx.RequestID(r),
			After: map[string]any{
				"device_ids":           ids,
				"station_id":           input.StationID,
				"source_template_id":   tplID,
				"source_template_name": tplName,
				"config":               spec.AuditSnapshot(),
			},
		}); err != nil {
			return err
		}
		targets = rows
		return nil
	})
	if err != nil {
		return respondDeviceConfigError(r, err)
	}

	targetIDs := make([]string, len(targets))
	for i, d := range targets {
		targetIDs[i] = d.DeviceID
	}
	var summaries map[string]device.Summary
	if s.gateway != nil {
		summaries = device.ReadSummaries(r.Context(), s.gateway, targetIDs)
	}

	outcomes := make([]device.BatchApplyDeviceOutcome, len(targets))
	jobs := make(chan int, len(targets))
	for idx := range targets {
		if sum, ok := summaries[targets[idx].DeviceID]; ok && sum.Online {
			jobs <- idx
		} else {
			outcomes[idx] = device.BatchApplyDeviceOutcome{
				DeviceID:   targets[idx].DeviceID,
				Online:     false,
				SyncStatus: "pending",
			}
		}
	}
	close(jobs)

	workerCount := batchConfigSyncConcurrency
	if len(targets) < workerCount {
		workerCount = len(targets)
	}
	syncBudgetCtx, syncBudgetCancel := context.WithTimeout(r.Context(), batchConfigSyncTimeout)
	defer syncBudgetCancel()
	var wg sync.WaitGroup
	for w := 0; w < workerCount; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				devID := targets[idx].DeviceID
				if syncBudgetCtx.Err() != nil {
					msg := "批量同步已达单次超时上限，已保留待同步状态"
					outcomes[idx] = device.BatchApplyDeviceOutcome{
						DeviceID:   devID,
						Online:     true,
						SyncStatus: "pending",
						ErrorMsg:   &msg,
					}
					continue
				}
				syncRes, serr := device.TriggerConfigSync(syncBudgetCtx, s.gateway, devID, false)
				if serr != nil {
					online, msg := formatBatchSyncError(serr)
					outcomes[idx] = device.BatchApplyDeviceOutcome{
						DeviceID:   devID,
						Online:     online,
						SyncStatus: "pending",
						ErrorMsg:   &msg,
					}
					continue
				}
				outcomes[idx] = device.BatchApplyDeviceOutcome{
					DeviceID:   devID,
					Online:     syncRes.Online,
					SyncStatus: syncRes.SyncStatus,
					ErrorMsg:   syncRes.LastErrorMsg,
				}
			}
		}()
	}
	wg.Wait()

	reply := device.BatchApplyConfigReply{
		Total:              len(outcomes),
		SourceTemplateID:   tplID,
		SourceTemplateName: tplName,
		Items:              outcomes,
	}
	for _, item := range outcomes {
		switch item.SyncStatus {
		case "synced":
			reply.SyncedCount++
		case "failed":
			reply.FailedCount++
		default:
			reply.PendingCount++
		}
	}
	return httpx.OK(r, reply)
}

func (s *Service) handleDeviceParamTemplatesList(r *web.Request) *web.Response {
	if _, _, err := s.currentAuth(r); err != nil {
		return respondAuthFailure(r, err)
	}
	page, filters, bad := parseStrictListQuery(r.Request.URL.RawQuery, 20, "keyword")
	if bad != "" {
		return failInvalid(bad)
	}
	keyword := strings.TrimSpace(filters["keyword"])
	if len([]rune(keyword)) > 64 {
		return failInvalid("关键词最多 64 个字符")
	}
	items, total, err := device.ListConfigTemplates(r.Context(), s.db, page, keyword)
	if err != nil {
		return respondDeviceConfigError(r, err)
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleDeviceParamTemplateDetail(r *web.Request) *web.Response {
	if _, _, err := s.currentAuth(r); err != nil {
		return respondAuthFailure(r, err)
	}
	id, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("模板 ID 必须为正整数")
	}
	tpl, err := device.FindConfigTemplate(r.Context(), s.db, id)
	if err != nil {
		return respondDeviceConfigError(r, err)
	}
	return httpx.OK(r, tpl)
}

func (s *Service) handleDeviceParamTemplateCreate(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	input, err := httpx.ValidateStrict[device.SaveConfigTemplateRequest](r, r.Limits().Body, true)
	if err != nil {
		return web.Fail(err)
	}
	name, desc, spec, _, bad := input.ParseAndValidate(false)
	if bad != "" {
		return failInvalid(bad)
	}

	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return respondDeviceConfigError(r, err)
	}
	var created device.ConfigTemplateEntity
	err = db.Transaction(mysql.ReadCommitted(txCtx), func(txCtx context.Context) error {
		current, err := identity.LockManagementProfileCtx(txCtx, profile, rbac.PermDeviceOperate)
		if err != nil {
			return lockedProfileError(err)
		}
		tpl, err := device.CreateConfigTemplateCtx(txCtx, current.ID, name, desc, spec)
		if err != nil {
			return err
		}
		if err := audit.AppendCtx(txCtx, audit.Actor{
			ID:       current.ID,
			Username: current.Username,
			ClientIP: s.clientIP(r),
		}, audit.Change{
			Module:    "device",
			Action:    "device.param_template.create",
			TargetID:  tpl.ID,
			RequestID: httpx.RequestID(r),
			After:     tpl.AuditSnapshot(),
		}); err != nil {
			return err
		}
		created = tpl
		return nil
	})
	if err != nil {
		return respondDeviceConfigError(r, err)
	}
	return httpx.OK(r, created)
}

func (s *Service) handleDeviceParamTemplateUpdate(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	id, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("模板 ID 必须为正整数")
	}
	input, err := httpx.ValidateStrict[device.SaveConfigTemplateRequest](r, r.Limits().Body, true)
	if err != nil {
		return web.Fail(err)
	}
	name, desc, spec, expectedAt, bad := input.ParseAndValidate(true)
	if bad != "" {
		return failInvalid(bad)
	}

	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return respondDeviceConfigError(r, err)
	}
	var updated device.ConfigTemplateEntity
	err = db.Transaction(mysql.ReadCommitted(txCtx), func(txCtx context.Context) error {
		current, err := identity.LockManagementProfileCtx(txCtx, profile, rbac.PermDeviceOperate)
		if err != nil {
			return lockedProfileError(err)
		}
		before, after, err := device.UpdateConfigTemplateCtx(txCtx, current.ID, id, name, desc, spec, *expectedAt)
		if err != nil {
			return err
		}
		if err := audit.AppendCtx(txCtx, audit.Actor{
			ID:       current.ID,
			Username: current.Username,
			ClientIP: s.clientIP(r),
		}, audit.Change{
			Module:    "device",
			Action:    "device.param_template.update",
			TargetID:  after.ID,
			RequestID: httpx.RequestID(r),
			Before:    before.AuditSnapshot(),
			After:     after.AuditSnapshot(),
		}); err != nil {
			return err
		}
		updated = after
		return nil
	})
	if err != nil {
		return respondDeviceConfigError(r, err)
	}
	return httpx.OK(r, updated)
}

func (s *Service) handleDeviceParamTemplateDelete(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	id, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("模板 ID 必须为正整数")
	}
	txCtx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return respondDeviceConfigError(r, err)
	}
	err = db.Transaction(mysql.ReadCommitted(txCtx), func(txCtx context.Context) error {
		current, err := identity.LockManagementProfileCtx(txCtx, profile, rbac.PermDeviceOperate)
		if err != nil {
			return lockedProfileError(err)
		}
		before, err := device.DeleteConfigTemplateCtx(txCtx, current.ID, id)
		if err != nil {
			return err
		}
		return audit.AppendCtx(txCtx, audit.Actor{
			ID:       current.ID,
			Username: current.Username,
			ClientIP: s.clientIP(r),
		}, audit.Change{
			Module:    "device",
			Action:    "device.param_template.delete",
			TargetID:  before.ID,
			RequestID: httpx.RequestID(r),
			Before:    before.AuditSnapshot(),
		})
	})
	if err != nil {
		return respondDeviceConfigError(r, err)
	}
	return httpx.OK(r, map[string]any{"deleted": true, "id": id})
}

func respondDeviceConfigError(_ *web.Request, err error) *web.Response {
	var apiErr *httpx.APIError
	if errors.As(err, &apiErr) {
		return web.Fail(apiErr)
	}
	var gwErr *device.GatewayServiceError
	if errors.As(err, &gwErr) {
		gwCodeOrDefault := func(fallback uint16) uint16 {
			if gwErr.Code > 0 && gwErr.Code <= math.MaxUint16 {
				return uint16(gwErr.Code)
			}
			return fallback
		}
		switch gwErr.HTTPStatus {
		case http.StatusConflict:
			return failAPI(http.StatusConflict, gwCodeOrDefault(2009), gwErr.Error())
		case http.StatusBadRequest:
			return failAPI(http.StatusBadRequest, gwCodeOrDefault(1005), gwErr.Error())
		case http.StatusNotFound:
			return failAPI(http.StatusNotFound, gwCodeOrDefault(1004), gwErr.Error())
		case http.StatusServiceUnavailable:
			return failAPI(http.StatusServiceUnavailable, gwCodeOrDefault(5003), gwErr.Error())
		case http.StatusGatewayTimeout:
			return failAPI(http.StatusGatewayTimeout, gwCodeOrDefault(5002), gwErr.Error())
		default:
			if gwErr.HTTPStatus >= 400 && gwErr.HTTPStatus < 500 {
				return failAPI(gwErr.HTTPStatus, gwCodeOrDefault(1005), gwErr.Error())
			}
			return failAPI(http.StatusBadGateway, gwCodeOrDefault(5001), gwErr.Error())
		}
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return web.Fail(httpx.NewError(http.StatusNotFound, 1004, deviceConfigTargetMissing))
	case errors.Is(err, device.ErrInvalidConfig), errors.Is(err, device.ErrUnsupportedProtocol):
		return failInvalid(err.Error())
	case errors.Is(err, device.ErrConfigVersionConflict),
		errors.Is(err, device.ErrTemplateNameConflict),
		errors.Is(err, device.ErrDeviceCharging):
		return failAPI(http.StatusConflict, 2009, err.Error())
	case errors.Is(err, device.ErrDeviceOffline):
		return failAPI(http.StatusConflict, 2001, err.Error())
	default:
		return web.Fail(storageUnavailableError())
	}
}
