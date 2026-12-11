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

	"go.laravel.com/db"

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

type exportTaskEntity struct {
	ID          uint64     `db:"id"`
	TaskNo      string     `db:"task_no"`
	Resource    string     `db:"resource"`
	FileFormat  string     `db:"file_format"`
	Status      string     `db:"status"`
	RequestedBy uint64     `db:"requested_by"`
	FilterJSON  *string    `db:"filter_json"`
	RowCount    uint32     `db:"row_count"`
	FilePath    *string    `db:"file_path"`
	ErrorMsg    *string    `db:"error_msg"`
	ExpiresAt   *time.Time `db:"expires_at"`
	CreatedAt   time.Time  `db:"created_at"`
	CompletedAt *time.Time `db:"completed_at"`
}

func (exportTaskEntity) TableName() string { return "export_task" }

func (e exportTaskEntity) toTask() Task {
	t := Task{
		ID:          e.ID,
		TaskNo:      e.TaskNo,
		Resource:    e.Resource,
		FileFormat:  e.FileFormat,
		Status:      e.Status,
		RequestedBy: e.RequestedBy,
		FilterJSON:  e.FilterJSON,
		RowCount:    e.RowCount,
		FilePath:    e.FilePath,
		ErrorMsg:    e.ErrorMsg,
		CreatedAt:   e.CreatedAt.UTC(),
	}
	if e.ExpiresAt != nil {
		v := e.ExpiresAt.UTC()
		t.ExpiresAt = &v
	}
	if e.CompletedAt != nil {
		v := e.CompletedAt.UTC()
		t.CompletedAt = &v
	}
	return t
}

func taskQuery() *db.Query {
	return db.Table("export_task").
		Select("id", "task_no", "resource", "requested_by", "row_count", "file_path", "error_msg", "expires_at", "created_at", "completed_at").
		SelectRaw("CAST(file_format AS CHAR) AS file_format").
		SelectRaw("CAST(status AS CHAR) AS status").
		SelectRaw("CAST(filter_json AS CHAR) AS filter_json")
}

// TaskVisible 判断管理员是否可以查看自己的任务或具有跨账号查看权限。
func TaskVisible(task *Task, profile *identity.AdminProfile, ds scope.DataScope) bool {
	return task.RequestedBy == profile.ID || canReadOthersTasks(profile, ds)
}

func canReadOthersTasks(profile *identity.AdminProfile, ds scope.DataScope) bool {
	// 任务列表和筛选元数据也会透露导出范围。只有全局范围有管理权限的账号可以跨创建人查看。
	return ds.Unrestricted && profile.Permits(string(rbac.PermAdminUserRead))
}

