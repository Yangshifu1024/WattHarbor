package internalapi

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"go.laravel.com/web"

	"wattharbor/internal/gateway/centralclient"
	"wattharbor/internal/gateway/command"
)

func (h *handler) startRequest(r *web.Request) *web.Response {
	var in struct {
		OrderNo string `json:"order_no"`
	}
	if err := decodeJSONBody(r, defaultBodyLimit, &in, false); err != nil ||
		in.OrderNo == "" || runeCount(in.OrderNo) > 64 || strings.TrimSpace(in.OrderNo) != in.OrderNo {
		return badReqResp(r, "invalid order number")
	}

	var paid command.AuthorizedStart
	ok, err := centralclient.Authorization(r.Context(), h.deps.Central, in.OrderNo, "start-authorization", nil, &paid)
	if err != nil {
		slog.Warn("读取启动授权失败", "error", err)
		return unavailResp(r, 2000, "charge start unavailable")
	}
	if !ok || paid.OrderNo != in.OrderNo {
		return conflictResp(r, 2000, "charge start unavailable")
	}

	type taskOutcome struct {
		reply command.StartReply
		err   error
	}
	ch, spawned := h.deps.Registry.SpawnTask(func() any {
		reply, err := command.Start(context.Background(), h.deps.DB, h.deps.Registry, paid)
		return taskOutcome{reply: reply, err: err}
	})
	if !spawned {
		return unavailResp(r, 2000, "charge start unavailable")
	}
	out := (<-ch).(taskOutcome)
	if out.err != nil {
		if errors.Is(out.err, command.ErrConflict) {
			return conflictResp(r, 2000, "charge start unavailable")
		}
		slog.Warn("启动请求执行失败", "error", out.err)
		return unavailResp(r, 2000, "charge start unavailable")
	}
	return acceptedResp(r, out.reply)
}

func (h *handler) stopRequest(r *web.Request) *web.Response {
	var in struct {
		OrderNo string `json:"order_no"`
		UserID  uint64 `json:"user_id"`
		Source  string `json:"source"`
	}
	if err := decodeJSONBody(r, defaultBodyLimit, &in, false); err != nil ||
		in.OrderNo == "" || runeCount(in.OrderNo) > 64 || in.UserID == 0 ||
		(in.Source != "user_app" && in.Source != "admin" && in.Source != "auto") {
		return badReqResp(r, "invalid stop request")
	}

	type taskOutcome struct {
		reply command.StopReply
		err   error
	}
	ch, spawned := h.deps.Registry.SpawnTask(func() any {
		reply, err := command.RequestStop(context.Background(), h.deps.DB, h.deps.Registry, h.deps.Central, in.OrderNo, in.UserID)
		return taskOutcome{reply: reply, err: err}
	})
	if !spawned {
		return unavailResp(r, 5001, "stop command unavailable")
	}
	out := (<-ch).(taskOutcome)
	if out.err != nil {
		if errors.Is(out.err, command.ErrConflict) {
			return conflictResp(r, 2000, "charge order is not stoppable")
		}
		slog.Warn("停机请求失败", "error", out.err)
		return unavailResp(r, 5001, "stop command unavailable")
	}
	return acceptedResp(r, out.reply)
}

func (h *handler) compensateRequest(r *web.Request) *web.Response {
	order := r.PathValue("order_no")
	var in struct {
		CommandID string `json:"command_id"`
	}
	if order == "" || len(order) > 64 {
		return badReqResp(r, "invalid compensation request")
	}
	if err := decodeJSONBody(r, defaultBodyLimit, &in, false); err != nil || len(in.CommandID) != 36 {
		return badReqResp(r, "invalid compensation request")
	}
	if _, err := uuid.Parse(in.CommandID); err != nil {
		return badReqResp(r, "invalid compensation request")
	}

	ch, spawned := h.deps.Registry.SpawnTask(func() any {
		return command.CompensateStart(context.Background(), h.deps.DB, h.deps.Registry, order, in.CommandID)
	})
	if !spawned {
		return unavailResp(r, 5001, "compensation send failed")
	}
	rawErr := <-ch
	if rawErr != nil {
		err := rawErr.(error)
		if errors.Is(err, command.ErrConflict) {
			return conflictResp(r, 2000, "command does not match order")
		}
		slog.Warn("启动补偿失败", "error", err)
		return unavailResp(r, 5001, "compensation send failed")
	}
	return okResp(r, map[string]any{"accepted": true})
}
