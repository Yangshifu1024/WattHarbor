package token

import (
	"testing"
	"time"
)

func TestSignsAndVerifiesUserAndAdminSeparately(t *testing.T) {
	svc, err := New("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	fixed := time.Unix(1_700_000_000, 0).UTC()
	svc.now = func() time.Time { return fixed }

	userTok, err := svc.SignUser(42, "openid-1", "sid-u")
	if err != nil {
		t.Fatalf("SignUser 失败: %v", err)
	}
	uid, sid, ok := svc.Verify(userTok, KindUser)
	if !ok || uid != 42 || sid != "sid-u" {
		t.Fatalf("Verify User 异常: ok=%v uid=%d sid=%q", ok, uid, sid)
	}
	if _, _, ok := svc.Verify(userTok, KindAdmin); ok {
		t.Fatal("User JWT 不得通过 Admin 校验")
	}

	adminTok, err := svc.SignAdmin(7, 1, "sid-a")
	if err != nil {
		t.Fatalf("SignAdmin 失败: %v", err)
	}
	aid, asid, ok := svc.Verify(adminTok, KindAdmin)
	if !ok || aid != 7 || asid != "sid-a" {
		t.Fatalf("Verify Admin 异常: ok=%v aid=%d sid=%q", ok, aid, asid)
	}
	if _, _, ok := svc.Verify(adminTok, KindUser); ok {
		t.Fatal("Admin JWT 不得通过 User 校验")
	}

	// 过期后立即失效（无 leeway）。
	svc.now = func() time.Time { return fixed.Add(time.Duration(AccessSeconds) * time.Second) }
	if _, _, ok := svc.Verify(userTok, KindUser); ok {
		t.Fatal("到期瞬间应拒绝 User JWT")
	}
}
