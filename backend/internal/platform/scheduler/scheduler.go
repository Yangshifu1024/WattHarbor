package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/mysql"
)

// Handler 定义具名定时任务处理器，返回受影响行数及执行错误。
type Handler func(ctx context.Context) (uint64, error)

// Task 描述 `scheduled_task` 配置行。
type Task struct {
	ID                   uint64
	TaskCode             string
	CronExpr             string
	Enabled              bool
	NextRunAt            *time.Time
	ConsecutiveFailCount uint32
}

// Execution 描述最近一次 `task_execution_log` 执行状态。
type Execution struct {
	StartedAt  time.Time
	FinishedAt *time.Time
	Status     string
	ErrorMsg   *string
}

// LastRunReply 描述定时任务最近一次运行状态查询返回结构。
type LastRunReply struct {
	TaskCode             string     `json:"task_code"`
	Enabled              bool       `json:"enabled"`
	LastRunAt            *time.Time `json:"last_run_at"`
	LastRunStatus        *string    `json:"last_run_status"`
	LastRunDurationMS    *int64     `json:"last_run_duration_ms"`
	ErrorMessage         *string    `json:"error_message"`
	ConsecutiveFailCount uint32     `json:"consecutive_fail_count"`
	NextRunAt            *time.Time `json:"next_run_at"`
}

// ErrPaused 表示任务处于禁用态且未强制触发。
var ErrPaused = errors.New("任务已暂停")

// ErrBusy 表示任务当前正被其他实例租约执行中。
var ErrBusy = errors.New("任务正在执行")

// Scheduler 管理代码注册处理器与 `scheduled_task` 租约协调。
type Scheduler struct {
	db       *sql.DB
	handlers map[string]Handler
}

// New 创建定时任务调度器（当前保持纯受控注册，不自动执行数据库未登记代码）。
func New(sqlDB *sql.DB, handlers map[string]Handler) *Scheduler {
	h := make(map[string]Handler, len(handlers))
	for k, v := range handlers {
		if v != nil {
			h[k] = v
		}
	}
	return &Scheduler{db: sqlDB, handlers: h}
}

// Run 启动每秒轮询到期任务与每小时历史清理循环，在 ctx 取消时停止。
func (s *Scheduler) Run(ctx context.Context, scanners *diagnostics.Scanners) {
	if s == nil || s.db == nil {
		return
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	cleanupAfter := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !time.Now().Before(cleanupAfter) {
				cleanFn := func() error { return s.cleanupHistory(ctx) }
				var err error
				if scanners != nil {
					err = scanners.Run("scheduled history cleanup", cleanFn)
				} else {
					err = cleanFn()
				}
				if err != nil && !errors.Is(err, context.Canceled) {
					slog.Warn("无法清理定时任务历史", "error", err)
				}
				cleanupAfter = time.Now().Add(time.Hour)
			}
			dueFn := func() error { return s.runDue(ctx) }
			var err error
			if scanners != nil {
				err = scanners.Run("scheduled tasks", dueFn)
			} else {
				err = dueFn()
			}
			if err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("本轮定时任务执行失败", "error", err)
			}
		}
	}
}

func (s *Scheduler) dbCtx(ctx context.Context) (context.Context, error) {
	if mysql.HasDB(ctx) {
		return ctx, nil
	}
	if s == nil || s.db == nil {
		return ctx, errors.New("定时任务数据库未配置")
	}
	return mysql.EnsureContext(ctx, s.db)
}

type taskEntity struct {
	ID                   uint64     `db:"id"`
	TaskCode             string     `db:"task_code"`
	CronExpr             string     `db:"cron_expr"`
	Enabled              bool       `db:"enabled"`
	NextRunAt            *time.Time `db:"next_run_at"`
	ConsecutiveFailCount uint32     `db:"consecutive_fail_count"`
}

func (e taskEntity) toTask() Task {
	t := Task{
		ID:                   e.ID,
		TaskCode:             e.TaskCode,
		CronExpr:             e.CronExpr,
		Enabled:              e.Enabled,
		ConsecutiveFailCount: e.ConsecutiveFailCount,
	}
	if e.NextRunAt != nil {
		v := e.NextRunAt.UTC()
		t.NextRunAt = &v
	}
	return t
}

// Find 检查 task_code 是否已注册并返回数据库任务行；未注册返回 (nil, nil)。
func (s *Scheduler) Find(ctx context.Context, code string) (*Task, error) {
	if s == nil || s.handlers[code] == nil {
		return nil, nil
	}
	dbCtx, err := s.dbCtx(ctx)
	if err != nil {
		return nil, err
	}
	row, err := db.Table("scheduled_task").
		Select("id", "task_code", "cron_expr", "enabled", "next_run_at", "consecutive_fail_count").
		WhereEq("task_code", code).
		First[taskEntity](dbCtx)
	if db.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t := row.toTask()
	return &t, nil
}

