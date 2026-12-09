package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/diagnostics"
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

// New 创建定时任务调度器（当前保持与旧 Go/Rust 一致的纯受控注册，不自动执行数据库未登记代码）。
func New(db *sql.DB, handlers map[string]Handler) *Scheduler {
	h := make(map[string]Handler, len(handlers))
	for k, v := range handlers {
		if v != nil {
			h[k] = v
		}
	}
	return &Scheduler{db: db, handlers: h}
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

// Find 检查 task_code 是否已注册并返回数据库任务行；未注册返回 (nil, nil)。
func (s *Scheduler) Find(ctx context.Context, code string) (*Task, error) {
	if s == nil || s.handlers[code] == nil {
		return nil, nil
	}
	if s.db == nil {
		return nil, errors.New("定时任务数据库未配置")
	}
	var t Task
	var next sql.NullTime
	err := s.db.QueryRowContext(
		ctx,
		`SELECT id, task_code, cron_expr, enabled, next_run_at, consecutive_fail_count
		 FROM scheduled_task WHERE task_code = ?`,
		code,
	).Scan(&t.ID, &t.TaskCode, &t.CronExpr, &t.Enabled, &next, &t.ConsecutiveFailCount)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if next.Valid {
		v := next.Time.UTC()
		t.NextRunAt = &v
	}
	return &t, nil
}

// LastRun 查询已登记任务最近一次执行记录与下次计划时间。
func (s *Scheduler) LastRun(ctx context.Context, task *Task) (*LastRunReply, error) {
	var started time.Time
	var finished sql.NullTime
	var status string
	var errMsg sql.NullString
	err := s.db.QueryRowContext(
		ctx,
		`SELECT started_at, finished_at, CAST(status AS CHAR) AS status, error_msg
		 FROM task_execution_log WHERE task_code = ? ORDER BY started_at DESC, id DESC LIMIT 1`,
		task.TaskCode,
	).Scan(&started, &finished, &status, &errMsg)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	reply := &LastRunReply{
		TaskCode:             task.TaskCode,
		Enabled:              task.Enabled,
		ConsecutiveFailCount: task.ConsecutiveFailCount,
		NextRunAt:            task.NextRunAt,
	}
	if err == nil {
		sUTC := started.UTC()
		reply.LastRunAt = &sUTC
		reply.LastRunStatus = &status
		if finished.Valid {
			durMS := finished.Time.UTC().Sub(sUTC).Milliseconds()
			reply.LastRunDurationMS = &durMS
		}
		if errMsg.Valid {
			v := errMsg.String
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
	if len(s.handlers) == 0 || ctx.Err() != nil {
		return nil
	}
	codes := make([]string, 0, len(s.handlers))
	for k := range s.handlers {
		codes = append(codes, k)
	}
	placeholders := strings.Repeat("?,", len(codes))
	placeholders = placeholders[:len(placeholders)-1]
	nowStr := dbtime.FormatMySQLParam(time.Now().UTC())
	args := []any{nowStr, nowStr}
	for _, c := range codes {
		args = append(args, c)
	}
	rows, err := s.db.QueryContext(
		ctx,
		fmt.Sprintf(
			`SELECT id, task_code, cron_expr, enabled, next_run_at, consecutive_fail_count
			 FROM scheduled_task
			 WHERE enabled = 1 AND next_run_at <= ? AND (lease_until IS NULL OR lease_until < ?)
			 AND task_code IN (%s) ORDER BY next_run_at, id LIMIT 10`,
			placeholders,
		),
		args...,
	)
	if err != nil {
		return err
	}
	var tasks []Task
	for rows.Next() {
		var t Task
		var next sql.NullTime
		if scanErr := rows.Scan(&t.ID, &t.TaskCode, &t.CronExpr, &t.Enabled, &next, &t.ConsecutiveFailCount); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		if next.Valid {
			v := next.Time.UTC()
			t.NextRunAt = &v
		}
		tasks = append(tasks, t)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	var errs []error
	for i := range tasks {
		if ctx.Err() != nil {
			break
		}
		if _, err := s.execute(ctx, &tasks[i], false, ""); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", tasks[i].TaskCode, err))
		}
	}
	return errors.Join(errs...)
}

type taskClaim struct {
	task  Task
	lease string
	logID uint64
	month string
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
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var t Task
	var next sql.NullTime
	err = tx.QueryRowContext(
		ctx,
		`SELECT id, task_code, cron_expr, enabled, next_run_at, consecutive_fail_count
		 FROM scheduled_task WHERE id = ? FOR UPDATE`,
		id,
	).Scan(&t.ID, &t.TaskCode, &t.CronExpr, &t.Enabled, &next, &t.ConsecutiveFailCount)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if next.Valid {
		v := next.Time.UTC()
		t.NextRunAt = &v
	}
	plan, err := ParsePlan(t.CronExpr)
	if err != nil {
		return nil, fmt.Errorf("定时任务 cron 无效: %w", err)
	}
	now := time.Now().UTC()
	nowStr := dbtime.FormatMySQLParam(now)
	leaseUntilStr := dbtime.FormatMySQLParam(now.Add(2 * time.Minute))
	leaseToken := uuid.NewString()

	upd, err := tx.ExecContext(
		ctx,
		`UPDATE scheduled_task SET lease_token = ?, lease_until = ?
		 WHERE id = ? AND (lease_until IS NULL OR lease_until < ?)
		 AND (? OR enabled = 1) AND (? OR next_run_at <= ?)`,
		leaseToken, leaseUntilStr, id, nowStr, force, reason != "", nowStr,
	)
	if err != nil {
		return nil, err
	}
	if aff, _ := upd.RowsAffected(); aff == 0 {
		return nil, nil
	}

	staleStr := dbtime.FormatMySQLParam(now.Add(-2 * time.Minute))
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE task_execution_log SET status = 'failed', finished_at = ?, error_msg = 'worker stopped before completion'
		 WHERE task_code = ? AND status = 'running' AND started_at < ?`,
		nowStr, t.TaskCode, staleStr,
	); err != nil {
		return nil, err
	}

	month := dbtime.CurrentMonthStartUTC(now)
	triggeredBy := "cron"
	if reason != "" {
		triggeredBy = "admin_api"
	}
	ins, err := tx.ExecContext(
		ctx,
		`INSERT INTO task_execution_log (task_code, started_at, created_month, status, triggered_by, trigger_reason)
		 VALUES (?, ?, ?, 'running', ?, ?)`,
		t.TaskCode, nowStr, month, triggeredBy, reason,
	)
	if err != nil {
		return nil, err
	}
	logID, err := ins.LastInsertId()
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &taskClaim{
		task:  t,
		lease: leaseToken,
		logID: uint64(logID),
		month: month,
		plan:  plan,
	}, nil
}

func (s *Scheduler) finishTask(ctx context.Context, claim *taskClaim, rows uint64, errMsg *string) error {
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

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	upd, err := tx.ExecContext(
		ctx,
		`UPDATE scheduled_task SET last_run_at = ?, next_run_at = ?, consecutive_fail_count = ?,
		 enabled = IF(? >= 5, 0, enabled), lease_token = NULL, lease_until = NULL
		 WHERE id = ? AND lease_token = ?`,
		nowStr, nextArg, failures, failures, claim.task.ID, claim.lease,
	)
	if err != nil {
		return err
	}
	if aff, _ := upd.RowsAffected(); aff != 1 {
		return errors.New("定时任务租约已被接管")
	}
	status := "success"
	var errArg any
	if errMsg != nil {
		status = "failed"
		errArg = *errMsg
	}
	logUpd, err := tx.ExecContext(
		ctx,
		`UPDATE task_execution_log SET finished_at = ?, status = ?, affected_rows = ?, error_msg = ?
		 WHERE id = ? AND created_month = ? AND status = 'running'`,
		nowStr, status, rows, errArg, claim.logID, claim.month,
	)
	if err != nil {
		return err
	}
	if aff, _ := logUpd.RowsAffected(); aff != 1 {
		return errors.New("定时任务执行记录不可更新")
	}
	return tx.Commit()
}

func (s *Scheduler) cleanupHistory(ctx context.Context) error {
	_, err := s.db.ExecContext(
		ctx,
		`DELETE FROM task_execution_log
		 WHERE (status = 'success' AND affected_rows = 0 AND finished_at < UTC_TIMESTAMP(3) - INTERVAL 1 DAY)
		 OR (status IN ('success', 'failed', 'partial') AND finished_at < UTC_TIMESTAMP(3) - INTERVAL 30 DAY)
		 LIMIT 1000`,
	)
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
