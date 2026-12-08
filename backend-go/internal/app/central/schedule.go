package central

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"go.laravel.com/web"

	"wattharbor/internal/core/schedule"
	"wattharbor/internal/platform/httpapi"
)

func (s *Service) findScheduledTask(r *web.Request) (*schedule.Task, *web.Response) {
	reqID := httpapi.RequestIDFromContext(r.Context())
	code := strings.TrimSpace(r.PathValue("task_code"))
	if code == "" || len(code) > 64 {
		return nil, httpapi.WebRespond(reqID, http.StatusBadRequest, 1005, "task_code 无效", nil)
	}
	task, err := s.scheduler.Find(r.Context(), code)
	if err != nil {
		slog.Warn("定时任务读取失败", "task_code", code, "error", err)
		return nil, httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5003, "定时任务暂时无法读取", nil)
	}
	if task == nil {
		return nil, httpapi.WebRespond(reqID, http.StatusNotFound, 1004, "定时任务不存在", nil)
	}
	return task, nil
}

func (s *Service) handleScheduledTaskLastRun(r *web.Request) *web.Response {
	reqID := httpapi.RequestIDFromContext(r.Context())
	task, errResp := s.findScheduledTask(r)
	if errResp != nil {
		return errResp
	}
	reply, err := s.scheduler.LastRun(r.Context(), task)
	if err != nil {
		slog.Warn("定时任务执行记录读取失败", "task_code", task.TaskCode, "error", err)
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5003, "执行记录暂时无法读取", nil)
	}
	return httpapi.WebRespond(reqID, http.StatusOK, 0, "ok", reply)
}

func (s *Service) handleScheduledTaskTrigger(r *web.Request) *web.Response {
	reqID := httpapi.RequestIDFromContext(r.Context())
	task, errResp := s.findScheduledTask(r)
	if errResp != nil {
		return errResp
	}
	raw, err := io.ReadAll(io.LimitReader(r.Request.Body, (16<<10)+1))
	if err != nil || len(raw) > (16<<10) {
		return httpapi.WebRespond(reqID, http.StatusBadRequest, 1005, "trigger_reason 须为 1 至 256 字符", nil)
	}
	var in struct {
		TriggerReason *string `json:"trigger_reason"`
		Force         bool    `json:"force"`
	}
	if err := json.Unmarshal(raw, &in); err != nil || in.TriggerReason == nil {
		return httpapi.WebRespond(reqID, http.StatusBadRequest, 1005, "trigger_reason 须为 1 至 256 字符", nil)
	}
	reason := strings.TrimSpace(*in.TriggerReason)
	if reason == "" || len(*in.TriggerReason) > 256 {
		return httpapi.WebRespond(reqID, http.StatusBadRequest, 1005, "trigger_reason 须为 1 至 256 字符", nil)
	}
	err = s.scheduler.Trigger(r.Context(), task, in.Force, reason)
	switch {
	case errors.Is(err, schedule.ErrPaused):
		return httpapi.WebRespond(reqID, http.StatusConflict, 2010, "任务已暂停", nil)
	case errors.Is(err, schedule.ErrBusy):
		return httpapi.WebRespond(reqID, http.StatusConflict, 2010, "任务正在执行", nil)
	case err != nil:
		slog.Warn("手动定时任务执行失败", "task_code", task.TaskCode, "error", err)
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5003, "任务执行失败", nil)
	default:
		return httpapi.WebRespond(reqID, http.StatusOK, 0, "ok", map[string]any{
			"task_code": task.TaskCode,
			"status":    "success",
		})
	}
}
