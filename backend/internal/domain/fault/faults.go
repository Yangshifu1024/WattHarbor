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

	"go.laravel.com/db"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/kit/weburl"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/protocol/dc589"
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
	PortNo      *uint8     `json:"port_no"`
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
	AssigneeName *string         `json:"assignee_name"`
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
	if s.PortNo > dc589.MaxPortCount {
		return InputErr("端口编号超出范围")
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
	for _, image := range s.Images {
		if !weburl.ValidHTTPS(image, 512) {
			return InputErr("报修图片必须为有效的 HTTPS 地址")
		}
	}
	return nil
}

// SaveUserReport 在同一事务中持久化报修记录及首条用户可见事件（允许尚未纳管设备）。
func SaveUserReport(ctx context.Context, sqlDB *sql.DB, userID uint64, sub Submission) (uint64, error) {
	if err := sub.Validate(); err != nil {
		return 0, err
	}
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return 0, err
		}
	}
	return db.TransactionValue(mysql.ReadCommitted(ctx), func(ctx context.Context) (uint64, error) {
		if sub.PortNo != 0 {
			count, err := db.Table("device").WhereEq("live_device_id", sub.DeviceID).Value[uint8](ctx, "port_count")
			if err != nil && !db.IsNotFound(err) {
				return 0, err
			}
			if err == nil && sub.PortNo > count {
				return 0, InputErr("端口编号超出该设备范围")
			}
		}
		var imgJSON any
		if sub.Images != nil {
			b, err := json.Marshal(sub.Images)
			if err != nil {
				return 0, err
			}
			imgJSON = string(b)
		}
		var portNo *uint8
		if sub.PortNo != 0 {
			portNo = &sub.PortNo
		}
		reportID, err := db.Table("device_fault_report").InsertGetID(ctx, db.Values{
			"device_id":     sub.DeviceID,
			"port_no":       portNo,
			"user_id":       userID,
			"report_source": "user",
			"fault_type":    sub.FaultType,
			"description":   sub.Description,
			"images_json":   imgJSON,
			"status":        "open",
		})
		if err != nil {
			return 0, err
		}
		note := "用户提交报修"
		if err := insertEventCtx(ctx, uint64(reportID), userID, "reported", "", "open", nil, &note, true); err != nil {
			return 0, err
		}
		return uint64(reportID), nil
	})
}

func insertEventCtx(ctx context.Context, reportID, actorID uint64, kind, prevStatus, nextStatus string, assignedTo *uint64, note *string, visible bool) error {
	return db.Table("device_fault_report_event").Insert(ctx, db.Values{
		"report_id":    reportID,
		"actor_id":     actorID,
		"event_type":   kind,
		"from_status":  prevStatus,
		"to_status":    nextStatus,
		"assigned_to":  assignedTo,
		"note":         note,
		"user_visible": visible,
	})
}

// ListUser 分页读取当前用户提交的报修列表。
func ListUser(ctx context.Context, sqlDB *sql.DB, userID uint64, page paging.Page) ([]Report, int64, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	q := db.Table("device_fault_report").
		WhereEq("user_id", userID).
		WhereNull("deleted_at")
	total, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	rows, err := q.Select("id", "device_id", "port_no", "description", "resolved_at", "created_at").
		SelectRaw("CAST(fault_type AS CHAR) AS fault_type").
		SelectRaw("CAST(status AS CHAR) AS status").
		OrderByDesc("id").
		Limit(int(page.Size)).
		Offset(int(page.Offset())).
		Get[userFaultReportEntity](ctx)
	if err != nil {
		return nil, 0, err
	}

	items := make([]Report, 0, len(rows))
	for _, r := range rows {
		it := Report{
			ID:          strconv.FormatUint(r.ID, 10),
			DeviceID:    r.DeviceID,
			PortNo:      r.PortNo,
			FaultType:   r.FaultType,
			Description: r.Description,
			Status:      r.Status,
			CreatedAt:   r.CreatedAt.UTC(),
		}
		if r.ResolvedAt != nil {
			t := r.ResolvedAt.UTC()
			it.ResolvedAt = &t
		}
		items = append(items, it)
	}
	return items, int64(total), nil
}

