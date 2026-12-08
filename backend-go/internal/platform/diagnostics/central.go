package diagnostics

import (
	"context"
	"database/sql"
	"sync"
)

// CollectCentralSnapshot 并发采集 Central/Worker 扫描器状态及五类有界队列积压深度。
func CollectCentralSnapshot(ctx context.Context, db *sql.DB, scanners *Scanners) SnapshotPayload {
	var snap map[string]TaskStatus
	if scanners != nil {
		snap = scanners.Snapshot()
	}
	payload := NewSnapshotPayload(snap)

	queries := []struct {
		name string
		sql  string
	}{
		{"domain_events_pending", "SELECT COUNT(*), MIN(created_at) FROM event_outbox WHERE status='pending'"},
		{"domain_events_failed", "SELECT COUNT(*), MIN(created_at) FROM event_outbox WHERE status='failed'"},
		{"billing_pending", "SELECT COUNT(*), MIN(next_attempt_at) FROM charge_billing_job WHERE status='pending'"},
		{"charging_over_2h", "SELECT COUNT(*), MIN(started_at) FROM charge_order WHERE deleted_at IS NULL AND business_status='charging' AND started_at<UTC_TIMESTAMP(3)-INTERVAL 2 HOUR"},
		{"exports_processing", "SELECT COUNT(*), MIN(created_at) FROM export_task WHERE status='running'"},
	}

	results := make([]*QueueDepth, len(queries))
	var wg sync.WaitGroup
	wg.Add(len(queries))
	for i, q := range queries {
		go func(idx int, sqlStr string) {
			defer wg.Done()
			results[idx] = QueryQueue(ctx, db, sqlStr)
		}(i, q.sql)
	}
	wg.Wait()

	for i, q := range queries {
		payload.RecordQueue(q.name, results[i])
	}
	return payload
}
