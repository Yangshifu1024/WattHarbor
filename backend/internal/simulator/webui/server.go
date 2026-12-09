// Package webui 提供模拟器单进程内嵌 Web 控制台（原生挂载于 /simulator/）及 REST/SSE 接口。
package webui

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strings"
	"time"

	"wattharbor/internal/simulator/dc589"
	"wattharbor/internal/simulator/manager"
)

// DefaultListenAddr 为模拟器 Web 控制台固定监听地址。
const DefaultListenAddr = "0.0.0.0:9190"

const (
	basePath             = "/simulator"
	defaultBodyLimit     = 64 << 10
	importBodyLimit      = 1 << 20
	controlBodyLimit     = 4096
	sseThrottleInterval  = 250 * time.Millisecond
	sseMeterInterval     = 1 * time.Second
	sseKeepaliveInterval = 15 * time.Second
)

//go:embed assets/*
var assetsFS embed.FS

type errorReply struct {
	Error string `json:"error"`
}

type messageReply struct {
	Message string `json:"message"`
}

type readyReply struct {
	Status string `json:"status"`
}

type controlReply struct {
	State *dc589.Snapshot `json:"state"`
}

type updateReply struct {
	manager.SimulatorDetailReply
	Reconnected bool `json:"reconnected"`
}

// Serve 启动单进程模拟器 Web 控制台，监听指定地址直到收到取消信号。
func Serve(ctx context.Context, addr string) error {
	mgr := manager.New()
	defer mgr.Close()

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("监听模拟器 Web 地址 %s 失败: %w", addr, err)
	}
	defer func() { _ = ln.Close() }()

	srv := &http.Server{
		Handler:           NewHandler(mgr),
		ReadHeaderTimeout: 5 * time.Second,
	}

	fmt.Printf("WattHarbor Simulator Web 控制台已启动: http://%s%s/\n", ln.Addr().String(), basePath)

	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("运行模拟器 Web 服务失败: %w", err)
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return <-errCh
	case err := <-errCh:
		return err
	}
}

// NewHandler 构建挂载于 /simulator/ 的完整 HTTP 路由处理器（页面、静态资源、REST 与 SSE）。
func NewHandler(mgr *manager.Manager) http.Handler {
	subFS, err := fs.Sub(assetsFS, "assets")
	if err != nil {
		panic(err)
	}
	indexHTML, err := fs.ReadFile(subFS, "index.html")
	if err != nil {
		panic(err)
	}
	assetHandler := http.StripPrefix(basePath+"/assets/", http.FileServerFS(subFS))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health/ready", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, readyReply{Status: "ok"})
	})

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, basePath+"/", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("GET "+basePath, func(w http.ResponseWriter, r *http.Request) {
		target := basePath + "/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusMovedPermanently) //nolint:gosec // 目标路径固定为同域 /simulator/，仅保留查询参数，不存在开放重定向
	})
	mux.HandleFunc("GET "+basePath+"/{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(indexHTML)
	})
	mux.Handle("GET "+basePath+"/assets/", assetHandler)

	// 多实例管理接口
	mux.HandleFunc("GET "+basePath+"/api/simulators", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, mgr.List())
	})
	mux.HandleFunc("POST "+basePath+"/api/simulators", func(w http.ResponseWriter, r *http.Request) {
		var req manager.CreateSimulatorRequest
		if err := readJSONBody(w, r, defaultBodyLimit, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, errorReply{Error: err.Error()})
			return
		}
		detail, err := mgr.Create(req)
		if err != nil {
			writeManagerErr(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, detail)
	})
	mux.HandleFunc("POST "+basePath+"/api/simulators/batch", func(w http.ResponseWriter, r *http.Request) {
		var req manager.BatchCreateRequest
		if err := readJSONBody(w, r, defaultBodyLimit, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, errorReply{Error: err.Error()})
			return
		}
		res, err := mgr.BatchCreate(req)
		if err != nil {
			writeManagerErr(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, res)
	})
	mux.HandleFunc("POST "+basePath+"/api/simulators/preset/dev", func(w http.ResponseWriter, r *http.Request) {
		var req manager.DevPresetRequest
		if err := readOptionalJSONBody(w, r, defaultBodyLimit, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, errorReply{Error: err.Error()})
			return
		}
		res, err := mgr.CreateDevPreset(req)
		if err != nil {
			writeManagerErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("POST "+basePath+"/api/simulators/start-all", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, mgr.StartAll())
	})
	mux.HandleFunc("POST "+basePath+"/api/simulators/stop-all", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, mgr.StopAll())
	})
	mux.HandleFunc("GET "+basePath+"/api/simulators/export", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, mgr.ExportConfigs())
	})
	mux.HandleFunc("POST "+basePath+"/api/simulators/import", func(w http.ResponseWriter, r *http.Request) {
		var req manager.ImportConfigRequest
		if err := readJSONBody(w, r, importBodyLimit, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, errorReply{Error: err.Error()})
			return
		}
		res, err := mgr.ImportConfigs(req)
		if err != nil {
			writeManagerErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	// 单台模拟器详情、参数配置、启停与控制接口
	mux.HandleFunc("GET "+basePath+"/api/simulators/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		includeFrames := r.URL.Query().Get("include_frames") != "0"
		detail, ok := mgr.Get(id, includeFrames)
		if !ok {
			writeJSON(w, http.StatusNotFound, errorReply{Error: manager.ErrNotFound.Error()})
			return
		}
		writeJSON(w, http.StatusOK, detail)
	})
	mux.HandleFunc("PUT "+basePath+"/api/simulators/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var req manager.UpdateSimulatorRequest
		if err := readJSONBody(w, r, defaultBodyLimit, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, errorReply{Error: err.Error()})
			return
		}
		detail, reconnected, err := mgr.Update(r.Context(), id, req)
		if err != nil {
			writeManagerErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updateReply{SimulatorDetailReply: detail, Reconnected: reconnected})
	})
	mux.HandleFunc("DELETE "+basePath+"/api/simulators/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := mgr.Delete(id); err != nil {
			writeManagerErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, messageReply{Message: "已删除模拟器"})
	})
	mux.HandleFunc("POST "+basePath+"/api/simulators/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		detail, err := mgr.Start(r.PathValue("id"))
		if err != nil {
			writeManagerErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, detail)
	})
	mux.HandleFunc("POST "+basePath+"/api/simulators/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		detail, err := mgr.Stop(r.PathValue("id"))
		if err != nil {
			writeManagerErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, detail)
	})
	mux.HandleFunc("POST "+basePath+"/api/simulators/{id}/restart", func(w http.ResponseWriter, r *http.Request) {
		detail, err := mgr.Restart(r.PathValue("id"))
		if err != nil {
			writeManagerErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, detail)
	})
	mux.HandleFunc("POST "+basePath+"/api/simulators/{id}/clone", func(w http.ResponseWriter, r *http.Request) {
		detail, err := mgr.Clone(r.PathValue("id"))
		if err != nil {
			writeManagerErr(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, detail)
	})
	mux.HandleFunc("POST "+basePath+"/api/simulators/{id}/events", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		limited := http.MaxBytesReader(w, r.Body, controlBodyLimit)
		raw, err := io.ReadAll(limited)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, errorReply{Error: err.Error()})
			return
		}
		ev, err := dc589.ParseControlEvent(raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, errorReply{Error: err.Error()})
			return
		}
		snap, err := mgr.DispatchEvent(r.Context(), id, ev)
		if err != nil {
			writeManagerErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, controlReply{State: snap})
	})
	mux.HandleFunc("DELETE "+basePath+"/api/simulators/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		if err := mgr.ClearLogs(r.PathValue("id")); err != nil {
			writeManagerErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, messageReply{Message: "日志已清空"})
	})

	// SSE 实时推送流
	mux.HandleFunc("GET "+basePath+"/api/events", func(w http.ResponseWriter, r *http.Request) {
		serveSSE(w, r, mgr)
	})

	return mux
}

