// Package internalapi 注册并实现 Gateway 受控内网（:8082）的全部 `/api/v1/internal/*` 业务接口。
package internalapi

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/routing"
	"go.laravel.com/web"

	"wattharbor/internal/gateway/centralclient"
	"wattharbor/internal/gateway/ops"
	"wattharbor/internal/gateway/session"
	"wattharbor/internal/gateway/store"
	"wattharbor/internal/platform/diagnostics"
	platformhttp "wattharbor/internal/platform/httpx"
)

const defaultBodyLimit int64 = 2 << 20

// Deps 汇总 Gateway 内部 HTTP 路由依赖的核心组件。
type Deps struct {
	DB           *sql.DB
	Latest       *store.LatestSamples
	Registry     *session.Registry
	Central      *centralclient.Client
	Scanners     *diagnostics.Scanners
	OfflineGrace time.Duration
	Now          func() time.Time
}

// RegisterRoutes 在受 X-Service-Token 中间件保护的路由器上挂载 Gateway 全部内部接口。
func RegisterRoutes(internal *routing.Router, deps Deps) {
	h := &handler{deps: deps}

	internal.Get("/diagnostics", h.diagnostics)
	internal.Get("/charge-orders/{order_no}/process", h.processGet)
	internal.Get("/charge-orders/{order_no}/curve", h.curveGet)
	internal.Get("/devices/{device_id}/charging-samples", h.evidenceSingle)
	internal.Post("/charging-evidence", h.evidenceBatch)
	internal.Get("/end-events", h.endEventsList)
	internal.Get("/start-results", h.syncList)
	internal.Get("/card-events", h.cardsList)
	internal.Post("/card-events/decide-begin", h.cardsBegin)
	internal.Post("/card-events/decide-finish", h.cardsFinish)
	internal.Post("/card-events/advance", h.cardsAdvance)
	internal.Post("/cards/reply", h.cardsReply)
	internal.Get("/ports/resolve", h.cardsPort)
	internal.Post("/charge-orders/start", h.startRequest)
	internal.Post("/charge-orders/stop", h.stopRequest)
	internal.Post("/charge-orders/{order_no}/compensate", h.compensateRequest)
	internal.Post("/start-results/mark-reported", h.syncMark)
	internal.Get("/charge-commands/by-order/{order_id}", h.syncByOrder)
	internal.Post("/sync-deliveries/defer", h.syncDefer)
	internal.Post("/charge-end-deliveries/freeze", h.settlementFreeze).
		Limits(web.Limits{Body: 24 << 20})
	internal.Post("/device-events/mark-processed", h.settlementMark)
	internal.Post("/ports/release", h.settlementRelease)
	internal.Get("/devices/{device_id}/meter-samples", h.endEventsMeter)
	internal.Get("/scan/resolve", h.statusScan)
	internal.Get("/device-summaries", h.statusSummaries)
	internal.Get("/online-devices", h.onlineDevices)
	internal.Get("/device-offline-status", h.offlineStatus)
	internal.Post("/devices/provision", h.provisionRequest).
		Limits(web.Limits{Body: 64 << 10})
	internal.Get("/vendors", h.vendorsList)
	internal.Post("/vendors", h.vendorsCreate).
		Limits(web.Limits{Body: 16 << 10})
	internal.Get("/vendors/{id}", h.vendorsGet)
	internal.Put("/vendors/{id}", h.vendorsUpdate).
		Limits(web.Limits{Body: 16 << 10})
	internal.Get("/device-sessions", h.sessionsList)
	internal.Get("/device-faults", h.faultsList)
	internal.Post("/device-faults/mark-processed", h.faultsMark)
	internal.Get("/devices/{device_id}/latest-heartbeat", h.faultsLatest)
	internal.Post("/device-sessions/cleanup-idle", h.sessionsCleanup)
	internal.Post("/devices/{device_id}/config/read", h.deviceConfigRead)
	internal.Post("/devices/{device_id}/config/sync", h.deviceConfigSync)
	internal.Post("/devices/{device_id}/remote-control", h.deviceRemoteControl)
}

type handler struct {
	deps Deps
}

func (h *handler) diagnostics(r *web.Request) *web.Response {
	return okResp(r, ops.Diagnostics(r.Context(), h.deps.DB, h.deps.Scanners))
}

func reqID(r *web.Request) string {
	id := platformhttp.RequestIDFromContext(r.Context())
	if id == "" {
		id = platformhttp.ResolveRequestID(r.Header.Get("X-Request-Id"))
	}
	return id
}

func okResp(r *web.Request, data any) *web.Response {
	return platformhttp.WebRespond(reqID(r), http.StatusOK, 0, "ok", data)
}

func acceptedResp(r *web.Request, data any) *web.Response {
	return platformhttp.WebRespond(reqID(r), http.StatusAccepted, 0, "accepted", data)
}

func badReqResp(r *web.Request, msg string) *web.Response {
	return platformhttp.WebRespond(reqID(r), http.StatusBadRequest, 1005, msg, nil)
}

func notFoundResp(r *web.Request, msg string) *web.Response {
	return platformhttp.WebRespond(reqID(r), http.StatusNotFound, 1004, msg, nil)
}

func conflictResp(r *web.Request, code uint16, msg string) *web.Response {
	return platformhttp.WebRespond(reqID(r), http.StatusConflict, code, msg, nil)
}

func unavailResp(r *web.Request, code uint16, msg string) *web.Response {
	return platformhttp.WebRespond(reqID(r), http.StatusServiceUnavailable, code, msg, nil)
}

type queryRequest struct {
	pairs [][2]string
}

func parseQueryParams(raw string) queryRequest {
	if raw == "" {
		return queryRequest{}
	}
	parts := strings.Split(raw, "&")
	pairs := make([][2]string, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			continue
		}
		k, v, hasEq := strings.Cut(part, "=")
		key, err1 := url.QueryUnescape(strings.ReplaceAll(k, "+", " "))
		if err1 != nil {
			key = k
		}
		var val string
		if hasEq {
			val, err1 = url.QueryUnescape(strings.ReplaceAll(v, "+", " "))
			if err1 != nil {
				val = v
			}
		}
		pairs = append(pairs, [2]string{key, val})
	}
	return queryRequest{pairs: pairs}
}

func (q queryRequest) first(key string) (string, bool) {
	for _, p := range q.pairs {
		if p[0] == key {
			return p[1], true
		}
	}
	return "", false
}

func (q queryRequest) values(key string) []string {
	var out []string
	for _, p := range q.pairs {
		if p[0] == key {
			out = append(out, p[1])
		}
	}
	return out
}

func parseUnsigned(input string) (uint64, bool) {
	if input == "" {
		return 0, false
	}
	for i := 0; i < len(input); i++ {
		if input[i] < '0' || input[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseUint(input, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func decodeJSONBody(r *web.Request, maxBytes int64, dst any, disallowUnknown bool) error {
	if maxBytes <= 0 {
		maxBytes = defaultBodyLimit
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > maxBytes {
		return errors.New("request body too large")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if disallowUnknown {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func runeCount(s string) int {
	return len([]rune(s))
}
