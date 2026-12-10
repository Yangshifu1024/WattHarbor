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
