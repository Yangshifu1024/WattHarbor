package webui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"wattharbor/internal/simulator/manager"
)

func TestWebUIRoutesAndRESTLifecycle(t *testing.T) {
	mgr := manager.New()
	defer mgr.Close()
	handler := NewHandler(mgr)

	// 健康探针与挂载路径重定向
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("/health/ready 异常: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusTemporaryRedirect || rec.Header().Get("Location") != "/simulator/" {
		t.Fatalf("/ 重定向异常: %d %s", rec.Code, rec.Header().Get("Location"))
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/simulator?foo=1", nil))
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/simulator/?foo=1" {
		t.Fatalf("/simulator 重定向异常: %d %s", rec.Code, rec.Header().Get("Location"))
	}

	// 内嵌静态资源
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/simulator/", "WattHarbor 设备模拟器"},
		{"/simulator/assets/app.css", "--primary"},
		{"/simulator/assets/app.js", "EventSource"},
	} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("%s 静态资源异常: code=%d", tc.path, rec.Code)
		}
	}

	// 创建并操作单台模拟器
	createReq := httptest.NewRequest(http.MethodPost, "/simulator/api/simulators", bytes.NewBufferString(`{"name":"测试桩","gateway":"127.0.0.1:9100","board_id":"5348240514082652","ports":2}`))
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, createReq)
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建模拟器失败: %d %s", rec.Code, rec.Body.String())
	}
	var created manager.SimulatorDetailReply
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	// 修改端口功率（离线状态下也支持直接修改端口参数）
	evReq := httptest.NewRequest(http.MethodPost, "/simulator/api/simulators/"+created.ID+"/events", bytes.NewBufferString(`{"type":"power","port":1,"power_deciwatts":2800}`))
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, evReq)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"power_deciwatts":2800`) {
		t.Fatalf("控制事件执行失败: %d %s", rec.Code, rec.Body.String())
	}

	// 非法 JSON 拒绝
	badReq := httptest.NewRequest(http.MethodPost, "/simulator/api/simulators", bytes.NewBufferString(`{"unknown_field":1}`))
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, badReq)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("未知字段应返回 400: got %d", rec.Code)
	}

	// 不存在 ID 返回 404
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/simulator/api/simulators/missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("不存在设备应返回 404: got %d", rec.Code)
	}
}

func TestWebUISSEStreamsInitialAndUpdatedSnapshots(t *testing.T) {
	mgr := manager.New()
	defer mgr.Close()
	srv := httptest.NewServer(NewHandler(mgr))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/simulator/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("SSE Content-Type 错误: %q", ct)
	}

	scanner := bufio.NewScanner(resp.Body)
	readEventData := func() string {
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "data: ") {
				return strings.TrimPrefix(line, "data: ")
			}
		}
		t.Fatalf("SSE 意外结束: %v", scanner.Err())
		return ""
	}

	first := readEventData()
	if !strings.Contains(first, `"total":0`) {
		t.Fatalf("首帧统计应为空: %s", first)
	}

	if _, err := mgr.CreateDevPreset(manager.DevPresetRequest{Gateway: "127.0.0.1:9100"}); err != nil {
		t.Fatal(err)
	}
	second := readEventData()
	if !strings.Contains(second, `"total":2`) {
		t.Fatalf("新增预设后 SSE 应推送 total=2: %s", second)
	}
}
