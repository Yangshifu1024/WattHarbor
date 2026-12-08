// Package diagnostics 维护后台定时扫描任务的执行状态快照与有界队列积压查询。
package diagnostics

import (
	"context"
	"database/sql"
	"maps"
	"sync"
	"time"
)

// State 表示单个后台扫描器最近一次或当前正在执行的状态。
type State string

const (
	// StateRunning 表示扫描器当前正在执行。
	StateRunning State = "running"
	// StateOK 表示最近一次执行成功。
	StateOK State = "ok"
	// StateFailed 表示最近一次执行失败。
	StateFailed State = "failed"
)

// TaskStatus 记录单个扫描器的起止时刻、上次成功时刻、耗时与当前状态。
type TaskStatus struct {
	// StartedAt 为本轮执行开始时刻（UTC）。
	StartedAt time.Time `json:"started_at"`
	// FinishedAt 为本轮执行结束时刻（UTC）；运行中时为 nil。
	FinishedAt *time.Time `json:"finished_at"`
	// LastSuccess 为最近一次执行成功的结束时刻（UTC）；从未成功过为 nil。
	LastSuccess *time.Time `json:"last_success"`
	// DurationMS 为本轮（或运行中沿用上轮）耗时，单位毫秒。
	DurationMS uint64 `json:"duration_ms"`
	// State 为当前扫描器状态。
	State State `json:"state"`
}

// Scanners 并发安全地跟踪所有注册后台扫描任务的执行快照。
type Scanners struct {
	mu    sync.Mutex
	tasks map[string]TaskStatus
}

// NewScanners 创建空扫描器状态登记表。
func NewScanners() *Scanners {
	return &Scanners{tasks: make(map[string]TaskStatus)}
}

// Run 执行具名扫描任务并原子更新其运行状态、耗时及最近成功时间；失败时保留上次成功时刻。
func (s *Scanners) Run(name string, fn func() error) error {
	start := time.Now().UTC()
	s.mu.Lock()
	prev := s.tasks[name]
	s.tasks[name] = TaskStatus{
		StartedAt:   start,
		FinishedAt:  nil,
		LastSuccess: prev.LastSuccess,
		DurationMS:  prev.DurationMS,
		State:       StateRunning,
	}
	s.mu.Unlock()

	err := fn()
	end := time.Now().UTC()
	durationMS := uint64(max(0, end.Sub(start).Milliseconds()))

	s.mu.Lock()
	status := s.tasks[name]
	status.FinishedAt = &end
	status.DurationMS = durationMS
	if err == nil {
		status.State = StateOK
		status.LastSuccess = &end
	} else {
		status.State = StateFailed
	}
	s.tasks[name] = status
	s.mu.Unlock()
	return err
}

// Snapshot 返回当前全部扫描器状态的浅拷贝快照，供诊断接口安全序列化。
func (s *Scanners) Snapshot() map[string]TaskStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]TaskStatus, len(s.tasks))
	maps.Copy(out, s.tasks)
	return out
}

// QueueDepth 描述单个待处理队列的当前积压数量及最早一条记录的时间。
type QueueDepth struct {
	// Count 为积压记录条数。
	Count int64 `json:"count"`
	// OldestAt 为最早未处理记录的时间（UTC）；积压为空时为 nil。
	OldestAt *time.Time `json:"oldest_at"`
}

// SnapshotPayload 汇总各扫描器快照、队列积压深度及超时或查询失败的队列名列表。
type SnapshotPayload struct {
	// Scanners 为各具名扫描器的状态映射。
	Scanners map[string]TaskStatus `json:"scanners"`
	// Queues 为成功读取到的各业务队列积压深度。
	Queues map[string]QueueDepth `json:"queues"`
	// Unavailable 记录在诊断截止时间内未能完成统计的队列名称。
	Unavailable []string `json:"unavailable"`
}

// NewSnapshotPayload 初始化诊断返回载荷。
func NewSnapshotPayload(scanners map[string]TaskStatus) SnapshotPayload {
	if scanners == nil {
		scanners = make(map[string]TaskStatus)
	}
	return SnapshotPayload{
		Scanners:    scanners,
		Queues:      make(map[string]QueueDepth),
		Unavailable: make([]string, 0),
	}
}

// RecordQueue 记录单个队列的探测结果；depth 为 nil 时将该队列加入 Unavailable。
func (p *SnapshotPayload) RecordQueue(name string, depth *QueueDepth) {
	if depth == nil {
		p.Unavailable = append(p.Unavailable, name)
		return
	}
	p.Queues[name] = *depth
}

// QueryQueue 在给定截止时间 ctx 内查询返回 `(count, oldest_at)` 的聚合 SQL；超时或报错返回 nil。
func QueryQueue(ctx context.Context, db *sql.DB, query string) *QueueDepth {
	if db == nil {
		return nil
	}
	var count int64
	var oldest sql.NullTime
	if err := db.QueryRowContext(ctx, query).Scan(&count, &oldest); err != nil {
		return nil
	}
	var at *time.Time
	if oldest.Valid {
		t := oldest.Time.UTC()
		at = &t
	}
	return &QueueDepth{
		Count:    count,
		OldestAt: at,
	}
}