type execLogEntity struct {
	StartedAt  time.Time  `db:"started_at"`
	FinishedAt *time.Time `db:"finished_at"`
	Status     string     `db:"status"`
	ErrorMsg   *string    `db:"error_msg"`
}

// LastRun 查询已登记任务最近一次执行记录与下次计划时间。
func (s *Scheduler) LastRun(ctx context.Context, task *Task) (*LastRunReply, error) {
	dbCtx, err := s.dbCtx(ctx)
	if err != nil {
		return nil, err
	}
	row, err := db.Table("task_execution_log").
		Select("started_at", "finished_at").
		SelectRaw("CAST(status AS CHAR) AS status").
		Select("error_msg").
		WhereEq("task_code", task.TaskCode).
		OrderByDesc("started_at").
		OrderByDesc("id").
		First[execLogEntity](dbCtx)
	if err != nil && !db.IsNotFound(err) {
		return nil, err
	}
	reply := &LastRunReply{
		TaskCode:             task.TaskCode,
		Enabled:              task.Enabled,
		ConsecutiveFailCount: task.ConsecutiveFailCount,
		NextRunAt:            task.NextRunAt,
	}
	if err == nil {
		sUTC := row.StartedAt.UTC()
		reply.LastRunAt = &sUTC
		status := row.Status
		reply.LastRunStatus = &status
		if row.FinishedAt != nil {
			durMS := row.FinishedAt.UTC().Sub(sUTC).Milliseconds()
			reply.LastRunDurationMS = &durMS
		}
		if row.ErrorMsg != nil {
			v := *row.ErrorMsg
			reply.ErrorMessage = &v
		}
	}
	return reply, nil
}

// Trigger 手动触发已登记定时任务一次（支持 force 强制执行已停用任务）。
func (s *Scheduler) Trigger(ctx context.Context, task *Task, force bool, reason string) error {
	if !task.Enabled && !force {
		return ErrPaused
	}
	executed, err := s.execute(ctx, task, force, reason)
	if err != nil {
		return err
	}
	if !executed {
		return ErrBusy
	}
	return nil
}

func (s *Scheduler) runDue(ctx context.Context) error {
	if len(s.handlers) == 0 {
		return nil
	}
	select {
	case <-ctx.Done():
		return nil
	default:
	}
	dbCtx, err := s.dbCtx(ctx)
	if err != nil {
		return err
	}
	codes := make([]string, 0, len(s.handlers))
	for k := range s.handlers {
		codes = append(codes, k)
	}
	nowStr := dbtime.FormatMySQLParam(time.Now().UTC())
	rows, err := db.Table("scheduled_task").
		Select("id", "task_code", "cron_expr", "enabled", "next_run_at", "consecutive_fail_count").
		WhereEq("enabled", 1).
		WhereLe("next_run_at", nowStr).
		WhereGroup(func(q *db.Query) *db.Query {
			return q.WhereNull("lease_until").OrWhereLt("lease_until", nowStr)
		}).
		WhereIn("task_code", codes).
		OrderBy("next_run_at").
		OrderBy("id").
		Limit(10).
		Get[taskEntity](dbCtx)
	if err != nil {
		return err
	}

	var errs []error
	for i := range rows {
		if ctx.Err() != nil {
			break
		}
		t := rows[i].toTask()
		if _, err := s.execute(ctx, &t, false, ""); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", t.TaskCode, err))
		}
	}
	return errors.Join(errs...)
}

type taskClaim struct {
	task  Task
	lease string
	logID uint64
	plan  *Plan
}

func (s *Scheduler) execute(ctx context.Context, task *Task, force bool, reason string) (bool, error) {
	handler := s.handlers[task.TaskCode]
	if handler == nil {
		return false, errors.New("定时任务处理器不可用")
	}
	claim, err := s.claimTask(ctx, task.ID, force, reason)
	if err != nil || claim == nil {
		return false, err
	}

	jobCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	rows, runErr := handler(jobCtx)
	cancel()

	var errStr *string
	if runErr != nil {
		msg := truncateUTF8(runErr.Error(), 512)
		errStr = &msg
	}
	finCtx, finCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer finCancel()
	if finErr := s.finishTask(finCtx, claim, rows, errStr); finErr != nil {
		return true, fmt.Errorf("保存定时任务结果失败: %w", finErr)
	}
	if runErr != nil {
		return true, runErr
	}
	return true, nil
}