// HistoryUser 读取当前用户指定报修单的用户可见处理进度。
func HistoryUser(ctx context.Context, sqlDB *sql.DB, userID, reportID uint64) ([]Progress, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, err
		}
	}
	if _, err := db.Table("device_fault_report").
		Select("id").
		WhereEq("id", reportID).
		WhereEq("user_id", userID).
		WhereNull("deleted_at").
		First[uint64](ctx); err != nil {
		return nil, err
	}
	rows, err := db.Table("device_fault_report_event as e").
		Join("device_fault_report as r", "r.id", "=", "e.report_id").
		Select("e.from_status", "e.to_status", "e.note", "e.created_at").
		SelectRaw("CAST(e.event_type AS CHAR) AS event_type").
		WhereEq("r.id", reportID).
		WhereEq("r.user_id", userID).
		WhereNull("r.deleted_at").
		WhereEq("e.user_visible", true).
		OrderBy("e.id").
		Get[faultProgressEntity](ctx)
	if err != nil {
		return nil, err
	}

	items := make([]Progress, 0, len(rows))
	for _, p := range rows {
		items = append(items, Progress{
			EventType:  p.EventType,
			FromStatus: p.FromStatus,
			ToStatus:   p.ToStatus,
			Note:       p.Note,
			CreatedAt:  p.CreatedAt.UTC(),
		})
	}
	return items, nil
}

// ListAdmin 按操作者数据范围与状态筛选分页读取后台报修列表。
func ListAdmin(ctx context.Context, sqlDB *sql.DB, actorID uint64, page paging.Page, status, keyword string) ([]AdminReport, int64, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	sc, err := scope.ReadCtx(ctx, actorID)
	if err != nil {
		return nil, 0, err
	}
	q := adminFaultQuery(sc, status)
	if keyword != "" {
		match := paging.LikePattern(keyword)
		q = q.WhereRaw("(f.device_id LIKE ? ESCAPE '!' OR f.description LIKE ? ESCAPE '!')", match, match)
	}
	total, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	rows, err := q.LeftJoinOn("admin_user as assignee", func(j *db.Query) *db.Query {
		return j.WhereColumn("assignee.id", "=", "f.assigned_to").WhereNull("assignee.deleted_at")
	}).Select("f.id", "f.device_id", "f.port_no", "f.user_id", "f.description", "f.images_json", "f.assigned_to", "f.resolved_at", "f.created_at", "f.updated_at", "f.deleted_at").
		SelectRaw("COALESCE(NULLIF(assignee.display_name, ''), assignee.username) AS assignee_name").
		SelectRaw("CAST(f.report_source AS CHAR) AS report_source").
		SelectRaw("CAST(f.fault_type AS CHAR) AS fault_type").
		SelectRaw("CAST(f.status AS CHAR) AS status").
		OrderByDesc("f.id").
		Limit(int(page.Size)).
		Offset(int(page.Offset())).
		Get[adminFaultReportEntity](ctx)
	if err != nil {
		return nil, 0, err
	}

	items := make([]AdminReport, 0, len(rows))
	for _, row := range rows {
		r := AdminReport{
			Report: Report{
				ID:          strconv.FormatUint(row.ID, 10),
				DeviceID:    row.DeviceID,
				PortNo:      row.PortNo,
				FaultType:   row.FaultType,
				Description: row.Description,
				Status:      row.Status,
				CreatedAt:   row.CreatedAt.UTC(),
			},
			ReportSource: row.ReportSource,
			AssigneeName: row.AssigneeName,
			UpdatedAt:    row.UpdatedAt.UTC(),
		}
		if row.ResolvedAt != nil {
			t := row.ResolvedAt.UTC()
			r.ResolvedAt = &t
		}
		if row.DeletedAt != nil {
			t := row.DeletedAt.UTC()
			r.DeletedAt = &t
		}
		if row.UserID != nil {
			s := strconv.FormatInt(*row.UserID, 10)
			r.UserID = &s
		}
		if row.AssignedTo != nil {
			s := strconv.FormatInt(*row.AssignedTo, 10)
			r.AssignedTo = &s
		}
		if row.ImagesJSON != nil && strings.TrimSpace(*row.ImagesJSON) != "" && strings.TrimSpace(*row.ImagesJSON) != "null" {
			r.Images = json.RawMessage(*row.ImagesJSON)
		} else {
			r.Images = json.RawMessage("[]")
		}
		items = append(items, r)
	}
	return items, int64(total), nil
}

