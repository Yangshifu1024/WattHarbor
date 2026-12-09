// Package scheduler 提供对齐原 Worker 的 UTC 定时任务表达式解析、数据库租约调度与执行日志清理。
package scheduler

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
)

// Plan 表示解析后的 UTC 定时调度计划（日历 Cron 或固定间隔 @every）。
type Plan struct {
	isEvery bool
	every   int64
	cal     *calendar
}

type cronField struct {
	values   uint64
	wildcard bool
}

func (f cronField) includes(val uint8) bool {
	return (f.values & (uint64(1) << val)) != 0
}

type calendar struct {
	seconds  cronField
	minutes  cronField
	hours    cronField
	days     cronField
	months   cronField
	weekdays cronField
}

var monthNames = []string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"}
var weekdayNames = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

// ParsePlan 解析 5/6 段 cron 表达式、预设宏（@daily/@hourly 等）及 `@every` 间隔表达式。
func ParsePlan(raw string) (*Plan, error) {
	if strings.Contains(raw, "TZ=") || len(raw) > 64 {
		return nil, errors.New("时区覆盖或表达式过长")
	}
	if dur, ok := strings.CutPrefix(raw, "@every "); ok {
		secs, err := parseDurationSeconds(dur)
		if err != nil {
			return nil, err
		}
		return &Plan{isEvery: true, every: secs}, nil
	}
	expanded := raw
	switch raw {
	case "@yearly", "@annually":
		expanded = "0 0 0 1 1 *"
	case "@monthly":
		expanded = "0 0 0 1 * *"
	case "@weekly":
		expanded = "0 0 0 * * 0"
	case "@daily", "@midnight":
		expanded = "0 0 0 * * *"
	case "@hourly":
		expanded = "0 0 * * * *"
	}
	fields := strings.Fields(expanded)
	if len(fields) == 5 {
		fields = append([]string{"0"}, fields...)
	}
	if len(fields) != 6 {
		return nil, errors.New("需提供五或六个 cron 字段")
	}
	sec, err := parseCronField(fields[0], 0, 59, nil)
	if err != nil {
		return nil, err
	}
	minF, err := parseCronField(fields[1], 0, 59, nil)
	if err != nil {
		return nil, err
	}
	hr, err := parseCronField(fields[2], 0, 23, nil)
	if err != nil {
		return nil, err
	}
	day, err := parseCronField(fields[3], 1, 31, nil)
	if err != nil {
		return nil, err
	}
	mon, err := parseCronField(fields[4], 1, 12, monthNames)
	if err != nil {
		return nil, err
	}
	wd, err := parseCronField(fields[5], 0, 6, weekdayNames)
	if err != nil {
		return nil, err
	}
	return &Plan{
		cal: &calendar{
			seconds:  sec,
			minutes:  minF,
			hours:    hr,
			days:     day,
			months:   mon,
			weekdays: wd,
		},
	}, nil
}

// Next 计算指定时刻（UTC）之后的下一次合法执行时刻；超过 5 年无匹配返回 false。
func (p *Plan) Next(after time.Time) (time.Time, bool) {
	if p == nil {
		return time.Time{}, false
	}
	start := time.Unix(after.UTC().Unix(), 0).UTC()
	var next time.Time
	var ok bool
	if p.isEvery {
		if p.every > math.MaxInt64/int64(time.Second) {
			return time.Time{}, false
		}
		next = start.Add(time.Duration(p.every) * time.Second)
		ok = true
	} else {
		next, ok = p.cal.next(start.Add(time.Second))
	}
	if !ok || next.Year() > 9999 {
		return time.Time{}, false
	}
	return next, true
}

