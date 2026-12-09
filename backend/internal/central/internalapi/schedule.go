package internalapi

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"

	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/scheduler"
)

// triggerTaskRequest 描述手动触发定时任务的请求体。
type triggerTaskRequest struct {
	TriggerReason string `json:"trigger_reason"`
	Force         bool   `json:"force"`
}

// Rules 声明手动触发定时任务请求的字段校验规则。
func (req *triggerTaskRequest) Rules() validation.Rules {
	return validation.For(req,
		rule.Field(&req.TriggerReason, rule.Required, rule.Max(256)),
	)
}

func (s *Service) findScheduledTask(r *web.Request) (*scheduler.Task, error) {
	code := strings.TrimSpace(r.PathValue("task_code"))
	if code == "" || len(code) > 64 {
		return nil, httpx.NewError(http.StatusBadRequest, 1005, "task_code 无效")
	}
	task, err := s.scheduler.Find(r.Context(), code)
	if err != nil {
		slog.Warn("定时任务读取失败", "task_code", code, "error", err)
		return nil, httpx.NewError(http.StatusServiceUnavailable, 5003, "定时任务暂时无法读取")
	}
	if task == nil {
		return nil, httpx.NewError(http.StatusNotFound, 1004, "定时任务不存在")
	}
	return task, nil
}

func (s *Service) handleScheduledTaskLastRun(r *web.Request) *web.Response {
	task, err := s.findScheduledTask(r)
	if err != nil {
		return web.Fail(err)
	}
	reply, err := s.scheduler.LastRun(r.Context(), task)
	if err != nil {
		slog.Warn("定时任务执行记录读取失败", "task_code", task.TaskCode, "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "执行记录暂时无法读取"))
	}
	return httpx.OK(r, reply)
}

func (s *Service) handleScheduledTaskTrigger(r *web.Request) *web.Response {
	task, err := s.findScheduledTask(r)
	if err != nil {
		return web.Fail(err)
	}
	in, err := httpx.ValidateStrict[triggerTaskRequest](r, 16<<10, false)
	if err != nil {
		return web.Fail(err)
	}
	err = s.scheduler.Trigger(r.Context(), task, in.Force, strings.TrimSpace(in.TriggerReason))
	switch {
	case errors.Is(err, scheduler.ErrPaused):
		return web.Fail(httpx.NewError(http.StatusConflict, 2010, "任务已暂停"))
	case errors.Is(err, scheduler.ErrBusy):
		return web.Fail(httpx.NewError(http.StatusConflict, 2010, "任务正在执行"))
	case err != nil:
		slog.Warn("手动定时任务执行失败", "task_code", task.TaskCode, "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5003, "任务执行失败"))
	default:
		return httpx.OK(r, map[string]any{
			"task_code": task.TaskCode,
			"status":    "success",
		})
	}
}
