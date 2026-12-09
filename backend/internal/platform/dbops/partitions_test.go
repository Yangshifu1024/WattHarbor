package dbops

import (
	"strings"
	"testing"
	"time"
)

func TestParseThroughMonth(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	defaultTarget, err := ParseThroughMonth("", now)
	if err != nil || defaultTarget.Format("2006-01") != "2027-12" {
		t.Fatalf("默认 12 个月结果异常: %v %v", defaultTarget, err)
	}
	explicit, err := ParseThroughMonth("2028-03", now)
	if err != nil || explicit.Format("2006-01-02") != "2028-03-01" {
		t.Fatalf("显式月份解析异常: %v %v", explicit, err)
	}
	if _, err := ParseThroughMonth("2028-13", now); err == nil {
		t.Fatal("期望非法月份报错")
	}
	if _, err := ParseThroughMonth("2032-01", now); err == nil {
		t.Fatal("期望超过 5 年上限报错")
	}
}

func TestPlanPartitionAdditions(t *testing.T) {
	existing := []PartitionEntity{
		{Name: "p_2026m11", Description: "740299", Expression: "to_days(`created_month`)"},
		{Name: "p_max", Description: "MAXVALUE", Expression: "to_days(`created_month`)"},
	}
	boundary := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	through := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)

	additions, err := PlanPartitionAdditions(existing, boundary, through)
	if err != nil {
		t.Fatalf("PlanPartitionAdditions 失败: %v", err)
	}
	if len(additions) != 3 {
		t.Fatalf("期望 3 个增量分区，实际 %d: %v", len(additions), additions)
	}
	if additions[0] != "PARTITION p_2026m12 VALUES LESS THAN (TO_DAYS('2027-01-01'))" ||
		additions[2] != "PARTITION p_2027m02 VALUES LESS THAN (TO_DAYS('2027-03-01'))" {
		t.Fatalf("分区 SQL 生成异常: %v", additions)
	}
}

func TestPlanPartitionAdditionsValidation(t *testing.T) {
	valid := []PartitionEntity{
		{Name: "p_2026m11", Description: "740299", Expression: "to_days(`created_month`)"},
		{Name: "p_max", Description: "MAXVALUE", Expression: "to_days(`created_month`)"},
	}
	if _, err := PlanPartitionAdditions(valid, time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)); err == nil || !strings.Contains(err.Error(), "月首") {
		t.Fatalf("期望非月首报错，实际: %v", err)
	}
	if _, err := PlanPartitionAdditions([]PartitionEntity{
		{Name: "p_2026m11", Description: "740299", Expression: "to_days(`other`)"},
		{Name: "p_max", Description: "MAXVALUE", Expression: "to_days(`other`)"},
	}, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)); err == nil {
		t.Fatal("期望非法分区表达式报错")
	}
	if _, err := PlanPartitionAdditions(valid, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)); err == nil || !strings.Contains(err.Error(), "已存在") {
		t.Fatalf("期望重复分区名报错，实际: %v", err)
	}
}
