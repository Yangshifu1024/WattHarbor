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
