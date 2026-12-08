package identity

import (
	"testing"
	"time"
)

func TestTOTPMatchesRFC6238VectorAndSkewWindow(t *testing.T) {
	// RFC 6238 SHA1 测试密钥 "12345678901234567890" 的 Base32 编码，t = 59 时应为 287082。
	const rfcSecret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	at59 := time.Unix(59, 0).UTC()
	code, ok := TOTPCode(rfcSecret, at59)
	if !ok || code != "287082" {
		t.Fatalf("RFC 6238 t=59 期望 287082，实际 %q ok=%v", code, ok)
	}
	step, ok := TOTPStep(rfcSecret, "287082", at59)
	if !ok || step != 1 {
		t.Fatalf("TOTPStep(t=59) 期望 step=1，实际 %d ok=%v", step, ok)
	}

	at89 := time.Unix(89, 0).UTC()
	step, ok = TOTPStep(rfcSecret, "287082", at89)
	if !ok || step != 1 {
		t.Fatalf("TOTPStep 漂移窗口期望 step=1，实际 %d ok=%v", step, ok)
	}
	if _, ok := TOTPStep(rfcSecret, "000000", at59); ok {
		t.Fatal("错误验证码不应通过")
	}

	gen, err := NewTOTPSecret()
	if err != nil || len(gen) != 32 {
		t.Fatalf("NewTOTPSecret 异常: err=%v len=%d", err, len(gen))
	}
	genCode, ok := TOTPCode(gen, at59)
	if !ok {
		t.Fatal("生成验证码失败")
	}
	if s, ok := TOTPStep(gen, genCode, at59); !ok || s != 1 {
		t.Fatalf("自生成密钥校验失败: s=%d ok=%v", s, ok)
	}
}

func TestOnlyTrustedProxyAddressesAffectClientIP(t *testing.T) {
	trusted, err := ParseTrustedNets([]string{"127.0.0.0/8"})
	if err != nil {
		t.Fatalf("ParseTrustedNets 失败: %v", err)
	}
	xff := "192.0.2.2, 198.51.100.9, 127.0.0.3"
	if got := ClientIP("127.0.0.1:48100", xff, "", nil); got.String() != "127.0.0.1" {
		t.Fatalf("无受信代理时应返回直连 IP，实际 %s", got)
	}
	if got := ClientIP("127.0.0.1:48100", xff, "", trusted); got.String() != "198.51.100.9" {
		t.Fatalf("期望提取 198.51.100.9，实际 %s", got)
	}
	if got := ClientIP("127.0.0.1:48100", "invalid", "203.0.113.7", trusted); got.String() != "203.0.113.7" {
		t.Fatalf("XFF 非法时应回退到 X-Real-IP 203.0.113.7，实际 %s", got)
	}
}
