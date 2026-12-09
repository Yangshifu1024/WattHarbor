// 本文件提供在业务事务中写入 Central `event_outbox` 的辅助方法；发布由同包 Run/PublishBatch 负责。

package outbox

import (
	"context"
	"encoding/json"

	"go.laravel.com/db"
)

// EnqueueCtx 使用当前 ctx 事务将待发布事件信封写入 Central `event_outbox`（与业务事务同提交）。
func EnqueueCtx(ctx context.Context, eventID, stream string, envelope any) error {
	raw, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	return db.Table("event_outbox").Insert(ctx, db.Values{
		"event_id":      eventID,
		"stream":        stream,
		"envelope_json": string(raw),
	})
}
