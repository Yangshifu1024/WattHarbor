package scheduler

import (
	"testing"
	"time"
)

func TestPlanNextFollowsLegacyUTCRules(t *testing.T) {
	parseT := func(raw string) time.Time {
		tm, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			t.Fatalf("解析时刻 %s 失败: %v", raw, err)
		}
		return tm.UTC()
	}

	cases := []struct {
		expr  string
		after string
		want  string
	}{
		{"0 * * * *", "2026-11-29T00:00:00Z", "2026-11-29T01:00:00Z"},
		{"0/5 * * * * *", "2026-11-29T00:00:01.500Z", "2026-11-29T00:00:05Z"},
		{"@weekly", "2026-11-29T00:00:00Z", "2026-12-06T00:00:00Z"},
		{"0 0 15 NOV,DEC MON", "2026-11-29T00:00:00Z", "2026-11-30T00:00:00Z"},
		{"0 0 */2 * MON", "2026-11-29T00:00:00Z", "2026-11-30T00:00:00Z"},
		{"0 0 ?/1 * MON", "2026-11-30T00:00:00Z", "2026-12-07T00:00:00Z"},
		{"@every 1m.5s750ms", "2026-11-29T00:00:00.411Z", "2026-11-29T00:01:01Z"},
		{"@every -1s", "2026-11-29T00:00:00.411Z", "2026-11-29T00:00:01Z"},
	}
	for _, tc := range cases {
		p, err := ParsePlan(tc.expr)
		if err != nil {
			t.Fatalf("ParsePlan(%q) 失败: %v", tc.expr, err)
		}
		got, ok := p.Next(parseT(tc.after))
		want := parseT(tc.want)
		if !ok || !got.Equal(want) {
			t.Fatalf("Plan(%q).Next(%s) = (%v, %v), want %v", tc.expr, tc.after, got, ok, want)
		}
	}

	for _, bad := range []string{
		"TZ=UTC 0 0 * * *",
		"0 0 * * 7",
		"0 0 * * * 2029 *",
		"0 0 * * * * 2029",
		"0 0 * * MON#1",
		"0 0 1,*/0 * *",
		"@every 1d",
		"@every 99999999999h",
	} {
		if _, err := ParsePlan(bad); err == nil {
			t.Fatalf("期望拒绝非法表达式 %q", bad)
		}
	}

	feb31, err := ParsePlan("0 0 31 2 *")
	if err != nil {
		t.Fatalf("ParsePlan(0 0 31 2 *) 失败: %v", err)
	}
	if _, ok := feb31.Next(parseT("2026-11-29T00:00:00Z")); ok {
		t.Fatal("2 月 31 日 5 年内应无合法执行时刻")
	}
}
