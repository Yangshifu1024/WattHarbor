package command

import (
	"slices"
	"strings"
	"time"
)

// earliestRetryJobs 合并各批后按到期时间与命令号排序，保持每轮全局发送上限。
func earliestRetryJobs[J any](jobs []J, priority func(J) (time.Time, string)) []J {
	slices.SortFunc(jobs, func(a, b J) int {
		at, aid := priority(a)
		bt, bid := priority(b)
		if order := at.Compare(bt); order != 0 {
			return order
		}
		return strings.Compare(aid, bid)
	})
	return jobs[:min(len(jobs), retryJobLimit)]
}

const (
	retryDeviceBatchSize = 512
	retryJobLimit        = 50
)

// scanOnlineDeviceBatches 对在线设备逐批绑定参数，限制单次 MySQL 查询的占位符数量。
func scanOnlineDeviceBatches(online []string, scan func(string, []any) error) error {
	for batch := range slices.Chunk(online, retryDeviceBatchSize) {
		args := make([]any, len(batch))
		for index, device := range batch {
			args[index] = device
		}
		placeholders := strings.Repeat("?,", len(batch)-1) + "?"
		if err := scan(placeholders, args); err != nil {
			return err
		}
	}
	return nil
}
