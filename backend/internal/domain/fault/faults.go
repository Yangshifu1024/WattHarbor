// Package fault 实现用户设备报修提交、处理进度与后台工单指派/办结闭环。
package fault

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

// MaxNoteRunes 报修说明与处理备注最大字符数。
const MaxNoteRunes = 2000

var (
	// ErrConflict 表示当前报修工单状态或指派人不满足流转前提。
	ErrConflict = errors.New("当前记录状态不允许此操作，请刷新后重试")
)

// InputErr 表示业务输入参数校验错误。
type InputErr string

func (e InputErr) Error() string { return string(e) }

// Submission 描述用户端提交的设备报修请求。
type Submission struct {
	DeviceID    string   `json:"device_id"`
	PortNo      uint8    `json:"port_no"`
	FaultType   string   `json:"fault_type"`
	Description *string  `json:"description"`
	Images      []string `json:"images"`
}

// Report 描述用户可见的报修列表条目。
type Report struct {
	ID          string     `json:"id"`
	DeviceID    string     `json:"device_id"`
	FaultType   string     `json:"fault_type"`
	Description *string    `json:"description"`
	Status      string     `json:"status"`
	ResolvedAt  *time.Time `json:"resolved_at"`
	CreatedAt   time.Time  `json:"created_at"`
}

// Progress 描述单条用户可见的报修流转事件。
type Progress struct {
	EventType  string    `json:"event_type"`
	FromStatus *string   `json:"from_status"`
	ToStatus   *string   `json:"to_status"`
	Note       *string   `json:"note"`
	CreatedAt  time.Time `json:"created_at"`
}

// AdminReport 描述管理端报修工单列表条目。
type AdminReport struct {
	Report
	UserID       *string         `json:"user_id"`
	ReportSource string          `json:"report_source"`
	AssignedTo   *string         `json:"assigned_to"`
	Images       json.RawMessage `json:"images"`
	UpdatedAt    time.Time       `json:"updated_at"`
	DeletedAt    *time.Time      `json:"deleted_at"`
}

// AdminEvent 描述管理端报修处理历史条目。
type AdminEvent struct {
	Progress
	EventID     string  `json:"event_id"`
	ActorID     *string `json:"actor_id"`
	AssignedTo  *string `json:"assigned_to"`
	UserVisible bool    `json:"user_visible"`
}

// Validate 校验用户端提交的设备报修载荷。
func (s Submission) Validate() error {
	if s.DeviceID == "" || len(s.DeviceID) > 64 {
		return InputErr("设备或故障类型无效")
	}
	switch s.FaultType {
	case "mechanical", "electrical", "communication", "display", "other":
	default:
		return InputErr("设备或故障类型无效")
	}
	if s.Description != nil && utf8.RuneCountInString(*s.Description) > MaxNoteRunes {
		return InputErr("故障描述过长")
	}
	if len(s.Images) > 9 {
		return InputErr("图片最多 9 张")
	}
	return nil
}

// SaveUserReport 在同一事务中持久化报修记录及首条用户可见事件（允许尚未纳管设备）。
func SaveUserReport(ctx context.Context, db *sql.DB, userID uint64, sub Submission) (uint64, error) {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var imgJSON any
	if sub.Images != nil {
		b, err := json.Marshal(sub.Images)
		if err != nil {
			return 0, err
		}
		imgJSON = string(b)
	}
	res, err := tx.ExecContext(
		ctx,
		`INSERT INTO device_fault_report (device_id, user_id, report_source, fault_type, description, images_json, status)
		 VALUES (?, ?, 'user', ?, ?, ?, 'open')`,
		sub.DeviceID, userID, sub.FaultType, sub.Description, imgJSON,
	)
	if err != nil {
		return 0, err
	}
	reportID, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	note := "用户提交报修"
	if err := insertEvent(ctx, tx, uint64(reportID), userID, "reported", "", "open", &userID, &note, true); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return uint64(reportID), nil
}

