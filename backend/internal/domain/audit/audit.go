// Package audit 负责在业务事务中写入 `audit_log` 审计记录。
package audit

import (
	"context"
	"encoding/json"
	"strconv"

	"go.laravel.com/db"
)

// Actor 描述触发操作的服务端管理员身份快照。
type Actor struct {
	ID       uint64
	Username string
	ClientIP string
}

// Change 描述单次变更的目标资源与前后 JSON 快照。
type Change struct {
	Module    string
	Action    string
	TargetID  uint64
	RequestID string
	Before    any
	After     any
}

// WriteCtx 通过 ctx 携带的事务或数据库连接将审计日志写入 `audit_log`。
func WriteCtx(ctx context.Context, actor Actor, change Change) error {
	beforeJSON, afterJSON, reqID, err := prepareAuditFields(change)
	if err != nil {
		return err
	}
	return db.Table("audit_log").Insert(ctx, db.Values{
		"actor_id":    actor.ID,
		"actor_name":  actor.Username,
		"module":      change.Module,
		"action":      change.Action,
		"target_type": change.Module,
		"target_id":   strconv.FormatUint(change.TargetID, 10),
		"request_id":  reqID,
		"before_json": beforeJSON,
		"after_json":  afterJSON,
		"client_ip":   actor.ClientIP,
	})
}

// AppendCtx 为 WriteCtx 的语义等价别名，便于原 Append 调用方平滑迁移至上下文事务。
func AppendCtx(ctx context.Context, actor Actor, change Change) error {
	return WriteCtx(ctx, actor, change)
}

func prepareAuditFields(change Change) (beforeJSON, afterJSON, reqID string, err error) {
	beforeJSON, err = marshalOrNull(change.Before)
	if err != nil {
		return "", "", "", err
	}
	afterJSON, err = marshalOrNull(change.After)
	if err != nil {
		return "", "", "", err
	}
	reqID = change.RequestID
	if len(reqID) > 64 {
		reqID = reqID[:64]
	}
	return beforeJSON, afterJSON, reqID, nil
}

func marshalOrNull(v any) (string, error) {
	if v == nil {
		return "null", nil
	}
	if raw, ok := v.(json.RawMessage); ok {
		if len(raw) == 0 {
			return "null", nil
		}
		return string(raw), nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