func serveSSE(w http.ResponseWriter, r *http.Request, mgr *manager.Manager) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, errorReply{Error: "当前响应不支持流式推送"})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	sendUpdate := func(list manager.SimulatorListReply) bool {
		payload, err := json.Marshal(list)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "event: update\ndata: %s\n\n", payload); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	if !sendUpdate(mgr.List()) {
		return
	}

	subCh := mgr.Subscribe(r.Context())
	meterTicker := time.NewTicker(sseMeterInterval)
	defer meterTicker.Stop()
	keepalive := time.NewTicker(sseKeepaliveInterval)
	defer keepalive.Stop()

	var throttle *time.Timer
	var throttleCh <-chan time.Time
	defer func() {
		if throttle != nil {
			throttle.Stop()
		}
	}()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-subCh:
			if throttle == nil {
				throttle = time.NewTimer(sseThrottleInterval)
				throttleCh = throttle.C
			}
		case <-throttleCh:
			throttle.Stop()
			throttle = nil
			throttleCh = nil
			if !sendUpdate(mgr.List()) {
				return
			}
		case <-meterTicker.C:
			list := mgr.List()
			if list.Stats.ChargingPorts > 0 {
				if !sendUpdate(list) {
					return
				}
			}
		case <-keepalive.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func readJSONBody(w http.ResponseWriter, r *http.Request, limit int64, dst any) error {
	limited := http.MaxBytesReader(w, r.Body, limit)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return errors.New("请求体不能为空")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("JSON 格式错误: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("JSON 存在多余内容")
	}
	return nil
}

func readOptionalJSONBody(w http.ResponseWriter, r *http.Request, limit int64, dst any) error {
	limited := http.MaxBytesReader(w, r.Body, limit)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("JSON 格式错误: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("JSON 存在多余内容")
	}
	return nil
}

func writeManagerErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, manager.ErrNotFound):
		writeJSON(w, http.StatusNotFound, errorReply{Error: err.Error()})
	case errors.Is(err, manager.ErrInvalidConfig):
		msg := strings.TrimPrefix(err.Error(), manager.ErrInvalidConfig.Error()+": ")
		writeJSON(w, http.StatusBadRequest, errorReply{Error: msg})
	default:
		writeJSON(w, http.StatusInternalServerError, errorReply{Error: err.Error()})
	}
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}
