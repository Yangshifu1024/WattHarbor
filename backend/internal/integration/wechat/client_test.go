package wechat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
)

func TestWeChatAuthorizationWireFieldsAndTokenRefresh(t *testing.T) {
	var tokenCalls, phoneCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sns/jscode2session":
			if got := r.URL.Query().Get("js_code"); got != "login-code" {
				t.Errorf("js_code 不符: %q", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"openid": "test-openid", "unionid": "test-unionid"})
		case "/cgi-bin/stable_token":
			n := tokenCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "test-token-" + strconv.Itoa(int(n)),
				"expires_in":   7200,
			})
		case "/wxa/business/getuserphonenumber":
			phoneCalls.Add(1)
			var body struct {
				Code string `json:"code"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Code == "expired-code" {
				_ = json.NewEncoder(w).Encode(map[string]any{"errcode": 42001})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errcode":    0,
				"phone_info": map[string]any{"purePhoneNumber": "13900001234"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ch, err := NewLoginChannel(LoginModeWechat, "fixture-app", "fixture-secret")
	if err != nil {
		t.Fatalf("NewLoginChannel 失败: %v", err)
	}
	ch.origin = srv.URL

	ident, err := ch.ExchangeLoginCode(context.Background(), "login-code")
	if err != nil || ident.OpenID != "test-openid" || ident.UnionID != "test-unionid" {
		t.Fatalf("ExchangeLoginCode 异常: ident=%+v err=%v", ident, err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	for _, c := range []string{"first", "second"} {
		go func(code string) {
			defer wg.Done()
			p, err := ch.ExchangePhone(context.Background(), code)
			if err != nil || p != "13900001234" {
				t.Errorf("ExchangePhone(%s) 失败: p=%q err=%v", code, p, err)
			}
		}(c)
	}
	wg.Wait()
	if tokenCalls.Load() != 1 {
		t.Fatalf("稳定凭据应并发复用仅调用 1 次，实际 %d", tokenCalls.Load())
	}
	if _, err := ch.ExchangePhone(context.Background(), "expired-code"); err == nil {
		t.Fatal("42001 过期凭证应失败并刷新缓存")
	}
	if p, err := ch.ExchangePhone(context.Background(), "new-code"); err != nil || p != "13900001234" {
		t.Fatalf("刷新凭据后重新换号失败: p=%q err=%v", p, err)
	}
	if tokenCalls.Load() != 2 || phoneCalls.Load() != 4 {
		t.Fatalf("调用计数不符: token=%d phone=%d", tokenCalls.Load(), phoneCalls.Load())
	}
}
