package store

import (
	"testing"
	"time"
)

func TestLatestSamplesUsesRecentAndIgnoresLateReceipts(t *testing.T) {
	cache := NewLatestSamples()
	now := time.Unix(1750000000, 0).UTC()
	sample := Snapshot{
		Board:          "board",
		Port:           1,
		OrderID:        2,
		OrderNo:        "current-order",
		At:             now,
		PowerDeciwatts: 2090,
		ChargedMwh:     2000,
		VoltageV:       230,
		TemperatureC:   -5,
	}
	late := sample
	late.OrderID = 1
	late.At = now.Add(-time.Second)

	cache.Record([]Snapshot{sample, late}, now)
	if got, ok := cache.Find("board", 1, now); !ok || got.OrderID != 2 {
		t.Fatalf("应保留较新采样 order_id=2: ok=%v got=%+v", ok, got)
	}
	if _, ok := cache.Find("board", 2, now); ok {
		t.Fatal("未写入的端口不应命中")
	}
	if _, ok := cache.Find("board", 1, now.Add(snapshotRetention)); !ok {
		t.Fatal("边界保留时刻仍应命中")
	}
	if _, ok := cache.Find("board", 1, now.Add(snapshotRetention+time.Second)); ok {
		t.Fatal("超过保留期后应过期失效")
	}
}
