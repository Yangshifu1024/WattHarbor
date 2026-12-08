package diagnostics

import (
	"errors"
	"testing"
)

func TestScannersRunPreservesLastSuccessOnFailure(t *testing.T) {
	s := NewScanners()
	if err := s.Run("outbox user", func() error { return nil }); err != nil {
		t.Fatalf("首次成功不应报错: %v", err)
	}
	snap1 := s.Snapshot()["outbox user"]
	if snap1.State != StateOK || snap1.LastSuccess == nil || snap1.FinishedAt == nil {
		t.Fatalf("首次成功后状态异常: %+v", snap1)
	}
	firstSuccess := *snap1.LastSuccess

	errBoom := errors.New("boom")
	if err := s.Run("outbox user", func() error { return errBoom }); !errors.Is(err, errBoom) {
		t.Fatalf("期望原样返回失败错误，实际为 %v", err)
	}
	snap2 := s.Snapshot()["outbox user"]
	if snap2.State != StateFailed || snap2.LastSuccess == nil || !snap2.LastSuccess.Equal(firstSuccess) {
		t.Fatalf("失败后应保留上次成功时间: %+v", snap2)
	}
}

func TestSnapshotPayloadRecordsUnavailableQueues(t *testing.T) {
	p := NewSnapshotPayload(nil)
	p.RecordQueue("ok_q", &QueueDepth{Count: 3})
	p.RecordQueue("bad_q", nil)
	if len(p.Queues) != 1 || p.Queues["ok_q"].Count != 3 {
		t.Fatalf("正常队列记录异常: %+v", p.Queues)
	}
	if len(p.Unavailable) != 1 || p.Unavailable[0] != "bad_q" {
		t.Fatalf("不可用队列记录异常: %+v", p.Unavailable)
	}
}
