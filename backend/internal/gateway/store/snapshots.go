// Package store 封装 Gateway MySQL 设备元数据、端口状态、过程采样、指令回执与事件落盘。
package store

import (
	"sync"
	"time"
)

const (
	snapshotRetention   = 2 * time.Minute
	snapshotSweepPeriod = time.Minute
	snapshotMaxPorts    = 8192
)

// Snapshot 保存已提交的最近单端口充电采样（功率单位 0.1 W、电量单位 mWh），供最新曲线回退使用。
type Snapshot struct {
	Board          string
	Port           uint8
	OrderID        uint64
	OrderNo        string
	At             time.Time
	PowerDeciwatts uint32
	ChargedMwh     uint32
	VoltageV       uint16
	TemperatureC   int16
}

type sampleKey struct {
	board string
	port  uint8
}

// LatestSamples 并发安全地按 (device_id, port_no) 缓存最新已提交充电采样。
type LatestSamples struct {
	mu        sync.Mutex
	records   map[sampleKey]Snapshot
	hasSweep  bool
	lastSweep time.Time
}

// NewLatestSamples 创建空的最近充电采样内存缓存。
func NewLatestSamples() *LatestSamples {
	return &LatestSamples{
		records: make(map[sampleKey]Snapshot),
	}
}

// Record 在数据库写入事务提交后记录最新采样；旧时间戳样本不会覆盖更新读数。
func (l *LatestSamples) Record(samples []Snapshot, now time.Time) {
	if len(samples) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.records == nil {
		l.records = make(map[sampleKey]Snapshot)
	}
	cutoff := now.Add(-snapshotRetention)
	if !l.hasSweep || now.Sub(l.lastSweep) >= snapshotSweepPeriod {
		for k, s := range l.records {
			if s.At.Before(cutoff) {
				delete(l.records, k)
			}
		}
		l.lastSweep = now
		l.hasSweep = true
	}
	for _, s := range samples {
		if s.At.Before(cutoff) {
			continue
		}
		key := sampleKey{board: s.Board, port: s.Port}
		if cur, ok := l.records[key]; ok {
			if s.At.Before(cur.At) {
				continue
			}
		} else if len(l.records) >= snapshotMaxPorts {
			continue
		}
		l.records[key] = s
	}
}

// Find 返回指定端口在保留窗口内的最近采样；超出保留期或不存在则返回 false。
func (l *LatestSamples) Find(board string, port uint8, now time.Time) (Snapshot, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.records == nil {
		return Snapshot{}, false
	}
	s, ok := l.records[sampleKey{board: board, port: port}]
	if !ok || now.Sub(s.At) > snapshotRetention {
		return Snapshot{}, false
	}
	return s, true
}
