package ops

import (
	"context"
	"testing"

	"wattharbor/internal/platform/diagnostics"
)

func TestDiagnosticsReportsUnavailableQueuesWhenDBIsNil(t *testing.T) {
	scanners := diagnostics.NewScanners()
	snap := Diagnostics(context.Background(), nil, scanners)
	if len(snap.Unavailable) != 2 {
		t.Fatalf("空数据库时两个队列均应标为不可用: got %v", snap.Unavailable)
	}
	if len(snap.Queues) != 0 {
		t.Fatalf("不应存在成功队列读数: %v", snap.Queues)
	}
}
