package payment

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"wattharbor/internal/integration/paychannel"
)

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

func TestNormalizePayMethodAndStartReplyJSON(t *testing.T) {
	for _, tc := range []struct {
		raw    string
		want   string
		wantOK bool
	}{
		{"", PayMethodWechat, true},
		{"wechat", PayMethodWechat, true},
		{" balance ", PayMethodBalance, true},
		{"alipay", "", false},
		{"mixed", "", false},
	} {
		got, ok := NormalizePayMethod(tc.raw)
		if ok != tc.wantOK || got != tc.want {
			t.Fatalf("NormalizePayMethod(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.wantOK)
		}
	}

	balRaw, err := json.Marshal(StartReply{
		IntentID:        "intent-1",
		MerchantOrderNo: "P100",
		PayMethod:       PayMethodBalance,
		Paid:            true,
		ChargeOrderNo:   "C202612090001",
		ExpiresAt:       time.Unix(1700000000, 0).UTC(),
	})
	if err != nil {
		t.Fatalf("序列化余额 StartReply 失败: %v", err)
	}
	balText := string(balRaw)
	if !strings.Contains(balText, `"pay_method":"balance"`) || !strings.Contains(balText, `"paid":true`) || !strings.Contains(balText, `"charge_order_no":"C202612090001"`) {
		t.Fatalf("余额 StartReply JSON 缺少字段: %s", balText)
	}
	if strings.Contains(balText, `"payment_params"`) {
		t.Fatalf("余额 StartReply 不应包含 payment_params: %s", balText)
	}

	wxRaw, err := json.Marshal(StartReply{
		IntentID:        "intent-2",
		MerchantOrderNo: "P101",
		PayMethod:       PayMethodWechat,
		Paid:            false,
		PaymentParams:   &paychannel.PrepayReply{Provider: "simulation", PrepayID: "SIMP101"},
		ExpiresAt:       time.Unix(1700000000, 0).UTC(),
	})
	if err != nil {
		t.Fatalf("序列化微信 StartReply 失败: %v", err)
	}
	if !strings.Contains(string(wxRaw), `"payment_params":{"provider":"simulation","prepay_id":"SIMP101"`) || !strings.Contains(string(wxRaw), `"paid":false`) {
		t.Fatalf("微信 StartReply JSON 缺少 payment_params: %s", string(wxRaw))
	}
}