// AssigneeReply 提供派单需要的账号编号和名称。编号使用十进制字符串保留精度。
type AssigneeReply struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ListAssignees 读取当前操作者可见工单的有效候选人，过滤角色权限和设备数据范围。
func ListAssignees(ctx context.Context, sqlDB *sql.DB, actorID, reportID uint64) ([]AssigneeReply, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	sc, err := scope.ReadCtx(ctx, actorID)
	if err != nil {
		return nil, err
	}
	deviceID, err := adminFaultQuery(sc, "").WhereEq("f.id", reportID).Value[string](ctx, "f.device_id")
	if err != nil {
		return nil, err
	}
	roles := make([]string, 0)
	for _, role := range rbac.All() {
		if role, ok := role.(rbac.Role); ok && canResolveFault(string(role)) {
			roles = append(roles, string(role))
		}
	}
	type assigneeEntity struct {
		ID   uint64 `db:"id"`
		Name string `db:"name"`
	}
	// 有范围限制的人员需要已纳管设备。站点和厂商各自允许任一匹配项，两类限制同时生效。
	rows, err := activeFaultAssigneeQuery().
		Select("a.id").SelectRaw("COALESCE(NULLIF(a.display_name, ''), a.username) AS name").
		WhereIn("r.code", roles).
		WhereRaw(`(NOT EXISTS (SELECT 1 FROM admin_data_scope s WHERE s.admin_user_id = a.id)
			OR EXISTS (SELECT 1 FROM device_meta d WHERE d.device_id = ? AND d.deleted_at IS NULL
				AND (NOT EXISTS (SELECT 1 FROM admin_data_scope s WHERE s.admin_user_id = a.id AND s.scope_type = 'station')
					OR EXISTS (SELECT 1 FROM admin_data_scope s WHERE s.admin_user_id = a.id AND s.scope_type = 'station' AND s.scope_id = d.station_id))
				AND (NOT EXISTS (SELECT 1 FROM admin_data_scope s WHERE s.admin_user_id = a.id AND s.scope_type = 'vendor')
					OR EXISTS (SELECT 1 FROM admin_data_scope s WHERE s.admin_user_id = a.id AND s.scope_type = 'vendor' AND s.scope_id = d.vendor_id))))`, deviceID).
		OrderBy("name").OrderBy("a.id").Get[assigneeEntity](ctx)
	if err != nil {
		return nil, err
	}
	items := make([]AssigneeReply, 0, len(rows))
	for _, row := range rows {
		items = append(items, AssigneeReply{ID: strconv.FormatUint(row.ID, 10), Name: row.Name})
	}
	return items, nil
}

