package charging

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"wattharbor/internal/platform/serviceclient"
)

func TestSynchronizeEndEventsKeepsBatchHealthyWhenOneEventDefers(t *testing.T) {
	var mu sync.Mutex
	var marked []uint64
	var deferred []string
	gw := newEndSyncGateway(t, &mu, &marked, &deferred, http.StatusOK)

	err := synchronizeEndEvents(context.Background(), nil, gw, func(_ context.Context, _ *sql.DB, _ *serviceclient.Client, row queuedEndEvent) (*releasePortReply, string, error) {
		if row.ID == 11 {
			return &releasePortReply{Released: true}, "", nil
		}
		return nil, "dependency", errors.New("missing start command")
	})
	if err != nil {
		t.Fatalf("单条推迟不应让批次失败: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(marked) != 1 || marked[0] != 11 {
		t.Fatalf("应只标记释放成功的事件，实际 %v", marked)
	}
	if len(deferred) != 1 || deferred[0] != "22" {
		t.Fatalf("应推迟依赖未满足的事件，实际 %v", deferred)
	}
}

func TestSynchronizeEndEventsFailsWhenMarkProcessedFails(t *testing.T) {
	var mu sync.Mutex
	var marked []uint64
	var deferred []string
	gw := newEndSyncGateway(t, &mu, &marked, &deferred, http.StatusServiceUnavailable)

	err := synchronizeEndEvents(context.Background(), nil, gw, func(_ context.Context, _ *sql.DB, _ *serviceclient.Client, row queuedEndEvent) (*releasePortReply, string, error) {
		return &releasePortReply{Released: true}, "", nil
	})
	if err == nil {
		t.Fatal("标记接口失败时批次应失败")
	}
	if len(deferred) != 0 {
		t.Fatalf("成功事件不应被推迟，实际 %v", deferred)
	}
}

func TestSynchronizeEndEventsFailsWhenGatewayBecomesUnavailable(t *testing.T) {
	payload, err := json.Marshal(Event{OrderNumber: "123", ConsumerType: 2, EndedAt: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name        string
		deferStatus int
	}{
		{name: "退避也不可用", deferStatus: http.StatusServiceUnavailable},
		{name: "退避仍可写入", deferStatus: http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/internal/end-events":
					writeEnvelope(w, map[string]any{"items": []map[string]any{{"id": 11, "payload": string(payload)}}})
				case "/api/v1/internal/charge-commands/by-order/123":
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
				case "/api/v1/internal/sync-deliveries/defer":
					if test.deferStatus != http.StatusOK {
						http.Error(w, "unavailable", test.deferStatus)
						return
					}
					writeEnvelope(w, map[string]any{"deferred": true})
				default:
					t.Errorf("非预期请求: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			gw, err := serviceclient.New(srv.URL, "0123456789abcdef0123456789abcdef")
			if err != nil {
				t.Fatal(err)
			}
			if err := SynchronizeEndEvents(context.Background(), nil, gw); err == nil {
				t.Fatal("列表成功后读取启动命令返回 503，批次应失败")
			}
		})
	}
}

func TestSynchronizeEndEventsFailsOnUnconfirmedDeferralAndStillMarksOthers(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
	}{
		{name: "退避接口不可用", status: http.StatusServiceUnavailable},
		{name: "退避未确认", status: http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			marked := make(chan []uint64, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/internal/end-events":
					writeEnvelope(w, map[string]any{"items": []map[string]any{{"id": 11, "payload": "{}"}, {"id": 22, "payload": "{}"}}})
				case "/api/v1/internal/sync-deliveries/defer":
					if test.status != http.StatusOK {
						http.Error(w, "unavailable", test.status)
						return
					}
					writeEnvelope(w, map[string]any{"deferred": false})
				case "/api/v1/internal/device-events/mark-processed":
					var body struct {
						IDs []uint64 `json:"ids"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("解码补标请求失败: %v", err)
						http.Error(w, "bad json", http.StatusBadRequest)
						return
					}
					marked <- body.IDs
					writeEnvelope(w, map[string]any{})
				default:
					t.Errorf("非预期请求: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			gw, err := serviceclient.New(srv.URL, "0123456789abcdef0123456789abcdef")
			if err != nil {
				t.Fatal(err)
			}
			err = synchronizeEndEvents(context.Background(), nil, gw, func(_ context.Context, _ *sql.DB, _ *serviceclient.Client, row queuedEndEvent) (*releasePortReply, string, error) {
				if row.ID == 11 {
					return nil, "dependency", errors.New("missing start command")
				}
				return &releasePortReply{Released: true}, "", nil
			})
			if err == nil {
				t.Error("首条退避未确认，批次应失败")
			}
			select {
			case ids := <-marked:
				if len(ids) != 1 || ids[0] != 22 {
					t.Fatalf("只应补标处理成功的事件，实际 %v", ids)
				}
			default:
				t.Fatal("首条退避失败后，第二条仍应补标")
			}
		})
	}
}

func TestSynchronizeEndEventsFailsWhenReleaseConfirmFailsAndStillHandlesOthers(t *testing.T) {
	var mu sync.Mutex
	var marked []uint64
	var deferred []string
	gw := newEndSyncGateway(t, &mu, &marked, &deferred, http.StatusOK)

	var seen []uint64
	err := synchronizeEndEvents(context.Background(), nil, gw, func(_ context.Context, _ *sql.DB, _ *serviceclient.Client, row queuedEndEvent) (*releasePortReply, string, error) {
		seen = append(seen, row.ID)
		switch row.ID {
		case 11:
			return nil, "confirm", errEndEventConfirm
		case 22:
			return &releasePortReply{Released: true}, "", nil
		default:
			t.Fatalf("未知事件 %d", row.ID)
			return nil, "", nil
		}
	})
	if !errors.Is(err, errEndEventConfirm) {
		t.Fatalf("确认写入失败应让批次失败: %v", err)
	}
	if len(seen) != 2 || seen[0] != 11 || seen[1] != 22 {
		t.Fatalf("首条确认失败后仍应继续处理后续事件，实际 %v", seen)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(marked) != 1 || marked[0] != 22 {
		t.Fatalf("确认失败后的成功事件仍应补标，实际 %v", marked)
	}
	if len(deferred) != 0 {
		t.Fatalf("确认写入失败不应按业务推迟，实际 %v", deferred)
	}
}

func TestSynchronizeEndEventsSkipsSupplementalMark(t *testing.T) {
	var mu sync.Mutex
	var marked []uint64
	var deferred []string
	gw := newEndSyncGateway(t, &mu, &marked, &deferred, http.StatusOK)

	err := synchronizeEndEvents(context.Background(), nil, gw, func(_ context.Context, _ *sql.DB, _ *serviceclient.Client, row queuedEndEvent) (*releasePortReply, string, error) {
		switch row.ID {
		case 11:
			return &releasePortReply{Released: true, EventProcessed: true}, "", nil
		case 22:
			return nil, "", nil
		default:
			t.Fatalf("未知事件 %d", row.ID)
			return nil, "", nil
		}
	})
	if err != nil {
		t.Fatalf("已确认或空回执不应让批次失败: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(marked) != 0 {
		t.Fatalf("EventProcessed 与空回执都不应补标，实际 %v", marked)
	}
}

func TestReleaseSettledPortRecognizesConfirmFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": endEventConfirmCode, "message": "结束事件确认暂不可用"})
	}))
	defer srv.Close()
	gw, err := serviceclient.New(srv.URL, "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("serviceclient 初始化失败: %v", err)
	}
	_, err = releaseSettledPort(context.Background(), gw, 9, 3, "C1")
	if !errors.Is(err, errEndEventConfirm) {
		t.Fatalf("业务码 5008 应识别为确认写入失败: %v", err)
	}

	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 5003, "message": "端口释放暂不可用"})
	}))
	defer plain.Close()
	gw, err = serviceclient.New(plain.URL, "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("serviceclient 初始化失败: %v", err)
	}
	_, err = releaseSettledPort(context.Background(), gw, 9, 3, "C1")
	if err == nil || errors.Is(err, errEndEventConfirm) || errors.Is(err, errEndEventGateway) {
		t.Fatalf("普通端口释放失败应保持可重试错误: %v", err)
	}
}

func TestSynchronizeEndEventsFailsWhenGatewayListFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	gw, err := serviceclient.New(srv.URL, "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("serviceclient 初始化失败: %v", err)
	}
	err = synchronizeEndEvents(context.Background(), nil, gw, func(context.Context, *sql.DB, *serviceclient.Client, queuedEndEvent) (*releasePortReply, string, error) {
		t.Fatal("网关列表失败时不应处理事件")
		return nil, "", nil
	})
	if err == nil {
		t.Fatal("读取结束事件失败时批次应失败")
	}
}

func newEndSyncGateway(t *testing.T, mu *sync.Mutex, marked *[]uint64, deferred *[]string, markStatus int) *serviceclient.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/internal/end-events":
			writeEnvelope(w, map[string]any{
				"items": []map[string]any{
					{"id": 11, "payload": "{}"},
					{"id": 22, "payload": "{}"},
				},
			})
		case "/api/v1/internal/device-events/mark-processed":
			if markStatus != http.StatusOK {
				http.Error(w, "mark failed", markStatus)
				return
			}
			var body struct {
				IDs []uint64 `json:"ids"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			mu.Lock()
			*marked = append(*marked, body.IDs...)
			mu.Unlock()
			writeEnvelope(w, map[string]any{})
		case "/api/v1/internal/sync-deliveries/defer":
			raw, _ := io.ReadAll(r.Body)
			var body struct {
				Key string `json:"key"`
			}
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			*deferred = append(*deferred, body.Key)
			mu.Unlock()
			writeEnvelope(w, map[string]any{"deferred": true})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	gw, err := serviceclient.New(srv.URL, "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("serviceclient 初始化失败: %v", err)
	}
	return gw
}

func writeEnvelope(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "ok", "data": data})
}