func (s *Scheduler) claimTask(ctx context.Context, id uint64, force bool, reason string) (*taskClaim, error) {
	dbCtx, err := s.dbCtx(ctx)
	if err != nil {
		return nil, err
	}
	return db.TransactionValue(dbCtx, func(txCtx context.Context) (*taskClaim, error) {
		row, err := db.Table("scheduled_task").
			Select("id", "task_code", "cron_expr", "enabled", "next_run_at", "consecutive_fail_count").
			WhereEq("id", id).
			LockForUpdate().
			First[taskEntity](txCtx)
		if db.IsNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		t := row.toTask()
		plan, err := ParsePlan(t.CronExpr)
		if err != nil {
			return nil, fmt.Errorf("定时任务 cron 无效: %w", err)
		}
		now := time.Now().UTC()
		nowStr := dbtime.FormatMySQLParam(now)
		leaseUntilStr := dbtime.FormatMySQLParam(now.Add(2 * time.Minute))
		leaseToken := uuid.NewString()

		upd := db.Table("scheduled_task").
			WhereEq("id", id).
			WhereGroup(func(q *db.Query) *db.Query {
				return q.WhereNull("lease_until").OrWhereLt("lease_until", nowStr)
			})
		if !force {
			upd = upd.WhereEq("enabled", 1)
		}
		if reason == "" {
			upd = upd.WhereLe("next_run_at", nowStr)
		}
		aff, err := upd.Update(txCtx, db.Values{
			"lease_token": leaseToken,
			"lease_until": leaseUntilStr,
		})
		if err != nil {
			return nil, err
		}
		if aff == 0 {
			return nil, nil
		}

		staleStr := dbtime.FormatMySQLParam(now.Add(-2 * time.Minute))
		if _, err := db.Table("task_execution_log").
			WhereEq("task_code", t.TaskCode).
			WhereEq("status", "running").
			WhereLt("started_at", staleStr).
			Update(txCtx, db.Values{
				"status":      "failed",
				"finished_at": nowStr,
				"error_msg":   "worker stopped before completion",
			}); err != nil {
			return nil, err
		}

		triggeredBy := "cron"
		if reason != "" {
			triggeredBy = "admin_api"
		}
		logID, err := db.Table("task_execution_log").InsertGetID(txCtx, db.Values{
			"task_code":      t.TaskCode,
			"started_at":     nowStr,
			"status":         "running",
			"triggered_by":   triggeredBy,
			"trigger_reason": reason,
		})
		if err != nil {
			return nil, err
		}
		return &taskClaim{
			task:  t,
			lease: leaseToken,
			logID: uint64(logID),
			plan:  plan,
		}, nil
	})
}

func (s *Scheduler) finishTask(ctx context.Context, claim *taskClaim, rows uint64, errMsg *string) error {
	dbCtx, err := s.dbCtx(ctx)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	nowStr := dbtime.FormatMySQLParam(now)
	failures := uint32(0)
	if errMsg != nil {
		failures = claim.task.ConsecutiveFailCount + 1
	}
	var nextArg any
	if nextAt, ok := claim.plan.Next(now); ok {
		nextArg = dbtime.FormatMySQLParam(nextAt)
	}

	return db.Transaction(dbCtx, func(txCtx context.Context) error {
		aff, err := db.Table("scheduled_task").
			WhereEq("id", claim.task.ID).
			WhereEq("lease_token", claim.lease).
			Update(txCtx, db.Values{
				"last_run_at":            nowStr,
				"next_run_at":            nextArg,
				"consecutive_fail_count": failures,
				"enabled":                db.Raw("IF(? >= 5, 0, enabled)", failures),
				"lease_token":            nil,
				"lease_until":            nil,
			})
		if err != nil {
			return err
		}
		if aff != 1 {
			return errors.New("定时任务租约已被接管")
		}
		status := "success"
		var errArg any
		if errMsg != nil {
			status = "failed"
			errArg = *errMsg
		}
		logAff, err := db.Table("task_execution_log").
			WhereEq("id", claim.logID).
			WhereEq("status", "running").
			Update(txCtx, db.Values{
				"finished_at":   nowStr,
				"status":        status,
				"affected_rows": rows,
				"error_msg":     errArg,
			})
		if err != nil {
			return err
		}
		if logAff != 1 {
			return errors.New("定时任务执行记录不可更新")
		}
		return nil
	})
}

func (s *Scheduler) cleanupHistory(ctx context.Context) error {
	_, err := CleanupHistory(ctx, s.db, time.Now().UTC())
	return err
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && (s[maxBytes]&0xc0) == 0x80 {
		maxBytes--
	}
	return s[:maxBytes]
}