// ListTasks 分页查询导出任务列表，可选按 status 过滤。
func ListTasks(ctx context.Context, sqlDB *sql.DB, page paging.Page, status, keyword string, profile *identity.AdminProfile) ([]Task, int64, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	ds, err := scope.ReadCtx(ctx, profile.ID)
	if err != nil {
		return nil, 0, err
	}
	q := taskQuery()
	if !canReadOthersTasks(profile, ds) {
		q = q.WhereEq("requested_by", profile.ID)
	}
	if keyword != "" {
		match := paging.LikePattern(keyword)
		q = q.WhereRaw("(task_no LIKE ? ESCAPE '!' OR resource LIKE ? ESCAPE '!')", match, match)
	}
	if status != "" {
		q = q.WhereEq("status", status)
	}
	total, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	rows, err := q.OrderByDesc("id").
		Limit(int(page.Size)).
		Offset(int(page.Offset())).
		Get[exportTaskEntity](ctx)
	if err != nil {
		return nil, 0, err
	}
	items := make([]Task, 0, len(rows))
	for _, r := range rows {
		items = append(items, r.toTask())
	}
	return items, int64(total), nil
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

// GetTaskByIDCtx 在当前上下文中按主键读取导出任务详情；lock=true 时在写事务内加 FOR UPDATE。
func GetTaskByIDCtx(ctx context.Context, id uint64, lock bool) (*Task, error) {
	q := taskQuery().WhereEq("id", id)
	if lock {
		q = q.LockForUpdate()
	}
	row, err := q.First[exportTaskEntity](ctx)
	if err != nil {
		return nil, err
	}
	t := row.toTask()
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

// GetTaskByNumberCtx 在当前上下文中按唯一任务编号读取导出任务；lock=true 时加 FOR UPDATE。
func GetTaskByNumberCtx(ctx context.Context, number string, lock bool) (*Task, error) {
	q := taskQuery().WhereEq("task_no", number)
	if lock {
		q = q.LockForUpdate()
	}
	row, err := q.First[exportTaskEntity](ctx)
	if err != nil {
		return nil, err
	}
	t := row.toTask()
	return &t, nil
}

// LoadMasksCtx 在当前上下文事务内读取角色对应数据表的受控脱敏字段清单（FOR SHARE）。
func LoadMasksCtx(ctx context.Context, roleID uint64, tableName string) ([]string, error) {
	return db.Table("admin_field_mask").
		Select("field").
		WhereEq("role_id", roleID).
		WhereEq("resource", tableName).
		SharedLock().
		Get[string](ctx)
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
	sqlDB *sql.DB,
	dir *Directory,
	profile *identity.AdminProfile,
	clientIP, reqID, taskNo string,
	in CreateRequest,
	res *Resource,
) (map[string]any, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, err
		}
	}
	row, err := claimExportTask(ctx, profile, clientIP, reqID, taskNo, in, res)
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
	genErr := generateExportFile(ctx, dir, profile, taskNo, res, &owned, &hasFiles)
	if genErr != nil {
		if !owned {
			return nil, genErr
		}
		slog.Warn("导出任务未完成", "task_no", taskNo, "error", genErr)
		reason := reasonForError(genErr)
		recCtx, cancel := context.WithTimeout(db.Outside(ctx), 5*time.Second)
		defer cancel()
		failed, recErr := recoverExportTask(recCtx, dir, profile.ID, taskNo, reason, hasFiles)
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
	updated, err := GetTaskByNumberCtx(ctx, taskNo, false)
	if err != nil {
		return nil, err
	}
	return taskSummary(updated), nil
}

func claimExportTask(
	ctx context.Context,
	profile *identity.AdminProfile,
	clientIP, reqID, taskNo string,
	in CreateRequest,
	res *Resource,
) (*Task, error) {
	return db.TransactionValue(ctx, func(ctx context.Context) (*Task, error) {
		current, err := identity.LockManagementProfileCtx(ctx, profile, rbac.PermExportCreate)
		if err != nil {
			return nil, err
		}
		if !current.Permits(string(res.Permission)) {
			return nil, &ForbiddenError{Message: "没有导出该资源的权限"}
		}
		ds, err := scope.LockCtx(ctx, current.ID)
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
		inserted, err := db.Table("export_task").InsertOrIgnore(ctx, db.Values{
			"task_no":      taskNo,
			"resource":     res.Name,
			"file_format":  in.Format,
			"status":       "pending",
			"requested_by": current.ID,
			"filter_json":  filterArg,
			"expires_at":   expiresAt,
		})
		if err != nil {
			return nil, err
		}

		row, err := GetTaskByNumberCtx(ctx, taskNo, true)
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
			if err := audit.AppendCtx(ctx, audit.Actor{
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
		return row, nil
	})
}

func generateExportFile(
	ctx context.Context,
	dir *Directory,
	profile *identity.AdminProfile,
	taskNo string,
	res *Resource,
	owned, hasFiles *bool,
) error {
	return db.Transaction(ctx, func(ctx context.Context) error {
		current, err := identity.LockManagementProfileCtx(ctx, profile, rbac.PermExportCreate)
		if err != nil {
			return err
		}
		row, err := GetTaskByNumberCtx(ctx, taskNo, true)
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
		ds, err := scope.LockCtx(ctx, current.ID)
		if err != nil {
			return err
		}
		if res.Name == "bills" && !ds.Unrestricted {
			return &ForbiddenError{Message: "该财务资源只允许全局数据范围导出"}
		}
		masks, err := LoadMasksCtx(ctx, current.RoleID, res.Table)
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

		records, err := QueryRecordsCtx(ctx, res, ds, periodPtr, masks)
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

		aff, err := db.Table("export_task").
			WhereEq("id", row.ID).
			WhereIn("status", []string{"pending", "running"}).
			Update(ctx, db.Values{
				"status":       "completed",
				"row_count":    uint32(len(records)),
				"file_path":    filePath,
				"completed_at": db.Raw("UTC_TIMESTAMP(3)"),
				"error_msg":    nil,
			})
		if err != nil {
			return err
		}
		if aff != 1 {
			return ErrConflict
		}
		return nil
	})
}

func recoverExportTask(ctx context.Context, dir *Directory, actorID uint64, taskNo, reason string, hasFiles bool) (bool, error) {
	return db.TransactionValue(ctx, func(ctx context.Context) (bool, error) {
		row, err := GetTaskByNumberCtx(ctx, taskNo, true)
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
		aff, err := db.Table("export_task").
			WhereEq("id", row.ID).
			WhereIn("status", []string{"pending", "running"}).
			Update(ctx, db.Values{
				"status":    "failed",
				"error_msg": reason,
			})
		if err != nil {
			return false, err
		}
		if aff != 1 {
			return false, ErrConflict
		}
		return true, nil
	})
}

// OpenForDownload 持有导出行锁并验证下载者范围、脱敏规则、有效期及内容摘要，若已过期则在事务内触发到期清理。
func OpenForDownload(ctx context.Context, sqlDB *sql.DB, dir *Directory, profile *identity.AdminProfile, id uint64) (*OpenedArtifact, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, err
		}
	}
	var expired bool
	opened, err := db.TransactionValue(ctx, func(ctx context.Context) (*OpenedArtifact, error) {
		current, err := identity.LockManagementProfileCtx(ctx, profile, rbac.PermExportCreate)
		if err != nil {
			return nil, err
		}
		row, err := GetTaskByIDCtx(ctx, id, true)
		if err != nil {
			return nil, err
		}
		ds, err := scope.LockCtx(ctx, current.ID)
		if err != nil {
			return nil, err
		}
		if !TaskVisible(row, current, ds) {
			return nil, sql.ErrNoRows
		}
		res, ok := FindResource(row.Resource)
		if !ok || !current.Permits(string(res.Permission)) {
			return nil, &ForbiddenError{Message: "没有下载该导出的权限"}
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
			if err := expireTaskCtx(ctx, dir, row); err != nil {
				return nil, err
			}
			expired = true
			return nil, nil
		}
		masks, err := LoadMasksCtx(ctx, current.RoleID, res.Table)
		if err != nil {
			return nil, err
		}
		opened, err := OpenVerified(ctx, dir, row, res, ds, masks)
		if err != nil {
			return nil, err
		}
		if isTaskExpired(row) {
			_ = opened.File.Close()
			if err := expireTaskCtx(ctx, dir, row); err != nil {
				return nil, err
			}
			expired = true
			return nil, nil
		}
		return opened, nil
	})
	if err != nil {
		if opened != nil && opened.File != nil {
			_ = opened.File.Close()
		}
		return nil, err
	}
	if expired {
		return nil, ErrExpired
	}
	return opened, nil
}

// RunCleanup 每小时清理已过期（expires_at <= now）的导出文件并将数据库状态标记为 expired。
func RunCleanup(ctx context.Context, sqlDB *sql.DB, dir *Directory, scanners *diagnostics.Scanners) {
	if (!mysql.HasDB(ctx) && sqlDB == nil) || dir == nil {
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
				batchCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
				defer cancel()
				return cleanupBatch(batchCtx, sqlDB, dir)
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

func cleanupBatch(ctx context.Context, sqlDB *sql.DB, dir *Directory) error {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return err
		}
	}
	// 游标越过失败项，满页继续扫描，单项错误留到下一轮重试。
	var firstErr error
	var after uint64
	for {
		next, err := cleanupPage(ctx, dir, after)
		if firstErr == nil {
			firstErr = err
		}
		if next == 0 {
			return firstErr
		}
		after = next
	}
}

func cleanupPage(ctx context.Context, dir *Directory, after uint64) (uint64, error) {
	ids, err := db.Table("export_task").
		Select("id").
		WhereIn("status", []string{"completed", "failed", "pending", "running"}).
		WhereRaw("expires_at <= UTC_TIMESTAMP(3)").
		OrderBy("id").
		Limit(1000).
		WhereGt("id", after).
		Get[uint64](ctx)
	if err != nil {
		return 0, err
	}

	var firstErr error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return 0, errors.Join(firstErr, err)
		}
		if err := db.Transaction(mysql.ReadCommitted(ctx), func(ctx context.Context) error {
			row, err := GetTaskByIDCtx(ctx, id, true)
			if db.IsNotFound(err) {
				return nil
			}
			if err != nil {
				return err
			}
			// 持有任务行锁后按最新状态和期限复核，避免误清理已发生变化的任务。
			if row.Status != "expired" && isTaskExpired(row) {
				return expireTaskCtx(ctx, dir, row)
			}
			return nil
		}); err != nil {
			slog.Warn("过期导出清理失败，将在下轮重试", "task_id", id, "error", err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if len(ids) < 1000 {
		return 0, firstErr
	}
	return ids[len(ids)-1], firstErr
}

func expireTaskCtx(ctx context.Context, dir *Directory, row *Task) error {
	if err := RemoveArtifacts(dir, row); err != nil {
		return err
	}
	_, err := db.Table("export_task").
		WhereEq("id", row.ID).
		Update(ctx, db.Values{"status": "expired"})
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