// HistoryAdmin 读取指定报修单的管理端全量处理流水。
func HistoryAdmin(ctx context.Context, sqlDB *sql.DB, actorID, reportID uint64, page paging.Page) ([]AdminEvent, int64, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	sc, err := scope.ReadCtx(ctx, actorID)
	if err != nil {
		return nil, 0, err
	}
	if _, err := adminFaultQuery(sc, "").Select("f.id").WhereEq("f.id", reportID).First[uint64](ctx); err != nil {
		return nil, 0, err
	}

	evQ := db.Table("device_fault_report_event").WhereEq("report_id", reportID)
	total, err := evQ.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	rows, err := evQ.Select("id AS event_id", "actor_id", "assigned_to", "from_status", "to_status", "note", "created_at", "user_visible").
		SelectRaw("CAST(event_type AS CHAR) AS event_type").
		OrderByDesc("id").
		Limit(int(page.Size)).
		Offset(int(page.Offset())).
		Get[adminFaultEventEntity](ctx)
	if err != nil {
		return nil, 0, err
	}

	items := make([]AdminEvent, 0, len(rows))
	for _, row := range rows {
		e := AdminEvent{
			Progress: Progress{
				EventType:  row.EventType,
				FromStatus: row.FromStatus,
				ToStatus:   row.ToStatus,
				Note:       row.Note,
				CreatedAt:  row.CreatedAt.UTC(),
			},
			EventID:     strconv.FormatUint(row.EventID, 10),
			UserVisible: row.UserVisible,
		}
		if row.ActorID != nil {
			s := strconv.FormatInt(*row.ActorID, 10)
			e.ActorID = &s
		}
		if row.AssignedTo != nil {
			s := strconv.FormatInt(*row.AssignedTo, 10)
			e.AssignedTo = &s
		}
		items = append(items, e)
	}
	return items, int64(total), nil
}

// DispatchRequest 描述后台指派或改派报修工单参数。
type DispatchRequest struct {
	AssignedTo DispatchAssigneeID `json:"assigned_to"`
	Note       *string            `json:"note"`
}

// DispatchAssigneeID 接受原有 JSON 整数及派单选项返回的十进制字符串。
type DispatchAssigneeID uint64

func (id *DispatchAssigneeID) UnmarshalJSON(raw []byte) error {
	var number json.Number
	if err := json.Unmarshal(raw, &number); err != nil {
		return err
	}
	parsed, err := strconv.ParseUint(number.String(), 10, 64)
	if err != nil {
		return err
	}
	*id = DispatchAssigneeID(parsed)
	return nil
}

// ResolutionRequest 描述后台标记修复或关闭报修工单参数。
type ResolutionRequest struct {
	Status string  `json:"status"`
	Note   *string `json:"note"`
}

// DispatchApply 校验被指派人与设备数据范围后，推进或幂等保留工单为 `dispatched` 并审计。
func DispatchApply(ctx context.Context, sqlDB *sql.DB, actor audit.Actor, reportID uint64, reqID string, in DispatchRequest) error {
	assigneeID := uint64(in.AssignedTo)
	if assigneeID == 0 || (in.Note != nil && utf8.RuneCountInString(*in.Note) > MaxNoteRunes) {
		return InputErr("请指定有效人员，备注最多 2000 字")
	}
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return err
		}
	}
	return db.Transaction(mysql.ReadCommitted(ctx), func(ctx context.Context) error {
		row, err := lockReportInScopeCtx(ctx, actor.ID, reportID)
		if err != nil {
			return err
		}
		eligible, err := assigneeHasFaultResolveCtx(ctx, assigneeID)
		if err != nil {
			return err
		}
		if !eligible {
			return InputErr("指派账号不存在、未启用或无故障处理权限")
		}
		assigneeScope, err := scope.ReadCtx(ctx, assigneeID)
		if err != nil {
			return err
		}
		can, err := scopeCanAccessDeviceCtx(ctx, assigneeScope, row.DeviceID)
		if err != nil {
			return err
		}
		if !can {
			return InputErr("指派账号不在该设备数据范围内")
		}
		if row.Status != "open" && row.Status != "dispatched" {
			return ErrConflict
		}
		if row.AssignedTo != nil && *row.AssignedTo == assigneeID {
			return nil
		}

		kind := "dispatched"
		if row.AssignedTo != nil {
			kind = "reassigned"
		}
		if _, err := db.Table("device_fault_report").
			WhereEq("id", reportID).
			Update(ctx, db.Values{
				"status":      "dispatched",
				"assigned_to": assigneeID,
			}); err != nil {
			return err
		}
		if err := insertEventCtx(ctx, reportID, actor.ID, kind, row.Status, "dispatched", &assigneeID, in.Note, true); err != nil {
			return err
		}
		return audit.AppendCtx(ctx, actor, audit.Change{
			Module:    "device_fault_report",
			Action:    kind,
			TargetID:  reportID,
			RequestID: reqID,
			Before:    row,
			After:     in,
		})
	})
}

