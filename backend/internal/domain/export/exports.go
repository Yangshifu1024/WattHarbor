package export

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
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

// CreateAndRun 同步认领导出任务并在授权事务外生成 CSV/XLSX 与范围证明文件，最终返回任务摘要。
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
	genErr := generateExportFile(ctx, dir, profile, row, res, &owned, &hasFiles, (*Document).Write)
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

type exportAccess struct {
	row   *Task
	res   *Resource
	scope scope.DataScope
	masks []string
}

// lockExportAccess 只在短事务内调用，沿用账号、任务、范围和脱敏配置的锁顺序。
func lockExportAccess(ctx context.Context, profile *identity.AdminProfile, id uint64, creating bool) (*exportAccess, error) {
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
	if creating && row.RequestedBy != current.ID {
		return nil, &ForbiddenError{Message: "只能生成自己创建的导出文件"}
	}
	if !TaskVisible(row, current, ds) {
		return nil, sql.ErrNoRows
	}
	res, ok := FindResource(row.Resource)
	if !ok || !current.Permits(string(res.Permission)) || (res.Name == "bills" && !ds.Unrestricted) {
		return nil, &ForbiddenError{Message: "没有访问该导出资源的权限"}
	}
	masks, err := LoadMasksCtx(ctx, current.RoleID, res.Table)
	if err != nil {
		return nil, err
	}
	return &exportAccess{row: row, res: res, scope: ds, masks: masks}, nil
}

func generateExportFile(ctx context.Context, dir *Directory, profile *identity.AdminProfile, task *Task, res *Resource, owned, hasFiles *bool, write func(*Document, context.Context, *Directory) (string, error)) error {
	read := func(ctx context.Context) (*exportAccess, error) { return lockExportAccess(ctx, profile, task.ID, true) }
	snapshot, err := db.TransactionValue(ctx, read)
	if err != nil {
		return err
	}
	if snapshot.row.Status != "pending" && snapshot.row.Status != "running" {
		return nil
	}
	*owned = true
	if snapshot.row.Resource != res.Name {
		return ErrConflict
	}
	if isTaskExpired(snapshot.row) {
		return ErrExpired
	}
	doc, err := prepareDocument(ctx, snapshot.row, res, snapshot.scope, snapshot.masks)
	if err != nil {
		return err
	}
	// 同一个任务的重试也使用独立暂存目录。只有拿到行锁并通过最终授权复核的请求能发布文件。
	base := filepath.Join(dir.Path(), "v1")
	stagingRoot := filepath.Join(base, "."+doc.DataName+".staging")
	if err := os.MkdirAll(stagingRoot, 0o700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(stagingRoot, "attempt-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	if _, err = write(doc, ctx, NewDirectory(stage)); err != nil {
		return err
	}
	return db.Transaction(ctx, func(ctx context.Context) error {
		current, err := read(ctx)
		if err != nil {
			return err
		}
		row := current.row
		if row.Status != "pending" && row.Status != "running" {
			return nil
		}
		if isTaskExpired(row) {
			return ErrExpired
		}
		if row.Resource != doc.Proof.Resource || row.FileFormat != doc.Proof.Format {
			return ErrConflict
		}
		if err := doc.Proof.allow(current.res, current.scope, current.masks); err != nil {
			return err
		}
		filePath := filepath.Join(base, doc.DataName)
		for _, name := range []string{doc.DataName, doc.ProofName} {
			if err := os.Rename(filepath.Join(stage, "v1", name), filepath.Join(base, name)); err != nil {
				return err
			}
			*hasFiles = true
		}
		aff, err := db.Table("export_task").
			WhereEq("id", row.ID).
			WhereIn("status", []string{"pending", "running"}).
			Update(ctx, db.Values{
				"status":       "completed",
				"row_count":    doc.Proof.RowCount,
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

func prepareDocument(ctx context.Context, row *Task, res *Resource, ds scope.DataScope, masks []string) (*Document, error) {
	var filter map[string]any
	if row.FilterJSON != nil && strings.TrimSpace(*row.FilterJSON) != "" && strings.TrimSpace(*row.FilterJSON) != "null" {
		if err := json.Unmarshal([]byte(*row.FilterJSON), &filter); err != nil {
			return nil, err
		}
	}
	if ctx.Err() != nil {
		return nil, &FailureError{Message: "导出请求已取消"}
	}

	records, err := QueryRecordsCtx(ctx, res, ds, filter, masks)
	if err != nil {
		return nil, err
	}
	if len(records) > MaxRows {
		return nil, &FailureError{Message: "导出超过 50000 行，请缩小范围"}
	}
	return NewDocument(row, res, ds, masks, records)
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

// OpenForDownload 在事务外校验内容摘要，并在交付打开的文件前复核下载者权限、范围、脱敏规则和有效期。
func OpenForDownload(ctx context.Context, sqlDB *sql.DB, dir *Directory, profile *identity.AdminProfile, id uint64) (*OpenedArtifact, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, err
		}
	}
	// 两次短事务分别在读取文件前和交付句柄前核实授权。耗时的 SHA-256 在事务外计算。
	check := func() (*exportAccess, error) {
		access, err := db.TransactionValue(ctx, func(ctx context.Context) (*exportAccess, error) {
			current, err := lockExportAccess(ctx, profile, id, false)
			if err != nil {
				return nil, err
			}
			row := current.row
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
				return nil, nil
			}
			return current, nil
		})
		if err == nil && access == nil {
			return nil, ErrExpired
		}
		return access, err
	}
	initial, err := check()
	if err != nil {
		return nil, err
	}
	opened, err := OpenVerified(ctx, dir, initial.row, initial.res, initial.scope, initial.masks)
	if err != nil {
		return nil, err
	}
	current, err := check()
	if err == nil {
		if current.row.TaskNo != opened.proof.TaskNo || current.row.RowCount != opened.proof.RowCount || *current.row.FilePath != *initial.row.FilePath {
			err = ErrInvalidArtifact
		} else {
			err = opened.proof.allow(current.res, current.scope, current.masks)
		}
	}
	if err != nil {
		_ = opened.File.Close()
		return nil, err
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
