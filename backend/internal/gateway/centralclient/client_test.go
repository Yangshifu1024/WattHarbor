package centralclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAuthorizationHandlesStatusCodesAndData(t *testing.T) {
	var seenPath string
	var seenQuery string
	var seenToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		seenQuery = r.URL.RawQuery
		seenToken = r.Header.Get("X-Service-Token")
		switch r.URL.Path {
		case "/api/v1/internal/charge-orders/ORD-OK/start-authorization":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"order_no": "ORD-OK", "port_no": 1},
			})
		case "/api/v1/internal/charge-orders/ORD-CONFLICT/stop-authorization":
			w.WriteHeader(http.StatusConflict)
		case "/api/v1/internal/charge-orders/ORD-ERR/start-authorization":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := New(srv.URL, "secret-token")
	if err != nil {
		t.Fatal(err)
	}

	var out struct {
		OrderNo string `json:"order_no"`
		PortNo  uint8  `json:"port_no"`
	}
	uid := uint64(42)
	ok, err := Authorization(context.Background(), client, "ORD-OK", "start-authorization", &uid, &out)
	if err != nil || !ok || out.OrderNo != "ORD-OK" || out.PortNo != 1 {
		t.Fatalf("期望授权成功: ok=%v out=%+v err=%v", ok, out, err)
	}
	if seenPath != "/api/v1/internal/charge-orders/ORD-OK/start-authorization" || seenQuery != "user_id=42" || seenToken != "secret-token" {
		t.Fatalf("请求路径或头信息异常: path=%s query=%s token=%s", seenPath, seenQuery, seenToken)
	}

	if ok, err := Authorization(context.Background(), client, "ORD/BAD", "start-authorization", nil, &out); err != nil || ok {
		t.Fatalf("非法订单号应直接返回 false: ok=%v err=%v", ok, err)
	}
	if ok, err := Authorization(context.Background(), client, "ORD-CONFLICT", "stop-authorization", nil, &out); err != nil || ok {
		t.Fatalf("409 应返回 ok=false err=nil: ok=%v err=%v", ok, err)
	}
	if _, err := Authorization(context.Background(), client, "ORD-ERR", "start-authorization", nil, &out); err == nil {
		t.Fatal("503 应返回依赖错误")
	}
}
