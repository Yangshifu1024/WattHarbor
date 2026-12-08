// Package dbtime 统一处理查询参数中的 RFC3339 时间解析与 MySQL UTC DATETIME(3)/微秒字符串格式化。
package dbtime

import (
	"errors"
	"time"
)

// ParseOptionalRFC3339 解析可选 RFC3339 时间字符串并转为 UTC；空字符串返回 (nil, nil)。
func ParseOptionalRFC3339(raw string) (*time.Time, error) {
	if raw == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil, errors.New("时间须为 RFC 3339 格式")
	}
	utc := t.UTC()
	return &utc, nil
}

// FormatMySQLParam 将 UTC 时间格式化为带毫秒/纳秒精度的 MySQL 日期时间参数串。
func FormatMySQLParam(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.000000000")
}

// UTCMillis 将时间截断对齐到 UTC 毫秒边界。
func UTCMillis(t time.Time) time.Time {
	return t.UTC().Truncate(time.Millisecond)
}

// CurrentMonthStartUTC 返回指定时刻所在 UTC 月份的第一天日期（YYYY-MM-DD），用于月分区裁剪写入。
func CurrentMonthStartUTC(t time.Time) string {
	utc := t.UTC()
	return time.Date(utc.Year(), utc.Month(), 1, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
}
