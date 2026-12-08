package outbox

import (
	"errors"
	"net"
	"testing"
)

func TestQueueMappings(t *testing.T) {
	cases := []struct {
		queue   Queue
		table   string
		source  string
		scanner string
	}{
		{QueueGateway, "event_outbox", "gateway", "outbox gateway"},
		{QueueGatewayUnified, "gateway_event_outbox", "gateway", "outbox gateway"},
		{QueueUser, "event_outbox", "user", "outbox user"},
		{QueueAdmin, "admin_event_outbox", "admin", "outbox admin"},
	}
	for _, tc := range cases {
		if tc.queue.Table() != tc.table || tc.queue.source() != tc.source || tc.queue.scannerName() != tc.scanner {
			t.Fatalf("Queue 映射不符: got=(%s,%s,%s) want=(%s,%s,%s)",
				tc.queue.Table(), tc.queue.source(), tc.queue.scannerName(), tc.table, tc.source, tc.scanner)
		}
	}
}

func TestClassifyRedisError(t *testing.T) {
	if got := classifyRedisError(&net.DNSError{IsTimeout: true}); got != "Redis Stream 写入超时或连接中断" {
		t.Fatalf("网络超时分类错误: %q", got)
	}
	if got := classifyRedisError(errors.New("OOM command not allowed")); got != "Redis 拒绝写入 Stream" {
		t.Fatalf("服务端拒绝分类错误: %q", got)
	}
}
