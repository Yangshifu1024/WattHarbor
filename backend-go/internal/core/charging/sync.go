package charging

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/serviceclient"
)

// RunSync 每秒协调派发待启动订单、同步启动回执及同步结束回执，并实时更新 ready 就绪标志。
func RunSync(ctx context.Context, db *sql.DB, gw *serviceclient.Client, ready *atomic.Bool, scanners *diagnostics.Scanners) {
	if ready != nil {
		defer ready.Store(false)
	}
	if db == nil || gw == nil {
		return
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	var cursor uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			healthy := syncRound(ctx, db, gw, &cursor, scanners)
			if ctx.Err() != nil {
				return
			}
			if ready != nil {
				ready.Store(healthy)
			}
		}
	}
}

func syncRound(ctx context.Context, db *sql.DB, gw *serviceclient.Client, cursor *uint64, scanners *diagnostics.Scanners) bool {
	runScan := func(name string, fn func() error) error {
		if scanners != nil {
			return scanners.Run(name, fn)
		}
		return fn()
	}
	dispatched := runScan("paid charge starts", func() error {
		return StartSyncDispatch(ctx, db, gw, cursor)
	})
	if dispatched != nil && !errors.Is(dispatched, context.Canceled) {
		slog.Warn("待启动订单派发未完成", "error", dispatched)
	}
	synchronized := runScan("charge start results", func() error {
		return StartSyncResults(ctx, db, gw)
	})
	if synchronized != nil && !errors.Is(synchronized, context.Canceled) {
		slog.Warn("启动回执同步未完成", "error", synchronized)
	}
	ended := runScan("charge end results", func() error {
		return SynchronizeEndEvents(ctx, db, gw)
	})
	if ended != nil && !errors.Is(ended, context.Canceled) {
		slog.Warn("结束回执同步未完成", "error", ended)
	}
	return dispatched == nil && synchronized == nil && ended == nil && gw.Ready(ctx) == nil
}
