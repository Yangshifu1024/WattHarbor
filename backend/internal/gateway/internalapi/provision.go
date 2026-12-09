package internalapi

import (
	"database/sql"
	"errors"
	"log/slog"
	"strings"

	"go.laravel.com/web"

	"wattharbor/internal/gateway/store"
)

const provisionMaxBodyBytes = 64 << 10

func (h *handler) provisionRequest(r *web.Request) *web.Response {
	var batch struct {
		Devices []store.ProvisionDeviceRequest `json:"devices"`
	}
	if err := decodeJSONBody(r, provisionMaxBodyBytes, &batch, false); err != nil ||
		len(batch.Devices) < 1 || len(batch.Devices) > 100 {
		return badReqResp(r, "invalid device batch")
	}

	seen := make(map[string]struct{}, len(batch.Devices))
	for _, dev := range batch.Devices {
		lower := strings.ToLower(dev.DeviceID)
		if !dev.Valid() {
			return badReqResp(r, "invalid device parameters")
		}
		if _, dup := seen[lower]; dup {
			return badReqResp(r, "invalid device parameters")
		}
		seen[lower] = struct{}{}
	}

	if err := store.ProvisionDevices(r.Context(), h.deps.DB, batch.Devices); err != nil {
		if errors.Is(err, store.ErrProvisionConflict) || errors.Is(err, sql.ErrNoRows) {
			return conflictResp(r, 2009, "设备已存在且参数不同，或厂商无效（dc589 最多 20 路）")
		}
		slog.Warn("设备批量开通失败", "error", err)
		return unavailResp(r, 5003, "设备配置暂时不可用")
	}
	return okResp(r, map[string]any{"provisioned": len(batch.Devices)})
}
