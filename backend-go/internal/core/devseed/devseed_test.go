package devseed

import (
	"testing"
	"time"

	"wattharbor/internal/core/pricing"
)

func TestEmbeddedUsersAndDemoSchemes(t *testing.T) {
	users, err := loadDemoUsers()
	if err != nil {
		t.Fatalf("加载内置 users.json 失败: %v", err)
	}
	if len(users) != 8 {
		t.Fatalf("期望 8 位示例用户，实际 %d", len(users))
	}

	scheme, spec, err := buildDemoScheme()
	if err != nil || spec == "" || scheme.Name != demoTemplateName {
		t.Fatalf("构造示例计费方案失败: err=%v specLen=%d", err, len(spec))
	}

	hist, hSpec, err := buildHistoricalScheme(200, 60)
	if err != nil || hSpec == "" {
		t.Fatalf("构造历史计费方案失败: err=%v", err)
	}
	offers, err := hist.Offers(1, 2, "")
	if err != nil || len(offers) != 1 {
		t.Fatalf("生成历史套餐失败: err=%v offers=%d", err, len(offers))
	}
	now := fixtureTime("2026-05-01T00:00:00Z")
	fee, err := pricing.PriceScheme(hist, offers[0], pricing.Meter{
		StartedAt:      now,
		EndedAt:        now.Add(time.Hour),
		ChargedWh:      15000,
		ChargedSeconds: 3600,
	})
	if err != nil || fee.TotalCents <= 0 {
		t.Fatalf("历史计费计算异常: err=%v fee=%+v", err, fee)
	}

	fallback := fixtureTime("not-a-timestamp")
	if fallback.IsZero() {
		t.Fatal("非法 BASELINE_NOW 应回退到当前时间")
	}
}