// ResolveApply 仅允许当前指派人按 `dispatched -> fixed -> closed` 顺序办结工单并审计。
func ResolveApply(ctx context.Context, sqlDB *sql.DB, actor audit.Actor, reportID uint64, reqID string, in ResolutionRequest) error {
	if (in.Status != "fixed" && in.Status != "closed") ||
		(in.Note != nil && utf8.RuneCountInString(*in.Note) > MaxNoteRunes) ||
		(in.Status == "fixed" && (in.Note == nil || strings.TrimSpace(*in.Note) == "")) {
		return InputErr("状态无效或缺少修复说明")
	}
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return err
		}
	}
	return db.Transaction(mysql.ReadCommitted(ctx), func(ctx context.Context) error {
		row, err := lockReportInScopeCtx(ctx, actor.ID, reportID)
		if err != nil {
			return err
		}
		if row.AssignedTo == nil || *row.AssignedTo != actor.ID {
			return ErrConflict
		}
		if row.Status == in.Status {
			return nil
		}
		validTransition := (row.Status == "dispatched" && in.Status == "fixed") || (row.Status == "fixed" && in.Status == "closed")
		if !validTransition {
			return ErrConflict
		}
		if _, err := db.Table("device_fault_report").
			WhereEq("id", reportID).
			Update(ctx, db.Values{
				"status":      in.Status,
				"resolved_at": db.Raw("UTC_TIMESTAMP(3)"),
			}); err != nil {
			return err
		}
		if err := insertEventCtx(ctx, reportID, actor.ID, in.Status, row.Status, in.Status, &actor.ID, in.Note, true); err != nil {
			return err
		}
		return audit.AppendCtx(ctx, actor, audit.Change{
			Module:    "device_fault_report",
			Action:    in.Status,
			TargetID:  reportID,
			RequestID: reqID,
			Before:    row,
			After:     in,
		})
	})
}

type userFaultReportEntity struct {
	PortNo      *uint8     `db:"port_no"`
	ID          uint64     `db:"id"`
	DeviceID    string     `db:"device_id"`
	FaultType   string     `db:"fault_type"`
	Description *string    `db:"description"`
	Status      string     `db:"status"`
	ResolvedAt  *time.Time `db:"resolved_at"`
	CreatedAt   time.Time  `db:"created_at"`
}

func (userFaultReportEntity) TableName() string { return "device_fault_report" }

type faultProgressEntity struct {
	EventType  string    `db:"event_type"`
	FromStatus *string   `db:"from_status"`
	ToStatus   *string   `db:"to_status"`
	Note       *string   `db:"note"`
	CreatedAt  time.Time `db:"created_at"`
}

func (faultProgressEntity) TableName() string { return "device_fault_report_event" }

type adminFaultReportEntity struct {
	PortNo       *uint8     `db:"port_no"`
	ID           uint64     `db:"id"`
	DeviceID     string     `db:"device_id"`
	UserID       *int64     `db:"user_id"`
	ReportSource string     `db:"report_source"`
	FaultType    string     `db:"fault_type"`
	Description  *string    `db:"description"`
	ImagesJSON   *string    `db:"images_json"`
	Status       string     `db:"status"`
	AssignedTo   *int64     `db:"assigned_to"`
	AssigneeName *string    `db:"assignee_name"`
	ResolvedAt   *time.Time `db:"resolved_at"`
	CreatedAt    time.Time  `db:"created_at"`
	UpdatedAt    time.Time  `db:"updated_at"`
	DeletedAt    *time.Time `db:"deleted_at"`
}

func (adminFaultReportEntity) TableName() string { return "device_fault_report" }

type adminFaultEventEntity struct {
	EventID     uint64    `db:"event_id"`
	ActorID     *int64    `db:"actor_id"`
	AssignedTo  *int64    `db:"assigned_to"`
	EventType   string    `db:"event_type"`
	FromStatus  *string   `db:"from_status"`
	ToStatus    *string   `db:"to_status"`
	Note        *string   `db:"note"`
	CreatedAt   time.Time `db:"created_at"`
	UserVisible bool      `db:"user_visible"`
}

