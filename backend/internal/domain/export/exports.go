package export

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"time"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/mysql"
)

var (
	// ErrConflict 表示导出任务状态冲突、请求重复但筛选参数不一致或并发更新冲突。
	ErrConflict = errors.New("当前记录状态不允许此操作，请刷新后重试")
	// ErrExpired 表示导出文件已过期。
	ErrExpired = errors.New("导出文件已过期，请重新导出")
	// ErrInvalidArtifact 表示导出文件或签名凭据损坏缺失。
	ErrInvalidArtifact = errors.New("导出文件不可用，请重新导出")
)

// ForbiddenError 表示无权限操作导出任务（返回 403/1003）。
type ForbiddenError struct{ Message string }

func (e ForbiddenError) Error() string { return e.Message }

// StateError 表示导出任务当前所处状态不允许下载等操作（返回 409/2009）。
type StateError struct{ Message string }

func (e StateError) Error() string { return e.Message }

// FailureError 表示导出行数超限或业务校验失败（写库 failed 后返回任务失败摘要）。
type FailureError struct{ Message string }

func (e FailureError) Error() string { return e.Message }

// Task 描述公开返回的导出任务记录；FilePath 仅供内部读取验证，不序列化给前端。
type Task struct {
	ID          uint64     `json:"id"`
	TaskNo      string     `json:"task_no"`
	Resource    string     `json:"resource"`
	FileFormat  string     `json:"file_format"`
	Status      string     `json:"status"`
	RequestedBy uint64     `json:"requested_by"`
	FilterJSON  *string    `json:"filter_json"`
	RowCount    uint32     `json:"row_count"`
	FilePath    *string    `json:"-"`
	ErrorMsg    *string    `json:"error_msg"`
	ExpiresAt   *time.Time `json:"expires_at"`
	CreatedAt   time.Time  `json:"created_at"`
	CompletedAt *time.Time `json:"completed_at"`
}

const taskCols = `SELECT id, task_no, resource, CAST(file_format AS CHAR) AS file_format,
	CAST(status AS CHAR) AS status, requested_by, CAST(filter_json AS CHAR) AS filter_json,
	row_count, file_path, error_msg, expires_at, created_at, completed_at FROM export_task`

func scanTask(s interface{ Scan(...any) error }) (Task, error) {
	var t Task
	var filterJSON, filePath, errMsg sql.NullString
	var exp, comp sql.NullTime
	if err := s.Scan(
		&t.ID, &t.TaskNo, &t.Resource, &t.FileFormat, &t.Status, &t.RequestedBy,
		&filterJSON, &t.RowCount, &filePath, &errMsg, &exp, &t.CreatedAt, &comp,
	); err != nil {
		return Task{}, err
	}
	t.CreatedAt = t.CreatedAt.UTC()
	if filterJSON.Valid {
		v := filterJSON.String
		t.FilterJSON = &v
	}
	if filePath.Valid {
		v := filePath.String
		t.FilePath = &v
	}
	if errMsg.Valid {
		v := errMsg.String
		t.ErrorMsg = &v
	}
	if exp.Valid {
		v := exp.Time.UTC()
		t.ExpiresAt = &v
	}
	if comp.Valid {
		v := comp.Time.UTC()
		t.CompletedAt = &v
	}
	return t, nil
}

// ListTasks 分页查询导出任务列表，可选按 status 过滤。
func ListTasks(ctx context.Context, db *sql.DB, page paging.Page, status string) ([]Task, int64, error) {
	where := ""
	var args []any
	if status != "" {
		where = " WHERE status = ?"
		args = append(args, status)
	}
	var total int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM export_task"+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	qArgs := append(append([]any{}, args...), page.Size, page.Offset())
	rows, err := db.QueryContext(ctx, taskCols+where+" ORDER BY id DESC LIMIT ? OFFSET ?", qArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]Task, 0)
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, t)
	}
	return items, total, rows.Err()
}

