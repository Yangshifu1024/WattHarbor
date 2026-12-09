// Package idgen 与既有 MySQL snowflake_state 协同生成全库递增唯一主键。
package idgen

import (
	"context"
	"errors"
	"time"

	"go.laravel.com/db"
)

const (
	// epochMillis 为 2020-01-01T00:00:00Z 的毫秒时间戳。
	epochMillis int64  = 1_577_836_800_000
	maxMillis   uint64 = (1 << 41) - 1
	maxSequence uint16 = (1 << 12) - 1
)

// ErrClock 表示系统时钟早于纪元或超过 41 位毫秒上限。
var ErrClock = errors.New("Snowflake 时钟或状态无效")

type snowflakeStateEntity struct {
	LastMillisecond uint64
	Sequence        uint16
}

// NextCtx 在 ctx 携带的数据库事务中锁定 `snowflake_state`（id=1 FOR UPDATE）并推进序列，返回唯一 uint64 ID。
func NextCtx(ctx context.Context) (uint64, error) {
	row, err := db.Table("snowflake_state").
		Select("last_millisecond", "sequence").
		WhereEq("id", 1).
		LockForUpdate().
		First[snowflakeStateEntity](ctx)
	if err != nil {
		return 0, err
	}
	unixMillis := time.Now().UTC().UnixMilli()
	if unixMillis <= epochMillis {
		return 0, ErrClock
	}
	millis, nextSeq, err := advance(row.LastMillisecond, row.Sequence, uint64(unixMillis-epochMillis))
	if err != nil {
		return 0, err
	}
	if _, err := db.Table("snowflake_state").
		WhereEq("id", 1).
		Update(ctx, db.Values{
			"last_millisecond": millis,
			"sequence":         nextSeq,
		}); err != nil {
		return 0, err
	}
	return (millis << 22) | uint64(nextSeq), nil
}

func advance(last uint64, seq uint16, now uint64) (uint64, uint16, error) {
	if now == 0 || last > maxMillis || seq > maxSequence {
		return 0, 0, ErrClock
	}
	var nextMillis uint64
	var nextSeq uint16
	switch {
	case now > last:
		nextMillis = now
		nextSeq = 0
	case seq < maxSequence:
		nextMillis = last
		nextSeq = seq + 1
	default:
		nextMillis = last + 1
		nextSeq = 0
	}
	if nextMillis > maxMillis {
		return 0, 0, ErrClock
	}
	return nextMillis, nextSeq, nil
}
