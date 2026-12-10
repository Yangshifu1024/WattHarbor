package command

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestEarliestRetryJobsKeepsGlobalOrderAndLimit(t *testing.T) {
	type job struct {
		seconds int64
		id      string
	}
	var jobs []job
	for _, parity := range []int64{1, 0} {
		for i := parity; i < 100; i += 2 {
			jobs = append(jobs, job{seconds: i / 2, id: fmt.Sprintf("%03d", i)})
		}
	}
	got := earliestRetryJobs(jobs, func(item job) (time.Time, string) { return time.Unix(item.seconds, 0), item.id })
	if len(got) != 50 {
		t.Fatalf("每轮应只发送 50 条，实际 %d", len(got))
	}
	for i, item := range got {
		if item.id != fmt.Sprintf("%03d", i) {
			t.Fatalf("第 %d 个全局任务顺序异常: %+v", i, item)
		}
	}
}

func TestRetryDeviceBatchBindsEntireLargeSnapshot(t *testing.T) {
	online := make([]string, 65_536+1)
	for i := range online {
		online[i] = strconv.Itoa(i)
	}
	seen := 0
	err := scanOnlineDeviceBatches(online, func(placeholders string, args []any) error {
		if len(args) > retryDeviceBatchSize || strings.Count(placeholders, "?") != len(args) {
			t.Fatalf("批次参数与占位符不符: %d", len(args))
		}
		for _, arg := range args {
			if arg != online[seen] {
				t.Fatalf("第 %d 台设备存在遗漏或重复", seen)
			}
			seen++
		}
		return nil
	})
	if err != nil || seen != len(online) {
		t.Fatalf("扫描到 %d 台设备，预期 %d，错误 %v", seen, len(online), err)
	}
}