func insertEvent(ctx context.Context, tx *sql.Tx, reportID, actorID uint64, kind, prevStatus, nextStatus string, assignedTo *uint64, note *string, visible bool) error {
	_, err := tx.ExecContext(
		ctx,
		`INSERT INTO device_fault_report_event
		 (report_id, actor_id, event_type, from_status, to_status, assigned_to, note, user_visible)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		reportID, actorID, kind, prevStatus, nextStatus, assignedTo, note, visible,
	)
	return err
}

// ListUser 分页读取当前用户提交的报修列表。
func ListUser(ctx context.Context, db *sql.DB, userID uint64, page paging.Page) ([]Report, int64, error) {
	var total int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM device_fault_report WHERE user_id = ? AND deleted_at IS NULL", userID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := db.QueryContext(
		ctx,
		`SELECT id, device_id, CAST(fault_type AS CHAR) AS fault_type, description,
		 CAST(status AS CHAR) AS status, resolved_at, created_at FROM device_fault_report
		 WHERE user_id = ? AND deleted_at IS NULL ORDER BY id DESC LIMIT ? OFFSET ?`,
		userID, page.Size, page.Offset(),
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]Report, 0)
	for rows.Next() {
		r, err := scanReport(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, r)
	}
	return items, total, rows.Err()
}

// HistoryUser 读取当前用户指定报修单的用户可见处理进度。
func HistoryUser(ctx context.Context, db *sql.DB, userID, reportID uint64) ([]Progress, error) {
	var hit uint64
	if err := db.QueryRowContext(ctx, "SELECT id FROM device_fault_report WHERE id = ? AND user_id = ? AND deleted_at IS NULL", reportID, userID).Scan(&hit); err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(
		ctx,
		`SELECT CAST(e.event_type AS CHAR) AS event_type, e.from_status, e.to_status, e.note, e.created_at
		 FROM device_fault_report_event e JOIN device_fault_report r ON r.id = e.report_id
		 WHERE r.id = ? AND r.user_id = ? AND r.deleted_at IS NULL AND e.user_visible = TRUE ORDER BY e.id ASC`,
		reportID, userID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]Progress, 0)
	for rows.Next() {
		p, err := scanProgress(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, p)
	}
	return items, rows.Err()
}

// ListAdmin 按操作者数据范围与状态筛选分页读取后台报修列表。
func ListAdmin(ctx context.Context, db *sql.DB, actorID uint64, page paging.Page, status string) ([]AdminReport, int64, error) {
	sc, err := scope.Read(ctx, db, actorID)
	if err != nil {
		return nil, 0, err
	}
	fromWhere, args := adminFromWhere(sc, status)

	var total int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*)"+fromWhere, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	query := `SELECT f.id, f.device_id, f.user_id, CAST(f.report_source AS CHAR) AS report_source,
		 CAST(f.fault_type AS CHAR) AS fault_type, f.description, f.images_json, CAST(f.status AS CHAR) AS status,
		 f.assigned_to, f.resolved_at, f.created_at, f.updated_at, f.deleted_at` +
		fromWhere + " ORDER BY f.id DESC LIMIT ? OFFSET ?"
	qArgs := append(slices.Clone(args), page.Size, page.Offset())
	rows, err := db.QueryContext(ctx, query, qArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]AdminReport, 0)
	for rows.Next() {
		var r AdminReport
		var id uint64
		var desc sql.NullString
		var resolvedAt, deletedAt sql.NullTime
		var createdAt, updatedAt time.Time
		var uID, assignID sql.NullInt64
		var imgs sql.NullString
		if err := rows.Scan(
			&id, &r.DeviceID, &uID, &r.ReportSource, &r.FaultType, &desc, &imgs, &r.Status,
			&assignID, &resolvedAt, &createdAt, &updatedAt, &deletedAt,
		); err != nil {
			return nil, 0, err
		}
		r.ID = strconv.FormatUint(id, 10)
		if desc.Valid {
			v := desc.String
			r.Description = &v
		}
		if resolvedAt.Valid {
			t := resolvedAt.Time.UTC()
			r.ResolvedAt = &t
		}
		r.CreatedAt = createdAt.UTC()
		r.UpdatedAt = updatedAt.UTC()
		if deletedAt.Valid {
			t := deletedAt.Time.UTC()
			r.DeletedAt = &t
		}
		if uID.Valid {
			s := strconv.FormatInt(uID.Int64, 10)
			r.UserID = &s
		}
		if assignID.Valid {
			s := strconv.FormatInt(assignID.Int64, 10)
			r.AssignedTo = &s
		}
		if imgs.Valid && strings.TrimSpace(imgs.String) != "" && strings.TrimSpace(imgs.String) != "null" {
			r.Images = json.RawMessage(imgs.String)
		} else {
			r.Images = json.RawMessage("[]")
		}
		items = append(items, r)
	}
	return items, total, rows.Err()
}

// HistoryAdmin 读取指定报修单的管理端全量处理流水。
func HistoryAdmin(ctx context.Context, db *sql.DB, actorID, reportID uint64, page paging.Page) ([]AdminEvent, int64, error) {
	sc, err := scope.Read(ctx, db, actorID)
	if err != nil {
		return nil, 0, err
	}
	fromWhere, args := adminFromWhere(sc, "")
	var hit uint64
	if err := db.QueryRowContext(ctx, "SELECT f.id"+fromWhere+" AND f.id = ?", append(args, reportID)...).Scan(&hit); err != nil {
		return nil, 0, err
	}

	var total int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM device_fault_report_event WHERE report_id = ?", reportID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := db.QueryContext(
		ctx,
		`SELECT id AS event_id, actor_id, assigned_to, CAST(event_type AS CHAR) AS event_type,
		 from_status, to_status, note, created_at, user_visible
		 FROM device_fault_report_event WHERE report_id = ? ORDER BY id DESC LIMIT ? OFFSET ?`,
		reportID, page.Size, page.Offset(),
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]AdminEvent, 0)
	for rows.Next() {
		var e AdminEvent
		var evID uint64
		var actID, assignID sql.NullInt64
		var fromSt, toSt, note sql.NullString
		var created time.Time
		if err := rows.Scan(&evID, &actID, &assignID, &e.EventType, &fromSt, &toSt, &note, &created, &e.UserVisible); err != nil {
			return nil, 0, err
		}
		e.EventID = strconv.FormatUint(evID, 10)
		if actID.Valid {
			s := strconv.FormatInt(actID.Int64, 10)
			e.ActorID = &s
		}
		if assignID.Valid {
			s := strconv.FormatInt(assignID.Int64, 10)
			e.AssignedTo = &s
		}
		if fromSt.Valid {
			v := fromSt.String
			e.FromStatus = &v
		}
		if toSt.Valid {
			v := toSt.String
			e.ToStatus = &v
		}
		if note.Valid {
			v := note.String
			e.Note = &v
		}
		e.CreatedAt = created.UTC()
		items = append(items, e)
	}
	return items, total, rows.Err()
}

// DispatchRequest 描述后台指派或改派报修工单参数。
type DispatchRequest struct {
	AssignedTo uint64  `json:"assigned_to"`
	Note       *string `json:"note"`
}

// ResolutionRequest 描述后台标记修复或关闭报修工单参数。
type ResolutionRequest struct {
	Status string  `json:"status"`
	Note   *string `json:"note"`
}

// DispatchApply 校验被指派人与设备数据范围后，推进或幂等保留工单为 `dispatched` 并审计。
func DispatchApply(ctx context.Context, db *sql.DB, actor audit.Actor, reportID uint64, reqID string, in DispatchRequest) error {
	if in.AssignedTo == 0 || (in.Note != nil && utf8.RuneCountInString(*in.Note) > MaxNoteRunes) {
		return InputErr("请指定有效人员，备注最多 2000 字")
	}
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	row, err := lockReportInScope(ctx, tx, actor.ID, reportID)
	if err != nil {
		return err
	}
	eligible, err := assigneeHasFaultResolve(ctx, tx, in.AssignedTo)
	if err != nil {
		return err
	}
	if !eligible {
		return InputErr("指派账号不存在、未启用或无故障处理权限")
	}
	assigneeScope, err := scope.Read(ctx, tx, in.AssignedTo)
	if err != nil {
		return err
	}
	can, err := scopeCanAccessDevice(ctx, tx, assigneeScope, row.DeviceID)
	if err != nil {
		return err
	}
	if !can {
		return InputErr("指派账号不在该设备数据范围内")
	}
	if row.Status != "open" && row.Status != "dispatched" {
		return ErrConflict
	}
	if row.AssignedTo != nil && *row.AssignedTo == in.AssignedTo {
		return tx.Commit()
	}

	kind := "dispatched"
	if row.AssignedTo != nil {
		kind = "reassigned"
	}
	if _, err := tx.ExecContext(ctx, "UPDATE device_fault_report SET status = 'dispatched', assigned_to = ? WHERE id = ?", in.AssignedTo, reportID); err != nil {
		return err
	}
	if err := insertEvent(ctx, tx, reportID, actor.ID, kind, row.Status, "dispatched", &in.AssignedTo, in.Note, true); err != nil {
		return err
	}
	if err := audit.Append(ctx, tx, actor, audit.Change{
		Module:    "device_fault_report",
		Action:    kind,
		TargetID:  reportID,
		RequestID: reqID,
		Before:    row,
		After:     in,
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// ResolveApply 仅允许当前指派人按 `dispatched -> fixed -> closed` 顺序办结工单并审计。
func ResolveApply(ctx context.Context, db *sql.DB, actor audit.Actor, reportID uint64, reqID string, in ResolutionRequest) error {
	if (in.Status != "fixed" && in.Status != "closed") ||
		(in.Note != nil && utf8.RuneCountInString(*in.Note) > MaxNoteRunes) ||
		(in.Status == "fixed" && (in.Note == nil || strings.TrimSpace(*in.Note) == "")) {
		return InputErr("状态无效或缺少修复说明")
	}
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	row, err := lockReportInScope(ctx, tx, actor.ID, reportID)
	if err != nil {
		return err
	}
	if row.AssignedTo == nil || *row.AssignedTo != actor.ID {
		return ErrConflict
	}
	if row.Status == in.Status {
		return tx.Commit()
	}
	validTransition := (row.Status == "dispatched" && in.Status == "fixed") || (row.Status == "fixed" && in.Status == "closed")
	if !validTransition {
		return ErrConflict
	}
	if _, err := tx.ExecContext(ctx, "UPDATE device_fault_report SET status = ?, resolved_at = UTC_TIMESTAMP(3) WHERE id = ?", in.Status, reportID); err != nil {
		return err
	}
	if err := insertEvent(ctx, tx, reportID, actor.ID, in.Status, row.Status, in.Status, &actor.ID, in.Note, true); err != nil {
		return err
	}
	if err := audit.Append(ctx, tx, actor, audit.Change{
		Module:    "device_fault_report",
		Action:    in.Status,
		TargetID:  reportID,
		RequestID: reqID,
		Before:    row,
		After:     in,
	}); err != nil {
		return err
	}
	return tx.Commit()
}

type lockedFaultReport struct {
	ID         uint64  `json:"ID"`
	DeviceID   string  `json:"DeviceID"`
	Status     string  `json:"Status"`
	AssignedTo *uint64 `json:"AssignedTo"`
}

func lockReportInScope(ctx context.Context, tx *sql.Tx, actorID, reportID uint64) (lockedFaultReport, error) {
	sc, err := scope.Read(ctx, tx, actorID)
	if err != nil {
		return lockedFaultReport{}, err
	}
	var row lockedFaultReport
	var assigned sql.NullInt64
	if err := tx.QueryRowContext(
		ctx,
		"SELECT device_id, CAST(status AS CHAR), assigned_to FROM device_fault_report WHERE id = ? AND deleted_at IS NULL FOR UPDATE",
		reportID,
	).Scan(&row.DeviceID, &row.Status, &assigned); err != nil {
		return lockedFaultReport{}, err
	}
	row.ID = reportID
	if assigned.Valid {
		v := uint64(assigned.Int64)
		row.AssignedTo = &v
	}
	can, err := scopeCanAccessDevice(ctx, tx, sc, row.DeviceID)
	if err != nil {
		return lockedFaultReport{}, err
	}
	if !can {
		return lockedFaultReport{}, sql.ErrNoRows
	}
	return row, nil
}

func assigneeHasFaultResolve(ctx context.Context, tx *sql.Tx, assigneeID uint64) (bool, error) {
	var roleCode string
	err := tx.QueryRowContext(
		ctx,
		`SELECT r.code FROM admin_user a JOIN role r ON r.id = a.role_id AND r.deleted_at IS NULL
		 WHERE a.id = ? AND a.deleted_at IS NULL AND a.status = 'active' LIMIT 1`,
		assigneeID,
	).Scan(&roleCode)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if r, ok := rbac.ParseRole(roleCode); ok {
		return slices.Contains(rbac.PermissionCodes(r), string(rbac.PermFaultResolve)), nil
	}
	return false, nil
}

func scopeCanAccessDevice(ctx context.Context, tx *sql.Tx, sc scope.DataScope, deviceID string) (bool, error) {
	if sc.Unrestricted {
		return true, nil
	}
	q := "SELECT EXISTS (SELECT 1 FROM device_meta d WHERE d.deleted_at IS NULL AND d.device_id = ?"
	args := []any{deviceID}
	if frag, fArgs := sc.RestrictStations("d.station_id"); frag != "" {
		q += frag
		args = append(args, fArgs...)
	}
	if frag, fArgs := sc.RestrictVendors("d.vendor_id"); frag != "" {
		q += frag
		args = append(args, fArgs...)
	}
	q += ")"
	var ok bool
	err := tx.QueryRowContext(ctx, q, args...).Scan(&ok)
	return ok, err
}

func adminFromWhere(sc scope.DataScope, status string) (string, []any) {
	q := " FROM device_fault_report f"
	var args []any
	if !sc.Unrestricted {
		q += " JOIN device_meta d ON d.device_id = f.device_id AND d.deleted_at IS NULL"
	}
	q += " WHERE f.deleted_at IS NULL"
	if frag, fArgs := sc.RestrictStations("d.station_id"); frag != "" {
		q += frag
		args = append(args, fArgs...)
	}
	if frag, fArgs := sc.RestrictVendors("d.vendor_id"); frag != "" {
		q += frag
		args = append(args, fArgs...)
	}
	if status != "" {
		q += " AND f.status = ?"
		args = append(args, status)
	}
	return q, args
}

func scanReport(rows *sql.Rows) (Report, error) {
	var r Report
	var id uint64
	var desc sql.NullString
	var resolved sql.NullTime
	var created time.Time
	if err := rows.Scan(&id, &r.DeviceID, &r.FaultType, &desc, &r.Status, &resolved, &created); err != nil {
		return Report{}, err
	}
	r.ID = strconv.FormatUint(id, 10)
	if desc.Valid {
		v := desc.String
		r.Description = &v
	}
	if resolved.Valid {
		t := resolved.Time.UTC()
		r.ResolvedAt = &t
	}
	r.CreatedAt = created.UTC()
	return r, nil
}

func scanProgress(rows *sql.Rows) (Progress, error) {
	var p Progress
	var fromSt, toSt, note sql.NullString
	var created time.Time
	if err := rows.Scan(&p.EventType, &fromSt, &toSt, &note, &created); err != nil {
		return Progress{}, err
	}
	if fromSt.Valid {
		v := fromSt.String
		p.FromStatus = &v
	}
	if toSt.Valid {
		v := toSt.String
		p.ToStatus = &v
	}
	if note.Valid {
		v := note.String
		p.Note = &v
	}
	p.CreatedAt = created.UTC()
	return p, nil
}