func (adminFaultEventEntity) TableName() string { return "device_fault_report_event" }

type lockedFaultReportEntity struct {
	ID         uint64  `json:"ID" db:"id"`
	DeviceID   string  `json:"DeviceID" db:"device_id"`
	Status     string  `json:"Status" db:"status"`
	AssignedTo *uint64 `json:"AssignedTo" db:"assigned_to"`
}

func (lockedFaultReportEntity) TableName() string { return "device_fault_report" }

func lockReportInScopeCtx(ctx context.Context, actorID, reportID uint64) (lockedFaultReportEntity, error) {
	sc, err := scope.ReadCtx(ctx, actorID)
	if err != nil {
		return lockedFaultReportEntity{}, err
	}
	row, err := db.Table("device_fault_report").
		Select("id", "device_id", "assigned_to").
		SelectRaw("CAST(status AS CHAR) AS status").
		WhereEq("id", reportID).
		WhereNull("deleted_at").
		LockForUpdate().
		First[lockedFaultReportEntity](ctx)
	if err != nil {
		return lockedFaultReportEntity{}, err
	}
	can, err := scopeCanAccessDeviceCtx(ctx, sc, row.DeviceID)
	if err != nil {
		return lockedFaultReportEntity{}, err
	}
	if !can {
		return lockedFaultReportEntity{}, sql.ErrNoRows
	}
	return row, nil
}

func activeFaultAssigneeQuery() *db.Query {
	return db.Table("admin_user as a").
		JoinOn("role as r", func(j *db.Query) *db.Query {
			return j.WhereColumn("r.id", "=", "a.role_id").WhereNull("r.deleted_at")
		}).
		WhereNull("a.deleted_at").
		WhereEq("a.status", "active")
}

func assigneeHasFaultResolveCtx(ctx context.Context, assigneeID uint64) (bool, error) {
	roleCode, err := activeFaultAssigneeQuery().WhereEq("a.id", assigneeID).Value[string](ctx, "r.code")
	if db.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return canResolveFault(roleCode), nil
}

func canResolveFault(roleCode string) bool {
	role, ok := rbac.ParseRole(roleCode)
	return ok && slices.Contains(rbac.PermissionCodes(role), string(rbac.PermFaultResolve))
}

func scopeCanAccessDeviceCtx(ctx context.Context, sc scope.DataScope, deviceID string) (bool, error) {
	if sc.Unrestricted {
		return true, nil
	}
	q := db.Table("device_meta as d").
		WhereNull("d.deleted_at").
		WhereEq("d.device_id", deviceID)
	if frag, fArgs := sc.RestrictStations("d.station_id"); frag != "" {
		q = q.WhereRaw(strings.TrimPrefix(frag, " AND "), fArgs...)
	}
	if frag, fArgs := sc.RestrictVendors("d.vendor_id"); frag != "" {
		q = q.WhereRaw(strings.TrimPrefix(frag, " AND "), fArgs...)
	}
	return q.Exists(ctx)
}

func adminFaultQuery(sc scope.DataScope, status string) *db.Query {
	q := db.Table("device_fault_report as f").WhereNull("f.deleted_at")
	if !sc.Unrestricted {
		q = q.JoinOn("device_meta as d", func(j *db.Query) *db.Query {
			return j.WhereColumn("d.device_id", "=", "f.device_id").WhereNull("d.deleted_at")
		})
	}
	if frag, fArgs := sc.RestrictStations("d.station_id"); frag != "" {
		q = q.WhereRaw(strings.TrimPrefix(frag, " AND "), fArgs...)
	}
	if frag, fArgs := sc.RestrictVendors("d.vendor_id"); frag != "" {
		q = q.WhereRaw(strings.TrimPrefix(frag, " AND "), fArgs...)
	}
	if status != "" {
		q = q.WhereEq("f.status", status)
	}
	return q
}
