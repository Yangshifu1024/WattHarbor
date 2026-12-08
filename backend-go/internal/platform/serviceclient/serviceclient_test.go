package serviceclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNewValidation(t *testing.T) {
	for _, bad := range []string{
		"ftp://127.0.0.1:8082",
		"http://user:pass@127.0.0.1:8082",
		"http://127.0.0.1:8082/subpath",
		"http://127.0.0.1:8082?a=1",
		"http://127.0.0.1:8082#frag",
	} {
		if _, err := New(bad, "tok"); err == nil {
			t.Fatalf("非法地址 %q 应返回错误", bad)
		}
	}
	if _, err := New("http://127.0.0.1:8082", ""); err == nil {
		t.Fatal("空服务令牌应返回错误")
	}
}

func TestClientRequestEscapeTokenAndLimits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health/ready" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Header.Get("X-Service-Token") != "svc-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.EscapedPath() {
		case "/api/v1/internal/orders/ORD%2F1%3Fx=1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"data":{"ok":true}}`))
		case "/api/v1/internal/big":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"data":"` + strings.Repeat("a", 200) + `"}`))
		case "/api/v1/internal/bizerr":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":2009,"data":null}`))
		case "/api/v1/internal/redirect":
			http.Redirect(w, r, "/health/ready", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := New(srv.URL, "svc-tok")
	if err != nil {
		t.Fatalf("创建客户端失败: %v", err)
	}
	if err := client.Ready(context.Background()); err != nil {
		t.Fatalf("Ready 探测失败: %v", err)
	}

	type okReply struct {
		OK bool `json:"ok"`
	}
	got, err := DoJSON[okReply](context.Background(), client, http.MethodGet, []string{"api", "v1", "internal", "orders", "ORD/1?x=1"}, nil, nil)
	if err != nil || !got.OK {
		t.Fatalf("路径转义或解码失败: got=%+v err=%v", got, err)
	}

	// 禁止重定向：302 不应自动跟随。
	reqRedir, _ := client.BuildRequest(context.Background(), http.MethodGet, []string{"api", "v1", "internal", "redirect"}, nil, nil)
	respRedir, err := client.Send(reqRedir)
	if err != nil {
		t.Fatalf("发送请求失败: %v", err)
	}
	_ = respRedir.Body.Close()
	if respRedir.StatusCode != http.StatusFound {
		t.Fatalf("不应跟随重定向，期望 302，实际 %d", respRedir.StatusCode)
	}

	// 响应超限检查。
	reqBig, _ := client.BuildRequest(context.Background(), http.MethodGet, []string{"api", "v1", "internal", "big"}, nil, nil)
	respBig, _ := client.Send(reqBig)
	defer func() { _ = respBig.Body.Close() }()
	if _, err := BoundedJSON[string](respBig, http.StatusOK, 64); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("期望 ErrResponseTooLarge，实际为 %v", err)
	}

	// 非零业务码映射为 BusinessError。
	reqBiz, _ := client.BuildRequest(context.Background(), http.MethodGet, []string{"api", "v1", "internal", "bizerr"}, nil, nil)
	respBiz, _ := client.Send(reqBiz)
	defer func() { _ = respBiz.Body.Close() }()
	var bizErr *BusinessError
	if _, err := BoundedJSON[any](respBiz, http.StatusOK, 1024); !errors.As(err, &bizErr) || bizErr.Code != 2009 {
		t.Fatalf("期望 BusinessError(2009)，实际为 %v", err)
	}
}
