package alert

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

// AdminListRequest 描述后台告警分页筛选条件。
type AdminListRequest struct {
	Page     paging.Page
	Status   string
	Severity string
	DeviceID string
}

// AlertEntity 为后台告警列表行；CreatedAt 为 UTC。
type AlertEntity struct {
	ID        uint64    `json:"id" db:"id"`
	DeviceID  string    `json:"device_id" db:"device_id"`
	Severity  string    `json:"severity" db:"severity"`
	Metric    string    `json:"metric" db:"metric"`
	Status    string    `json:"status" db:"status"`
	CreatedAt time.Time `json:"created_at" db:"created_at"`
}

// TableName 指定 AlertEntity 对应的数据库表名。
func (AlertEntity) TableName() string { return "alert_event" }

// AckTargetEntity 为确认告警时锁定的告警行关键字段。
type AckTargetEntity struct {
	DeviceID string `db:"device_id"`
	Status   string `db:"status"`
}

// TableName 指定 AckTargetEntity 对应的数据库表名。
func (AckTargetEntity) TableName() string { return "alert_event" }

// ListAdmin 按数据范围与筛选条件分页列出告警（编号倒序）；受限范围通过 device_meta 关联过滤，无数据返回空切片。
func ListAdmin(ctx context.Context, sqlDB *sql.DB, ds scope.DataScope, req AdminListRequest) ([]AlertEntity, int64, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	q := db.Table("alert_event as a")
	if !ds.Unrestricted {
		q = q.Join("device_meta as d", "d.live_device_id", "=", "a.device_id")
		if scFrag, scArgs := ds.RestrictDevices("d"); scFrag != "" {
			q = q.WhereRaw(strings.TrimPrefix(scFrag, " AND "), scArgs...)
		}
	}
	if req.Status != "" {
		q = q.WhereEq("a.status", req.Status)
	}
	if req.Severity != "" {
		q = q.WhereEq("a.severity", req.Severity)
	}
	if req.DeviceID != "" {
		q = q.WhereRaw("a.device_id LIKE ? ESCAPE '!'", paging.LikePattern(req.DeviceID))
	}

	total, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	items, err := q.Select("a.id", "a.device_id", "a.metric", "a.created_at").
		SelectRaw("CAST(a.severity AS CHAR) AS severity").
		SelectRaw("CAST(a.status AS CHAR) AS status").
		OrderByDesc("a.id").
		Limit(int(req.Page.Size)).
		Offset(int(req.Page.Offset())).
		Get[AlertEntity](ctx)
	if err != nil {
		return nil, 0, err
	}
	for i := range items {
		items[i].CreatedAt = items[i].CreatedAt.UTC()
	}
	return items, int64(total), nil
}

// LockForAckCtx 在当前上下文事务内以 FOR UPDATE 锁定告警行；不存在时返回匹配 sql.ErrNoRows 的错误。
func LockForAckCtx(ctx context.Context, alertID uint64) (AckTargetEntity, error) {
	return db.Table("alert_event").
		Select("device_id").
		SelectRaw("CAST(status AS CHAR) AS status").
		WhereEq("id", alertID).
		Limit(1).
		LockForUpdate().
		First[AckTargetEntity](ctx)
}

// CheckDeviceInScopeCtx 在当前上下文事务内以 FOR SHARE 核对设备落在受限数据范围内；
// 不在范围或设备不存在时返回匹配 sql.ErrNoRows 的错误。调用方仅在范围受限时调用。
func CheckDeviceInScopeCtx(ctx context.Context, deviceID string, ds scope.DataScope) error {
	q := db.Table("device_meta as d").
		Select("d.id").
		WhereEq("d.live_device_id", deviceID)
	if scFrag, scArgs := ds.RestrictDevices("d"); scFrag != "" {
		q = q.WhereRaw(strings.TrimPrefix(scFrag, " AND "), scArgs...)
	}
	_, err := q.SharedLock().First[uint64](ctx)
	return err
}

// AcknowledgeCtx 在当前上下文事务内把告警置为 acknowledged 并记录确认人与 UTC 确认时间；
// 调用方须已持有行锁。
func AcknowledgeCtx(ctx context.Context, adminID, alertID uint64) error {
	_, err := db.Table("alert_event").
		WhereEq("id", alertID).
		Update(ctx, db.Values{
			"status":   "acknowledged",
			"acked_by": adminID,
			"acked_at": db.Raw("UTC_TIMESTAMP(3)"),
		})
	return err
}
