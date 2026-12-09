// Package audit 负责在业务事务中写入按月分区的 `audit_log` 审计记录。
package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
)

// ExecTx 抽象同一事务中的写执行能力。
type ExecTx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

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

// Append 将操作人身份、请求 ID 与变更前后快照写入当前 UTC 月份对应的 `audit_log` 分区。
func Append(ctx context.Context, tx ExecTx, actor Actor, change Change) error {
	beforeJSON, err := marshalOrNull(change.Before)
	if err != nil {
		return err
	}
	afterJSON, err := marshalOrNull(change.After)
	if err != nil {
		return err
	}
	reqID := change.RequestID
	if len(reqID) > 64 {
		reqID = reqID[:64]
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO audit_log (actor_id, actor_name, module, action, target_type, target_id,
		 request_id, before_json, after_json, client_ip, created_month)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?,
		 UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)`,
		actor.ID,
		actor.Username,
		change.Module,
		change.Action,
		change.Module,
		strconv.FormatUint(change.TargetID, 10),
		reqID,
		beforeJSON,
		afterJSON,
		actor.ClientIP,
	)
	return err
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