func (c *calendar) next(start time.Time) (time.Time, bool) {
	year, month, day := start.Date()
	yearLimit := min(year+5, 9999)
	d := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)

	for d.Year() <= yearLimit {
		dom := c.days.includes(uint8(d.Day()))
		dow := c.weekdays.includes(uint8(d.Weekday()))
		var matchesDay bool
		if c.days.wildcard || c.weekdays.wildcard {
			matchesDay = dom && dow
		} else {
			matchesDay = dom || dow
		}
		if c.months.includes(uint8(d.Month())) && matchesDay {
			h0, m0, s0 := 0, 0, 0
			if d.Year() == start.Year() && d.Month() == start.Month() && d.Day() == start.Day() {
				h0, m0, s0 = start.Clock()
			}
			if hh, mm, ss, ok := c.nextClock(uint8(h0), uint8(m0), uint8(s0)); ok {
				return time.Date(d.Year(), d.Month(), d.Day(), int(hh), int(mm), int(ss), 0, time.UTC), true
			}
		}
		d = d.AddDate(0, 0, 1)
	}
	return time.Time{}, false
}

func (c *calendar) nextClock(h0, m0, s0 uint8) (uint8, uint8, uint8, bool) {
	for h := h0; h <= 23; h++ {
		if !c.hours.includes(h) {
			continue
		}
		firstM := uint8(0)
		if h == h0 {
			firstM = m0
		}
		for m := firstM; m <= 59; m++ {
			if !c.minutes.includes(m) {
				continue
			}
			firstS := uint8(0)
			if h == h0 && m == m0 {
				firstS = s0
			}
			for s := firstS; s <= 59; s++ {
				if c.seconds.includes(s) {
					return h, m, s, true
				}
			}
		}
	}
	return 0, 0, 0, false
}

func parseCronField(field string, minV, maxV uint8, names []string) (cronField, error) {
	lookupNum := func(val string) (uint8, error) {
		for idx, name := range names {
			if strings.EqualFold(name, val) {
				return minV + uint8(idx), nil
			}
		}
		n, err := strconv.ParseUint(val, 10, 8)
		if err != nil {
			return 0, errors.New("cron 字段值无效")
		}
		return uint8(n), nil
	}

	var values uint64
	wildcard := false
	for _, part := range strings.Split(field, ",") {
		if part == "" {
			continue
		}
		spanStr, stepStr, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			s, err := strconv.Atoi(stepStr)
			if err != nil || s <= 0 {
				return cronField{}, errors.New("cron 步长无效")
			}
			step = s
		}
		lowStr, highStr, hasDash := strings.Cut(spanStr, "-")
		var startV, endV uint8
		if (lowStr == "*" || lowStr == "?") && !hasDash {
			if !hasStep || step == 1 {
				wildcard = true
			}
			startV, endV = minV, maxV
		} else if hasDash {
			s, err1 := lookupNum(lowStr)
			e, err2 := lookupNum(highStr)
			if err1 != nil || err2 != nil {
				return cronField{}, errors.New("cron 字段值无效")
			}
			startV, endV = s, e
		} else {
			s, err := lookupNum(lowStr)
			if err != nil {
				return cronField{}, err
			}
			startV = s
			if hasStep {
				endV = maxV
			} else {
				endV = s
			}
		}
		if startV < minV || startV > endV || endV > maxV {
			return cronField{}, errors.New("cron 字段越界")
		}
		for v := int(startV); v <= int(endV); v += step {
			values |= uint64(1) << uint(v)
		}
	}
	if values == 0 {
		return cronField{}, errors.New("cron 字段为空")
	}
	return cronField{values: values, wildcard: wildcard}, nil
}

func parseDurationSeconds(raw string) (int64, error) {
	if raw == "" {
		return 0, errors.New("cron 时长为空")
	}
	negative := false
	if raw[0] == '-' {
		negative = true
		raw = raw[1:]
	} else if raw[0] == '+' {
		raw = raw[1:]
	}
	if raw == "0" {
		return 1, nil
	}
	if raw == "" {
		return 0, errors.New("cron 时长为空")
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return 0, errors.New("cron 时长无效或溢出")
	}
	if negative {
		return 1, nil
	}
	secs := int64(d / time.Second)
	if secs < 1 {
		secs = 1
	}
	return secs, nil
}
