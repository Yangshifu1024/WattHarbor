package payments

import "testing"

func int64Ptr(v int64) *int64 { return &v }

func TestDiscountCentsAndPayableLeavesAtLeastOneCent(t *testing.T) {
	if d, reason := DiscountCents(1_000, "amount", int64Ptr(300), nil, 0); reason != "" || d != 300 {
		t.Fatalf("满减 300 期望得 300, reason=%q d=%d", reason, d)
	}
	if d, reason := DiscountCents(1_000, "amount", int64Ptr(5_000), nil, 0); reason != "" || d != 999 {
		t.Fatalf("满减封顶期望保留 1 分实付 (d=999), reason=%q d=%d", reason, d)
	}
	if _, reason := DiscountCents(1_000, "amount", int64Ptr(300), nil, 2_000); reason != "未达到优惠券最低消费" {
		t.Fatalf("未达门槛提示不符: %q", reason)
	}
	if d, reason := DiscountCents(1_000, "percentage", nil, int64Ptr(8_000), 0); reason != "" || d != 200 {
		t.Fatalf("八折期望抵扣 200, reason=%q d=%d", reason, d)
	}
	// 10 分的 33.33% 保留额：(10 * 3333 + 5000) / 10000 = 3，折扣 7 分。
	if d, reason := DiscountCents(10, "percentage", nil, int64Ptr(3_333), 0); reason != "" || d != 7 {
		t.Fatalf("百分比半入期望抵扣 7, reason=%q d=%d", reason, d)
	}
	if _, reason := DiscountCents(1, "amount", int64Ptr(50), nil, 0); reason != "优惠后没有可抵扣金额" {
		t.Fatalf("1 分钱不可折提示不符: %q", reason)
	}
	if _, reason := DiscountCents(1_000, "time_free", nil, nil, 0); reason != "免时长券暂不能在下单时抵扣现金" {
		t.Fatalf("免时长券提示不符: %q", reason)
	}
	if p, ok := PayableCents(1_000, 999); !ok || p != 1 {
		t.Fatalf("实付至少 1 分失败: ok=%v p=%d", ok, p)
	}
	if _, ok := PayableCents(1_000, 1_000); ok {
		t.Fatal("全额抵扣实付为 0 时必须拒绝")
	}
}
