package migrations

import (
	"os"
	"strings"
	"testing"
)

func TestCurrentVersionValidation(t *testing.T) {
	got, err := CurrentVersion([]historyEntry{
		{version: 2, applied: false},
		{version: 2, applied: true},
		{version: 1, applied: true},
		{version: 0, applied: true},
	}, 2)
	if err != nil || got != 1 {
		t.Fatalf("期望回滚后版本为 1，got=%d err=%v", got, err)
	}

	for _, bad := range [][]historyEntry{
		{{version: -2, applied: true}, {version: 1, applied: true}, {version: 0, applied: true}},
		{{version: 3, applied: true}, {version: 1, applied: true}, {version: 0, applied: true}},
		{{version: 2, applied: true}, {version: 0, applied: true}},
	} {
		if _, err := CurrentVersion(bad, 2); err == nil {
			t.Fatalf("异常版本历史 %+v 必须报错", bad)
		}
	}
}

func TestUnifiedAndCentralPlansAgainstRepoSQL(t *testing.T) {
	dir := "../../../../backend/migrations"
	fsys := os.DirFS(dir)

	targets, err := Plan(SelectionUnified)
	if err != nil || len(targets) != 1 {
		t.Fatalf("单库计划期望 1 个目标，got=%d err=%v", len(targets), err)
	}
	var plans []string
	for _, step := range targets[0].Steps {
		sqlText, err := step.SQL(fsys)
		if err != nil {
			t.Fatalf("解析步骤 %s 失败: %v", step.path, err)
		}
		if strings.Contains(sqlText, "+goose Down") {
			t.Fatalf("步骤 %s Up 段泄漏了 +goose Down", step.path)
		}
		plans = append(plans, sqlText)
	}

	if !strings.Contains(plans[0], "CREATE TABLE `event_outbox`") {
		t.Fatal("plans[0] 应保留 central event_outbox")
	}
	if !strings.Contains(plans[1], "CREATE TABLE `gateway_event_outbox`") || strings.Contains(plans[1], "`event_outbox`") {
		t.Fatal("plans[1] 单库模式下必须仅将 gateway event_outbox 重命名为 gateway_event_outbox")
	}
	if !strings.Contains(plans[2], "CREATE TABLE `scheduled_task`") {
		t.Fatal("plans[2] 应包含 worker_db scheduled_task")
	}
	if !strings.Contains(plans[3], "ADD UNIQUE KEY `uk_invoice_active`") {
		t.Fatal("plans[3] 应包含发票唯一索引")
	}
	if !strings.Contains(plans[4], "uk_active_coupon_grant") {
		t.Fatal("plans[4] 应包含优惠券预占唯一索引")
	}
	if !strings.Contains(plans[5], "DROP COLUMN `status`") {
		t.Fatal("plans[5] 应包含订单状态拆分")
	}
	if !strings.Contains(plans[6], "CREATE TABLE `role_assignments`") {
		t.Fatal("plans[6] 应包含 grant role_assignments 表创建")
	}

	centralTargets, err := Plan(SelectionCentral)
	if err != nil || len(centralTargets) != 1 {
		t.Fatalf("central 计划期望 1 个目标: %v", err)
	}
	c4, err := centralTargets[0].Steps[2].SQL(fsys)
	if err != nil || c4 != plans[4] {
		t.Fatalf("central 第 3 步应与 unified 第 5 步完全一致")
	}
	c5, err := centralTargets[0].Steps[3].SQL(fsys)
	if err != nil || c5 != plans[5] {
		t.Fatalf("central 第 4 步应与 unified 第 6 步完全一致")
	}
	c6, err := centralTargets[0].Steps[4].SQL(fsys)
	if err != nil || c6 != plans[6] {
		t.Fatalf("central 第 5 步应与 unified 第 7 步完全一致")
	}
}