// GetTaskByID 按主键读取导出任务详情；lock=true 时必须在写事务内调用并加 FOR UPDATE。
func GetTaskByID(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id uint64, lock bool) (*Task, error) {
	query := taskCols + " WHERE id = ?"
	if lock {
		query += " FOR UPDATE"
	}
	t, err := scanTask(q.QueryRowContext(ctx, query, id))
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// GetTaskByNumber 按唯一任务编号读取导出任务；lock=true 时加 FOR UPDATE。
func GetTaskByNumber(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, number string, lock bool) (*Task, error) {
	query := taskCols + " WHERE task_no = ?"
	if lock {
		query += " FOR UPDATE"
	}
	t, err := scanTask(q.QueryRowContext(ctx, query, number))
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// LoadMasks 读取角色对应数据表的受控脱敏字段清单。
func LoadMasks(ctx context.Context, tx *sql.Tx, roleID uint64, tableName string) ([]string, error) {
	rows, err := tx.QueryContext(
		ctx,
		"SELECT field FROM admin_field_mask WHERE role_id = ? AND resource = ? FOR SHARE",
		roleID, tableName,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]string, 0)
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// CreateRequest 描述发起导出任务请求参数。
type CreateRequest struct {
	RequestID string         `json:"request_id"`
	Resource  string         `json:"resource"`
	Format    string         `json:"format"`
	Filter    map[string]any `json:"filter"`
}

// CreateAndRun 同步认领导出任务并在持锁情况下生成 CSV/XLSX 与范围证明文件，最终返回任务摘要。
func CreateAndRun(
	ctx context.Context,
	db *sql.DB,
	dir *Directory,
	profile *identity.AdminProfile,
	clientIP, reqID, taskNo string,
	in CreateRequest,
	res *Resource,
) (map[string]any, error) {
	row, err := claimExportTask(ctx, db, profile, clientIP, reqID, taskNo, in, res)
	if err != nil {
		return nil, err
	}
	if row.Status != "pending" && row.Status != "running" {
		return taskSummary(row), nil
	}
	if ctx.Err() != nil {
		return nil, &FailureError{Message: "导出请求已取消"}
	}
	owned := false
	hasFiles := false
	genErr := generateExportFile(ctx, db, dir, profile, taskNo, res, &owned, &hasFiles)
	if genErr != nil {
		if !owned {
			return nil, genErr
		}
		slog.Warn("导出任务未完成", "task_no", taskNo, "error", genErr)
		reason := reasonForError(genErr)
		recCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		failed, recErr := recoverExportTask(recCtx, db, dir, profile.ID, taskNo, reason, hasFiles)
		if recErr != nil {
			return nil, recErr
		}
		if failed {
			return map[string]any{
				"task_no": taskNo,
				"status":  "failed",
				"message": "导出失败，请稍后重试",
			}, nil
		}
	}
	updated, err := GetTaskByNumber(ctx, db, taskNo, false)
	if err != nil {
		return nil, err
	}
	return taskSummary(updated), nil
}

func beginRepeatableRead(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	return db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
}

func claimExportTask(
	ctx context.Context,
	db *sql.DB,
	profile *identity.AdminProfile,
	clientIP, reqID, taskNo string,
	in CreateRequest,
	res *Resource,
) (*Task, error) {
	tx, err := beginRepeatableRead(ctx, db)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(ctx, tx, profile, rbac.PermExportCreate)
	if err != nil {
		return nil, err
	}
	if !current.Permits(string(res.Permission)) {
		return nil, &ForbiddenError{Message: "没有导出该资源的权限"}
	}
	ds, err := scope.Lock(ctx, tx, current.ID)
	if err != nil {
		return nil, err
	}
	if res.Name == "bills" && !ds.Unrestricted {
		return nil, &ForbiddenError{Message: "该财务资源只允许全局数据范围导出"}
	}
	if ctx.Err() != nil {
		return nil, &FailureError{Message: "导出请求已取消"}
	}

	var filterArg any
	if in.Filter != nil {
		raw, err := json.Marshal(in.Filter)
		if err != nil {
			return nil, err
		}
		filterArg = string(raw)
	}
	expiresAt := dbtime.FormatMySQLParam(time.Now().UTC().Add(24 * time.Hour))
	resIns, err := tx.ExecContext(
		ctx,
		`INSERT INTO export_task (task_no, resource, file_format, status, requested_by, filter_json, expires_at)
		 VALUES (?, ?, ?, 'pending', ?, ?, ?) ON DUPLICATE KEY UPDATE task_no = task_no`,
		taskNo, res.Name, in.Format, current.ID, filterArg, expiresAt,
	)
	if err != nil {
		return nil, err
	}
	inserted, _ := resIns.RowsAffected()

	row, err := GetTaskByNumber(ctx, tx, taskNo, true)
	if err != nil {
		return nil, err
	}
	var savedFilter map[string]any
	if row.FilterJSON != nil && strings.TrimSpace(*row.FilterJSON) != "" && strings.TrimSpace(*row.FilterJSON) != "null" {
		if err := json.Unmarshal([]byte(*row.FilterJSON), &savedFilter); err != nil {
			return nil, err
		}
	}
	if row.RequestedBy != current.ID || row.Resource != in.Resource || row.FileFormat != in.Format || !equalFilters(savedFilter, in.Filter) {
		return nil, ErrConflict
	}
	if inserted == 1 {
		if err := audit.Append(ctx, tx, audit.Actor{
			ID:       current.ID,
			Username: current.Username,
			ClientIP: clientIP,
		}, audit.Change{
			Module:    "export_task",
			Action:    "create",
			TargetID:  0,
			RequestID: reqID,
			Before:    nil,
			After: map[string]any{
				"resource": res.Name,
				"task_no":  taskNo,
			},
		}); err != nil {
			return nil, err
		}
	}
	if ctx.Err() != nil {
		return nil, &FailureError{Message: "导出请求已取消"}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return row, nil
}

func generateExportFile(
	ctx context.Context,
	db *sql.DB,
	dir *Directory,
	profile *identity.AdminProfile,
	taskNo string,
	res *Resource,
	owned, hasFiles *bool,
) error {
	tx, err := beginRepeatableRead(ctx, db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(ctx, tx, profile, rbac.PermExportCreate)
	if err != nil {
		return err
	}
	row, err := GetTaskByNumber(ctx, tx, taskNo, true)
	if err != nil {
		return err
	}
	if row.RequestedBy != current.ID {
		return &ForbiddenError{Message: "只能生成自己创建的导出文件"}
	}
	*owned = true
	if row.Status == "completed" || row.Status == "failed" || row.Status == "expired" {
		return nil
	}
	if (row.Status != "pending" && row.Status != "running") || row.Resource != res.Name {
		return ErrConflict
	}
	if isTaskExpired(row) {
		return ErrExpired
	}
	if !current.Permits(string(res.Permission)) {
		return &ForbiddenError{Message: "没有导出该资源的权限"}
	}
	ds, err := scope.Lock(ctx, tx, current.ID)
	if err != nil {
		return err
	}
	if res.Name == "bills" && !ds.Unrestricted {
		return &ForbiddenError{Message: "该财务资源只允许全局数据范围导出"}
	}
	masks, err := LoadMasks(ctx, tx, current.RoleID, res.Table)
	if err != nil {
		return err
	}

	var filter map[string]any
	if row.FilterJSON != nil && strings.TrimSpace(*row.FilterJSON) != "" && strings.TrimSpace(*row.FilterJSON) != "null" {
		if err := json.Unmarshal([]byte(*row.FilterJSON), &filter); err != nil {
			return err
		}
	}
	var periodPtr *[2]time.Time
	if res.Name == "bills" {
		from, toEx, ok := ParseBillPeriod(filter)
		if !ok {
			return ErrConflict
		}
		pair := [2]time.Time{from, toEx}
		periodPtr = &pair
	}
	if ctx.Err() != nil {
		return &FailureError{Message: "导出请求已取消"}
	}

	records, err := QueryRecords(ctx, tx, res, ds, periodPtr, masks)
	if err != nil {
		return err
	}
	if len(records) > MaxRows {
		return &FailureError{Message: "导出超过 50000 行，请缩小范围"}
	}
	doc, err := NewDocument(row, res, ds, masks, records)
	if err != nil {
		return err
	}
	filePath, wErr := doc.Write(ctx, dir)
	if _, stErr := osStatIsDir(dir.Path()); stErr {
		*hasFiles = true
	}
	if wErr != nil {
		return wErr
	}
	if ctx.Err() != nil {
		return &FailureError{Message: "导出请求已取消"}
	}
	if isTaskExpired(row) {
		return ErrExpired
	}

	upd, err := tx.ExecContext(
		ctx,
		`UPDATE export_task SET status = 'completed', row_count = ?, file_path = ?,
		 completed_at = UTC_TIMESTAMP(3), error_msg = NULL
		 WHERE id = ? AND status IN ('pending', 'running')`,
		uint32(len(records)), filePath, row.ID,
	)
	if err != nil {
		return err
	}
	if aff, _ := upd.RowsAffected(); aff != 1 {
		return ErrConflict
	}
	return tx.Commit()
}

func recoverExportTask(ctx context.Context, db *sql.DB, dir *Directory, actorID uint64, taskNo, reason string, hasFiles bool) (bool, error) {
	tx, err := beginRepeatableRead(ctx, db)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	row, err := GetTaskByNumber(ctx, tx, taskNo, true)
	if err != nil {
		return false, err
	}
	if row.RequestedBy != actorID {
		return false, &ForbiddenError{Message: "只能生成自己创建的导出文件"}
	}
	if row.Status != "pending" && row.Status != "running" {
		return false, nil
	}
	if rErr := RemoveArtifacts(dir, row); rErr != nil && hasFiles {
		return false, rErr
	}
	upd, err := tx.ExecContext(
		ctx,
		"UPDATE export_task SET status = 'failed', error_msg = ? WHERE id = ? AND status IN ('pending', 'running')",
		reason, row.ID,
	)
	if err != nil {
		return false, err
	}
	if aff, _ := upd.RowsAffected(); aff != 1 {
		return false, ErrConflict
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// OpenForDownload 持有导出行锁并验证下载者范围、脱敏规则、有效期及内容摘要，若已过期则在事务内触发到期清理。
func OpenForDownload(ctx context.Context, db *sql.DB, dir *Directory, profile *identity.AdminProfile, id uint64) (*OpenedArtifact, error) {
	tx, err := beginRepeatableRead(ctx, db)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	current, err := identity.LockManagementProfile(ctx, tx, profile, rbac.PermExportCreate)
	if err != nil {
		return nil, err
	}
	row, err := GetTaskByID(ctx, tx, id, true)
	if err != nil {
		return nil, err
	}
	if row.RequestedBy != current.ID && !current.Permits(string(rbac.PermAdminUserRead)) {
		return nil, &ForbiddenError{Message: "只能下载自己创建的导出文件"}
	}
	res, ok := FindResource(row.Resource)
	if !ok || !current.Permits(string(res.Permission)) {
		return nil, &ForbiddenError{Message: "没有下载该导出的权限"}
	}
	ds, err := scope.Lock(ctx, tx, current.ID)
	if err != nil {
		return nil, err
	}
	if res.Name == "bills" && !ds.Unrestricted {
		return nil, &ForbiddenError{Message: "当前数据范围无权下载该财务导出"}
	}
	if row.Status == "expired" {
		return nil, ErrExpired
	}
	if row.Status != "completed" || row.FilePath == nil {
		return nil, &StateError{Message: "导出尚未完成"}
	}
	if isTaskExpired(row) {
		if err := expireTask(ctx, tx, dir, row); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return nil, ErrExpired
	}
	masks, err := LoadMasks(ctx, tx, current.RoleID, res.Table)
	if err != nil {
		return nil, err
	}
	opened, err := OpenVerified(ctx, dir, row, res, ds, masks)
	if err != nil {
		return nil, err
	}
	if isTaskExpired(row) {
		_ = opened.File.Close()
		if err := expireTask(ctx, tx, dir, row); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return nil, ErrExpired
	}
	if err := tx.Commit(); err != nil {
		_ = opened.File.Close()
		return nil, err
	}
	return opened, nil
}

// RunCleanup 每小时清理已过期（expires_at <= now）的导出文件并将数据库状态标记为 expired。
func RunCleanup(ctx context.Context, db *sql.DB, dir *Directory, scanners *diagnostics.Scanners) {
	if db == nil || dir == nil {
		return
	}
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runFn := func() error {
				return cleanupBatch(ctx, db, dir)
			}
			var err error
			if scanners != nil {
				err = scanners.Run("export cleanup", runFn)
			} else {
				err = runFn()
			}
			if err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("导出清理未完成", "error", err)
			}
		}
	}
}

func cleanupBatch(ctx context.Context, db *sql.DB, dir *Directory) error {
	var ids []uint64
	if err := func() error {
		rows, err := db.QueryContext(
			ctx,
			`SELECT id FROM export_task WHERE status IN ('completed', 'failed') AND expires_at <= UTC_TIMESTAMP(3)
			 ORDER BY id LIMIT 1000`,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id uint64
			if scanErr := rows.Scan(&id); scanErr != nil {
				return scanErr
			}
			ids = append(ids, id)
		}
		return rows.Err()
	}(); err != nil {
		return err
	}

	for _, id := range ids {
		tx, err := mysql.BeginReadCommitted(ctx, db)
		if err != nil {
			return err
		}
		row, err := GetTaskByID(ctx, tx, id, true)
		if errors.Is(err, sql.ErrNoRows) {
			_ = tx.Rollback()
			continue
		}
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		if (row.Status == "completed" || row.Status == "failed") && isTaskExpired(row) {
			if err := expireTask(ctx, tx, dir, row); err != nil {
				_ = tx.Rollback()
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
		} else {
			_ = tx.Rollback()
		}
	}
	return nil
}

func expireTask(ctx context.Context, tx *sql.Tx, dir *Directory, row *Task) error {
	if err := RemoveArtifacts(dir, row); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE export_task SET status = 'expired' WHERE id = ?", row.ID)
	return err
}

func isTaskExpired(row *Task) bool {
	return row.ExpiresAt != nil && !time.Now().UTC().Before(row.ExpiresAt.UTC())
}

func taskSummary(row *Task) map[string]any {
	var exp any
	if row.ExpiresAt != nil {
		exp = row.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	return map[string]any{
		"task_no":    row.TaskNo,
		"status":     row.Status,
		"row_count":  row.RowCount,
		"expires_at": exp,
	}
}

func reasonForError(err error) string {
	var fErr *ForbiddenError
	var failErr *FailureError
	switch {
	case errors.As(err, &fErr):
		return fErr.Message
	case errors.As(err, &failErr):
		return failErr.Message
	case errors.Is(err, ErrExpired):
		return ErrExpired.Error()
	default:
		return "导出文件生成失败"
	}
}

func equalFilters(a, b map[string]any) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	ra, err1 := json.Marshal(a)
	rb, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && string(ra) == string(rb)
}

func osStatIsDir(path string) (bool, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return false, false
	}
	return info.IsDir(), info.IsDir()
}
