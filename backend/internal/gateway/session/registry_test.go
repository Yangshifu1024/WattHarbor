package session

import (
	"context"
	"sync"
	"testing"
	"time"

	"wattharbor/internal/protocol/dc589"
)

func TestRegistryReplacementsPreserveCurrentAndBoundQueue(t *testing.T) {
	reg := NewRegistry()
	ctx1, oldWrites := reg.Attach(context.Background(), "board", [6]byte{1, 1, 1, 1, 1, 1})
	ctx2, curWrites := reg.Attach(context.Background(), "board", [6]byte{2, 2, 2, 2, 2, 2})

	select {
	case <-ctx1.Done():
	case <-time.After(time.Second):
		t.Fatal("旧会话上下文应已被替换取消")
	}
	_ = oldWrites

	reg.Detach("board", [6]byte{1, 1, 1, 1, 1, 1})
	if !reg.Connected("board") {
		t.Fatal("误传旧会话 ID 不应断开当前会话")
	}

	frame := dc589.Frame{
		Command: 0xb9,
		Session: [6]byte{3, 3, 3, 3, 3, 3},
		Data:    []byte{1},
	}

	var wg sync.WaitGroup
	var sendErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		sendErr = reg.Send(ctx2, "board", frame)
	}()
	tx := <-curWrites
	tx.Done <- nil
	wg.Wait()
	if sendErr != nil || !tx.Frame.Equal(frame) {
		t.Fatalf("正常下行发送异常: err=%v frame=%+v", sendErr, tx.Frame)
	}

	// 填满有界队列后必须立刻拒绝
	reg.sessMu.Lock()
	sender := reg.sessions["board"].send
	reg.sessMu.Unlock()
	for i := 0; i < writeQueueSize; i++ {
		sender <- Transmission{Frame: frame, Done: make(chan error, 1)}
	}
	if err := reg.Send(ctx2, "board", frame); err == nil {
		t.Fatal("队列满时应拒绝入队")
	}

	reg.Detach("board", [6]byte{2, 2, 2, 2, 2, 2})
	if reg.Connected("board") {
		t.Fatal("匹配新会话 ID Detach 后应离线")
	}
}

func TestSessionReadTimeoutAndRegistryLifecycle(t *testing.T) {
	if got := sessionReadTimeout(idleHeartbeatSecs); got != 135*time.Second {
		t.Fatalf("空闲会话读超时 = %v, want 135s", got)
	}
	if got := sessionReadTimeout(chargingHeartbeatSecs); got != 45*time.Second {
		t.Fatalf("充电会话读超时 = %v, want 45s", got)
	}

	now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	reg := NewRegistryWithClock(func() time.Time { return now })
	if !reg.StartedAt().Equal(now) {
		t.Fatalf("StartedAt = %v, want %v", reg.StartedAt(), now)
	}

	reg.Attach(context.Background(), "B-2", [6]byte{1})
	reg.Attach(context.Background(), "B-1", [6]byte{2})
	online := reg.OnlineDevices()
	if len(online) != 2 || online[0] != "B-1" || online[1] != "B-2" {
		t.Fatalf("OnlineDevices 排序异常: %v", online)
	}

	// 替换旧连接并误用旧会话 ID Detach，不得记录断连时间
	now = now.Add(10 * time.Second)
	reg.Attach(context.Background(), "B-1", [6]byte{3})
	reg.Detach("B-1", [6]byte{2})
	if _, ok := reg.DisconnectedAt("B-1"); ok {
		t.Fatal("被替换的旧会话 Detach 不应记录断连时间")
	}

	// 正常断连后记录 DisconnectedAt，重新上线后清除
	now = now.Add(20 * time.Second)
	reg.Detach("B-1", [6]byte{3})
	ts, ok := reg.DisconnectedAt("B-1")
	if !ok || !ts.Equal(now) {
		t.Fatalf("DisconnectedAt = (%v, %v), want (%v, true)", ts, ok, now)
	}

	now = now.Add(5 * time.Second)
	reg.Attach(context.Background(), "B-1", [6]byte{4})
	if _, ok := reg.DisconnectedAt("B-1"); ok {
		t.Fatal("重新上线后应清除断连时间记录")
	}
}
