// 本文件提供在业务事务中写入 Central `event_outbox` 的辅助方法；发布由同包 Run/PublishBatch 负责。

package outbox

import (
	"context"
	"database/sql"
	"encoding/json"
)

// ExecTx 抽象同一事务中的写执行能力。
type ExecTx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Enqueue 将待发布事件信封写入 Central `event_outbox`（与业务事务同提交）。
func Enqueue(ctx context.Context, tx ExecTx, eventID, stream string, envelope any) error {
	raw, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(
		ctx,
		"INSERT INTO event_outbox (event_id, stream, envelope_json) VALUES (?, ?, ?)",
		eventID, stream, string(raw),
	)
	return err
}
