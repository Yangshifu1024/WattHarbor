package dbtime

import (
	"testing"
	"time"
)

func TestParseAndFormatUTC(t *testing.T) {
	if parsed, err := ParseOptionalRFC3339(""); err != nil || parsed != nil {
		t.Fatalf("空串期望返回 (nil, nil)，实际 (%v, %v)", parsed, err)
	}
	parsed, err := ParseOptionalRFC3339("2026-10-01T08:00:00.123456789+08:00")
	if err != nil || parsed == nil {
		t.Fatalf("RFC3339 解析失败: %v", err)
	}
	if got := FormatMySQLParam(*parsed); got != "2026-10-01 00:00:00.123456789" {
		t.Fatalf("UTC 转换结果不符: %q", got)
	}
	if got := UTCMillis(*parsed).Format(time.RFC3339Nano); got != "2026-10-01T00:00:00.123Z" {
		t.Fatalf("UTCMillis 异常: %q", got)
	}
	if got := CurrentMonthStartUTC(*parsed); got != "2026-10-01" {
		t.Fatalf("CurrentMonthStartUTC 异常: %q", got)
	}
	if _, err := ParseOptionalRFC3339("not-a-time"); err == nil {
		t.Fatal("非法时间格式应报错")
	}
}
