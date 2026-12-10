package token

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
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

	adminTok, err := svc.SignAdmin(7, "sid-a")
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

func TestAdminTokenOmitsRoleIDsAndLegacyClaimStillVerifies(t *testing.T) {
	svc, err := New("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	fixed := time.Unix(1_700_000_000, 0).UTC()
	svc.now = func() time.Time { return fixed }

	adminTok, err := svc.SignAdmin(7, "sid-a")
	if err != nil {
		t.Fatalf("SignAdmin 失败: %v", err)
	}
	payload := decodePayload(t, adminTok)
	if _, ok := payload["role_ids"]; ok {
		t.Fatalf("新管理员令牌不应包含 role_ids: %#v", payload)
	}
	if _, ok := payload["openid"]; ok {
		t.Fatal("管理员令牌不应包含 openid")
	}

	legacy := signLegacyAdmin(t, svc, fixed, 7, "sid-legacy", []uint64{99})
	aid, sid, ok := svc.Verify(legacy, KindAdmin)
	if !ok || aid != 7 || sid != "sid-legacy" {
		t.Fatalf("带旧 role_ids 的令牌仍应验签通过: ok=%v aid=%d sid=%q", ok, aid, sid)
	}
}

func decodePayload(t *testing.T, token string) map[string]any {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("令牌分段异常: %q", token)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("解码载荷失败: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("解析载荷失败: %v", err)
	}
	return payload
}

func signLegacyAdmin(t *testing.T, svc *Service, now time.Time, adminID uint64, sid string, roleIDs []uint64) string {
	t.Helper()
	hdr, err := json.Marshal(header{Alg: "HS256", Typ: "JWT"})
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{
		"sub":      strconv.FormatUint(adminID, 10),
		"kind":     KindAdmin,
		"sid":      sid,
		"role_ids": roleIDs,
		"iat":      now.Unix(),
		"exp":      now.Unix() + AdminAccessSeconds,
	})
	if err != nil {
		t.Fatal(err)
	}
	encodedHdr := base64.RawURLEncoding.EncodeToString(hdr)
	encodedPayload := base64.RawURLEncoding.EncodeToString(body)
	signingInput := encodedHdr + "." + encodedPayload
	mac := hmac.New(sha256.New, svc.secret)
	_, _ = mac.Write([]byte(signingInput))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return signingInput + "." + sig
}
