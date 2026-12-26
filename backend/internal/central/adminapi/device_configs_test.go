package adminapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	grant "github.com/shipfastlabs/grant/src/go"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/routing"
	"go.laravel.com/web"
	_ "modernc.org/sqlite"

	"wattharbor/internal/domain/device"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/token"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/serviceclient"
	"wattharbor/internal/protocol/dc589"
)

func TestDeviceConfigRoutesMountedAndProtected(t *testing.T) {
	svc, err := NewService(Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	app, err := laravel.New(laravel.Options{
		Env:    testEnv(),
		Errors: httpx.LaravelErrorHandler(),
		Routes: laravel.Routes{
			Bare: func(route *routing.Router, _ *config.Config) {
				RegisterRoutes(route, svc)
			},
		},
	})
	if err != nil {
		t.Fatalf("创建测试 Laravel App 失败: %v", err)
	}

	cases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/admin/devices/DEV-1/config", ""},
		{http.MethodPut, "/api/v1/admin/devices/DEV-1/config", `{}`},
		{http.MethodPost, "/api/v1/admin/devices/DEV-1/config/read", `{}`},
		{http.MethodPost, "/api/v1/admin/devices/DEV-1/config/retry", `{}`},
		{http.MethodPost, "/api/v1/admin/devices/DEV-1/remote-control", `{}`},
		{http.MethodPost, "/api/v1/admin/devices/batch-config", `{}`},
		{http.MethodGet, "/api/v1/admin/device-param-templates", ""},
		{http.MethodPost, "/api/v1/admin/device-param-templates", `{}`},
		{http.MethodGet, "/api/v1/admin/device-param-templates/1", ""},
		{http.MethodPut, "/api/v1/admin/device-param-templates/1", `{}`},
		{http.MethodDelete, "/api/v1/admin/device-param-templates/1", ""},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
		if tc.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code == http.StatusNotFound || rec.Code == http.StatusMethodNotAllowed {
			t.Fatalf("路由未正确挂载 %s %s: status=%d", tc.method, tc.path, rec.Code)
		}
	}
}

func TestDeviceConfigPermissionsAndGatewayErrorMapping(t *testing.T) {
	for _, role := range []rbac.Role{rbac.CustomerAdmin, rbac.CustomerOps} {
		codes := rbac.PermissionCodes(role)
		joined := strings.Join(codes, ",")
		if !strings.Contains(joined, "device.read") || !strings.Contains(joined, "device.operate") {
			t.Fatalf("角色 %s 必须具备 device.read 与 device.operate", role)
		}
	}
	for _, role := range []rbac.Role{rbac.CustomerCS, rbac.CustomerFinance} {
		codes := rbac.PermissionCodes(role)
		joined := strings.Join(codes, ",")
		if strings.Contains(joined, "device.operate") {
			t.Fatalf("角色 %s 不应持有 device.operate", role)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":    2002,
			"message": "设备存在正在充电的端口，禁止执行远程复位或升级",
		})
	}))
	defer srv.Close()

	gwClient, err := serviceclient.New(srv.URL, "test-token")
	if err != nil {
		t.Fatal(err)
	}
	cmd := parseRemoteCmdMust(t, device.DeviceRemoteControlRequest{Action: ptrStr("reset")})
	_, rcErr := device.TriggerRemoteControl(t.Context(), gwClient, "DEV-1", cmd)
	resp := respondDeviceConfigError(nil, rcErr)
	if resp == nil {
		t.Fatal("期望返回冲突响应")
	}
}

func TestDeviceConfigHandlersEndToEnd(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	// 内存 SQLite 必须限制单连接，确保批处理并发读写看到同一内存库。
	sqlDB.SetMaxOpenConns(1)
	defer func() { _ = sqlDB.Close() }()

	ddls := []string{
		`CREATE TABLE role (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			code TEXT NOT NULL,
			active_code TEXT NULL,
			name TEXT NOT NULL,
			description TEXT NULL,
			is_builtin INTEGER NOT NULL DEFAULT 1,
			deleted_at TEXT NULL
		)`,
		`CREATE TABLE admin_user (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			username TEXT NOT NULL,
			display_name TEXT NULL,
			password_hash TEXT NOT NULL,
			role_id INTEGER NOT NULL,
			status TEXT NOT NULL DEFAULT 'active',
			mfa_enabled INTEGER NOT NULL DEFAULT 0,
			auth_version INTEGER NOT NULL DEFAULT 1,
			deleted_at TEXT NULL
		)`,
		`CREATE TABLE role_assignments (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL,
			role TEXT NOT NULL,
			scopeable_type TEXT NULL,
			scopeable_id INTEGER NULL
		)`,
		`CREATE TABLE admin_data_scope (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			admin_user_id INTEGER NOT NULL,
			scope_type TEXT NOT NULL,
			scope_id INTEGER NOT NULL,
			created_by INTEGER NOT NULL DEFAULT 1,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE audit_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			actor_id INTEGER NOT NULL,
			actor_name TEXT NOT NULL,
			module TEXT NOT NULL,
			action TEXT NOT NULL,
			target_type TEXT NOT NULL,
			target_id TEXT NOT NULL,
			request_id TEXT NULL,
			before_json TEXT NULL,
			after_json TEXT NULL,
			client_ip TEXT NOT NULL
		)`,
		`CREATE TABLE station (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL,
			deleted_at DATETIME NULL
		)`,
		`CREATE TABLE device_meta (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			device_id TEXT NOT NULL,
			live_device_id TEXT GENERATED ALWAYS AS (CASE WHEN deleted_at IS NULL THEN device_id ELSE NULL END) STORED,
			station_id INTEGER NULL,
			vendor_id INTEGER NULL,
			model TEXT NULL,
			serial_no TEXT NULL,
			warranty_until DATETIME NULL,
			tags_json TEXT NULL,
			status TEXT NOT NULL DEFAULT 'enabled',
			charge_mode TEXT NOT NULL DEFAULT 'server_realtime_power',
			protocol_adapter TEXT NOT NULL DEFAULT 'dc589',
			created_at DATETIME NULL,
			updated_at DATETIME NULL,
			deleted_at DATETIME NULL
		)`,
		`CREATE TABLE device_config_template (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL,
			live_name TEXT GENERATED ALWAYS AS (CASE WHEN deleted_at IS NULL THEN name ELSE NULL END) STORED,
			protocol_adapter TEXT NOT NULL DEFAULT 'dc589',
			description TEXT NULL,
			config_json TEXT NOT NULL,
			created_by INTEGER NOT NULL,
			updated_by INTEGER NOT NULL,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL,
			deleted_at DATETIME NULL
		)`,
		`CREATE UNIQUE INDEX uk_live_template_name ON device_config_template(live_name)`,
		`CREATE TABLE device_config_state (
			device_id TEXT PRIMARY KEY,
			protocol_adapter TEXT NOT NULL DEFAULT 'dc589',
			desired_version INTEGER NOT NULL DEFAULT 0,
			desired_config_json TEXT NULL,
			source_template_id INTEGER NULL,
			source_template_name TEXT NULL,
			reported_local_json TEXT NULL,
			reported_remove_power_deciwatts INTEGER NULL,
			reported_at DATETIME NULL,
			sync_status TEXT NOT NULL DEFAULT 'unconfigured',
			local_sync_status TEXT NOT NULL DEFAULT 'unconfigured',
			remove_power_sync_status TEXT NOT NULL DEFAULT 'unconfigured',
			heartbeat_sync_status TEXT NOT NULL DEFAULT 'unconfigured',
			synced_version INTEGER NOT NULL DEFAULT 0,
			last_error_code INTEGER NULL,
			last_error_msg TEXT NULL,
			last_synced_at DATETIME NULL,
			updated_by INTEGER NULL,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL
		)`,
		`CREATE TABLE device_port (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			device_id TEXT NOT NULL,
			port_no INTEGER NOT NULL,
			status TEXT NOT NULL DEFAULT 'idle',
			current_order_id TEXT NULL,
			deleted_at DATETIME NULL
		)`,
		`CREATE TABLE active_port_charge (
			port_id INTEGER PRIMARY KEY,
			device_id TEXT NOT NULL,
			port_no INTEGER NOT NULL
		)`,
		`CREATE TABLE charge_command (
			command_id TEXT PRIMARY KEY,
			device_id TEXT NOT NULL,
			status TEXT NOT NULL
		)`,
		`INSERT INTO role (id, code, active_code, name, is_builtin) VALUES
			(1, 'customer_admin', 'customer_admin', '主管理员', 1),
			(2, 'customer_ops', 'customer_ops', '运营', 1),
			(3, 'customer_cs', 'customer_cs', '客服', 1),
			(4, 'customer_finance', 'customer_finance', '财务', 1)`,
		`INSERT INTO admin_user (id, username, display_name, password_hash, role_id, status, auth_version) VALUES
			(7, 'admin', '主管理员', 'h', 1, 'active', 1),
			(9, 'ops_s1', '站点1运营', 'h', 2, 'active', 1),
			(3, 'cs_user', '客服只读', 'h', 3, 'active', 1)`,
		`INSERT INTO role_assignments (user_id, role) VALUES
			(7, 'customer_admin'),
			(9, 'customer_ops'),
			(3, 'customer_cs')`,
		`INSERT INTO admin_data_scope (admin_user_id, scope_type, scope_id) VALUES (9, 'station', 1)`,
		`INSERT INTO station (id, name) VALUES (1, '测试站点1'), (2, '测试站点2')`,
		`INSERT INTO device_meta (id, device_id, station_id, vendor_id, status, protocol_adapter, created_at, updated_at) VALUES
			(101, 'DEV-S1-1', 1, 1, 'enabled', 'dc589', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP),
			(102, 'DEV-S2-1', 2, 1, 'enabled', 'dc589', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
	}
	for _, ddl := range ddls {
		if _, err := sqlDB.Exec(ddl); err != nil {
			t.Fatalf("初始化测试表失败 (%s): %v", ddl, err)
		}
	}

	var (
		gwMu          sync.Mutex
		syncStatus          = http.StatusOK
		syncCode      int64 = 5003
		syncErrMsg          = "网关同步暂时不可用"
		remoteStatus        = http.StatusOK
		remoteCode    int64
		remoteErrMsg  = ""
		remoteCalls   int
		syncCalls     int
		onlineDevices = map[string]bool{"DEV-S1-1": true, "DEV-S2-1": true}
	)
	fakeGateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gwMu.Lock()
		curSyncStatus := syncStatus
		curSyncCode := syncCode
		curSyncErrMsg := syncErrMsg
		curRemoteStatus := remoteStatus
		curRemoteCode := remoteCode
		curRemoteErrMsg := remoteErrMsg
		gwMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/internal/device-summaries":
			ids := r.URL.Query()["device_id"]
			items := make([]device.Summary, 0, len(ids))
			gwMu.Lock()
			for _, id := range ids {
				items = append(items, device.Summary{
					DeviceID: id,
					Online:   onlineDevices[id],
				})
			}
			gwMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"items": items},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/config/sync"):
			gwMu.Lock()
			syncCalls++
			gwMu.Unlock()
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			devID := ""
			if len(parts) >= 5 {
				devID = parts[4]
			}
			if curSyncStatus != http.StatusOK {
				w.WriteHeader(curSyncStatus)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code":    curSyncCode,
					"message": curSyncErrMsg,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"device_id":                devID,
					"online":                   true,
					"desired_version":          1,
					"sync_status":              "synced",
					"local_sync_status":        "synced",
					"remove_power_sync_status": "synced",
					"heartbeat_sync_status":    "synced",
					"synced_version":           1,
				},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/config/read"):
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			devID := parts[4]
			spec := device.DefaultDeviceConfigSpec()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"device_id":                  devID,
					"local":                      spec.Local,
					"remove_power_deciwatts":     spec.RemovePowerDeciWatts,
					"idle_heartbeat_seconds":     spec.IdleHeartbeatSeconds,
					"charging_heartbeat_seconds": spec.ChargingHeartbeatSeconds,
					"reported_at":                "2026-12-12T08:00:00Z",
				},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/remote-control"):
			gwMu.Lock()
			remoteCalls++
			gwMu.Unlock()
			if curRemoteStatus != http.StatusOK {
				w.WriteHeader(curRemoteStatus)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code":    curRemoteCode,
					"message": curRemoteErrMsg,
				})
				return
			}
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			devID := parts[4]
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"device_id": devID,
					"action":    0,
					"accepted":  true,
					"message":   "已接受远程复位指令",
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeGateway.Close()

	gwClient, err := serviceclient.New(fakeGateway.URL, "test-token")
	if err != nil {
		t.Fatal(err)
	}
	jwtSvc, err := token.New("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(Dependencies{
		DB:      sqlDB,
		Gateway: gwClient,
		JWT:     jwtSvc,
	})
	if err != nil {
		t.Fatal(err)
	}
	laraDB, err := mysql.WrapLaravelDB(sqlDB, db.SQLite)
	if err != nil {
		t.Fatal(err)
	}

	app, err := laravel.New(laravel.Options{
		Env:      testEnv(),
		DB:       laraDB,
		Packages: []laravel.Package{grant.New(grant.Config{Roles: rbac.All()})},
		Errors:   httpx.LaravelErrorHandler(),
		Routes: laravel.Routes{
			Bare: func(route *routing.Router, _ *config.Config) {
				injectActor := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
					rawID := strings.TrimSpace(r.Header.Get("X-Test-Actor-ID"))
					actorID, err := strconv.ParseUint(rawID, 10, 64)
					if err != nil || actorID == 0 {
						actorID = 7
					}
					prof, err := identity.LoadAdminProfile(r.Context(), sqlDB, actorID)
					if err != nil {
						return respondAuthFailure(r, err)
					}
					ctx := context.WithValue(r.Context(), adminAuthContextKey{}, adminAuthEntity{
						profile: prof,
						sid:     "sid-devcfg-test",
					})
					return next(r.WithContext(ctx))
				})
				perm := func(p rbac.Permission) web.Middleware {
					return RequirePerm{Service: svc, Perm: p}
				}
				admin := route.Prefix("/_test/admin").Middleware(injectActor)
				admin.Get("/devices/{id}/config", svc.handleDeviceConfigGet).Middleware(perm(rbac.PermDeviceRead))
				admin.Put("/devices/{id}/config", svc.handleDeviceConfigSave).Middleware(perm(rbac.PermDeviceOperate))
				admin.Post("/devices/{id}/config/read", svc.handleDeviceConfigReadLive).Middleware(perm(rbac.PermDeviceRead))
				admin.Post("/devices/{id}/config/retry", svc.handleDeviceConfigRetry).Middleware(perm(rbac.PermDeviceOperate))
				admin.Post("/devices/{id}/remote-control", svc.handleDeviceRemoteControl).Middleware(perm(rbac.PermDeviceOperate))
				admin.Post("/devices/batch-config", svc.handleDeviceBatchConfig).Middleware(perm(rbac.PermDeviceOperate))
				admin.Get("/device-param-templates", svc.handleDeviceParamTemplatesList).Middleware(perm(rbac.PermDeviceRead))
				admin.Post("/device-param-templates", svc.handleDeviceParamTemplateCreate).Middleware(perm(rbac.PermDeviceOperate))
				admin.Get("/device-param-templates/{id}", svc.handleDeviceParamTemplateDetail).Middleware(perm(rbac.PermDeviceRead))
				admin.Put("/device-param-templates/{id}", svc.handleDeviceParamTemplateUpdate).Middleware(perm(rbac.PermDeviceOperate))
				admin.Delete("/device-param-templates/{id}", svc.handleDeviceParamTemplateDelete).Middleware(perm(rbac.PermDeviceOperate))
			},
		},
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Global.Append(
				httpx.LaravelRequestIDMiddleware{},
				httpx.LaravelMethodNotAllowedMiddleware{},
			)
		},
	})
	if err != nil {
		t.Fatalf("创建测试 Laravel App 失败: %v", err)
	}
	defer func() { _ = app.Close() }()

	doReq := func(actorID uint64, method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(method, "/_test/admin"+path, &buf)
		req.Header.Set("X-Test-Actor-ID", strconv.FormatUint(actorID, 10))
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		return rec
	}

	spec := device.DefaultDeviceConfigSpec()
	spec.Local.Password = 54321
	spec.Local.Volume = 4

	// 1. RBAC 权限与跨站 DataScope 隔离（customer_cs 无 device.read/device.operate）。
	if rec := doReq(3, http.MethodGet, "/devices/DEV-S1-1/config", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("客服无 device.read 读取 DEV-S1-1 应返回 403，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doReq(3, http.MethodPut, "/devices/DEV-S1-1/config", map[string]any{
		"expected_version": 0,
		"config":           spec,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("客服无 device.operate 写入配置应返回 403，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doReq(7, http.MethodGet, "/devices/DEV-S2-1/config", nil); rec.Code != http.StatusOK {
		t.Fatalf("全站主管理员读取 DEV-S2-1 应返回 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doReq(9, http.MethodGet, "/devices/DEV-S1-1/config", nil); rec.Code != http.StatusOK {
		t.Fatalf("站点1运营读取 DEV-S1-1 应返回 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/devices/DEV-S2-1/config", nil},
		{http.MethodPut, "/devices/DEV-S2-1/config", map[string]any{"expected_version": 0, "config": spec}},
		{http.MethodPost, "/devices/DEV-S2-1/config/retry", nil},
		{http.MethodPost, "/devices/DEV-S2-1/remote-control", map[string]any{"action": "reset"}},
	} {
		rec := doReq(9, tc.method, tc.path, tc.body)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("站点1运营越权访问 %s %s 期望 404，实际 %d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// 2. 创建模板、携带 source_template_id 保存、密码脱敏审计与乐观锁 409。
	recTpl := doReq(9, http.MethodPost, "/device-param-templates", map[string]any{
		"name":        "站点1测试模板",
		"description": "自动化测试模板",
		"config":      spec,
	})
	if recTpl.Code != http.StatusOK {
		t.Fatalf("创建模板失败: %d body=%s", recTpl.Code, recTpl.Body.String())
	}
	if !strings.Contains(recTpl.Body.String(), `"tier_ratio_percent":[100,100,100,100,100]`) {
		t.Fatalf("创建模板响应 tier_ratio_percent 必须为数字数组，实际 %s", recTpl.Body.String())
	}
	var tplEnv struct {
		Code int64                       `json:"code"`
		Data device.ConfigTemplateEntity `json:"data"`
	}
	if err := json.Unmarshal(recTpl.Body.Bytes(), &tplEnv); err != nil || tplEnv.Data.ID == 0 {
		t.Fatalf("解析创建模板响应失败: err=%v body=%s", err, recTpl.Body.String())
	}
	tplID := tplEnv.Data.ID

	var tplAuditAfter string
	if err := sqlDB.QueryRow(`SELECT after_json FROM audit_log WHERE action = 'device.param_template.create' ORDER BY id DESC LIMIT 1`).Scan(&tplAuditAfter); err != nil {
		t.Fatalf("查询模板创建审计记录失败: %v", err)
	}
	if strings.Contains(tplAuditAfter, "54321") || !strings.Contains(tplAuditAfter, `"******"`) {
		t.Fatalf("模板审计快照未对分体板密码脱敏: %s", tplAuditAfter)
	}

	recSave := doReq(9, http.MethodPut, "/devices/DEV-S1-1/config", map[string]any{
		"expected_version":   0,
		"source_template_id": tplID,
		"config":             spec,
	})
	if recSave.Code != http.StatusOK {
		t.Fatalf("保存 DEV-S1-1 配置失败: %d body=%s", recSave.Code, recSave.Body.String())
	}
	if !strings.Contains(recSave.Body.String(), `"tier_ratio_percent":[100,100,100,100,100]`) {
		t.Fatalf("保存配置响应 tier_ratio_percent 必须为数字数组，实际 %s", recSave.Body.String())
	}
	var saveEnv struct {
		Code int64                    `json:"code"`
		Data device.DeviceConfigReply `json:"data"`
	}
	if err := json.Unmarshal(recSave.Body.Bytes(), &saveEnv); err != nil {
		t.Fatalf("解析保存配置响应失败: %v", err)
	}
	if saveEnv.Data.DesiredVersion != 1 || saveEnv.Data.SourceTemplateID == nil || *saveEnv.Data.SourceTemplateID != tplID ||
		saveEnv.Data.SourceTemplateName == nil || *saveEnv.Data.SourceTemplateName != "站点1测试模板" {
		t.Fatalf("保存响应未正确记录模板来源与版本号: %+v", saveEnv.Data)
	}

	var saveAuditAfter string
	if err := sqlDB.QueryRow(`SELECT after_json FROM audit_log WHERE action = 'device.config.update' ORDER BY id DESC LIMIT 1`).Scan(&saveAuditAfter); err != nil {
		t.Fatalf("查询设备配置审计记录失败: %v", err)
	}
	if strings.Contains(saveAuditAfter, "54321") || !strings.Contains(saveAuditAfter, `"******"`) {
		t.Fatalf("设备配置审计快照未对分体板密码脱敏: %s", saveAuditAfter)
	}

	recConflict := doReq(9, http.MethodPut, "/devices/DEV-S1-1/config", map[string]any{
		"expected_version": 0,
		"config":           spec,
	})
	if recConflict.Code != http.StatusConflict {
		t.Fatalf("使用过期版本保存期望 409，实际 %d body=%s", recConflict.Code, recConflict.Body.String())
	}
	if envConflict := decodeEnvelope(t, recConflict); envConflict.Code != 2009 {
		t.Fatalf("乐观锁冲突业务码期望 2009，实际 %+v", envConflict)
	}

	// 3. 历史 acked 不阻塞 0xA2 且写入审计日志；实机 charging 状态必须拦截 409 并跳过 Gateway。
	if _, err := sqlDB.Exec(`INSERT INTO charge_command (command_id, device_id, status) VALUES ('cmd-hist-1', 'DEV-S1-1', 'acked')`); err != nil {
		t.Fatal(err)
	}
	recRCAllowed := doReq(9, http.MethodPost, "/devices/DEV-S1-1/remote-control", map[string]any{
		"action": "reset",
	})
	if recRCAllowed.Code != http.StatusOK {
		t.Fatalf("存在历史 acked 指令时 0xA2 复位应放行返回 200，实际 %d body=%s", recRCAllowed.Code, recRCAllowed.Body.String())
	}
	var rcAuditCount int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = 'device.remote_control'`).Scan(&rcAuditCount); err != nil || rcAuditCount != 1 {
		t.Fatalf("远程控制成功后应写入 1 条审计记录，实际 count=%d err=%v", rcAuditCount, err)
	}

	if _, err := sqlDB.Exec(`INSERT INTO device_port (device_id, port_no, status) VALUES ('DEV-S1-1', 1, 'charging')`); err != nil {
		t.Fatal(err)
	}
	gwMu.Lock()
	callsBeforeBlock := remoteCalls
	gwMu.Unlock()
	recRCBlocked := doReq(9, http.MethodPost, "/devices/DEV-S1-1/remote-control", map[string]any{
		"action": "reset",
	})
	if recRCBlocked.Code != http.StatusConflict {
		t.Fatalf("存在 charging 端口时 0xA2 应返回 409，实际 %d body=%s", recRCBlocked.Code, recRCBlocked.Body.String())
	}
	if envBlocked := decodeEnvelope(t, recRCBlocked); envBlocked.Code != 2009 {
		t.Fatalf("在充拦截业务码期望 2009，实际 %+v", envBlocked)
	}
	gwMu.Lock()
	callsAfterBlock := remoteCalls
	gwMu.Unlock()
	if callsAfterBlock != callsBeforeBlock {
		t.Fatalf("Central 在充拦截后不应再请求 Gateway，calls before=%d after=%d", callsBeforeBlock, callsAfterBlock)
	}
	var blockedAuditAfter string
	if err := sqlDB.QueryRow(`SELECT after_json FROM audit_log WHERE action = 'device.remote_control' ORDER BY id DESC LIMIT 1`).Scan(&blockedAuditAfter); err != nil {
		t.Fatalf("查询在充拦截审计记录失败: %v", err)
	}
	if !strings.Contains(blockedAuditAfter, `"accepted":false`) || !strings.Contains(blockedAuditAfter, `"reason"`) {
		t.Fatalf("在充拦截远程控制必须记录 accepted=false 及原因: %s", blockedAuditAfter)
	}

	// 清空在充端口后，模拟 Gateway 返回 409 拒绝远程控制，也应记录 accepted=false 审计日志。
	if _, err := sqlDB.Exec(`DELETE FROM device_port WHERE device_id = 'DEV-S1-1'`); err != nil {
		t.Fatal(err)
	}
	gwMu.Lock()
	remoteStatus = http.StatusConflict
	remoteCode = 2002
	remoteErrMsg = "设备存在正在充电的端口，禁止执行远程复位或升级"
	gwMu.Unlock()
	recRCGwRejected := doReq(9, http.MethodPost, "/devices/DEV-S1-1/remote-control", map[string]any{
		"action": "reset",
	})
	if recRCGwRejected.Code != http.StatusConflict {
		t.Fatalf("Gateway 拒绝远程控制期望透传 409，实际 %d body=%s", recRCGwRejected.Code, recRCGwRejected.Body.String())
	}
	var gwRejectedAuditAfter string
	if err := sqlDB.QueryRow(`SELECT after_json FROM audit_log WHERE action = 'device.remote_control' ORDER BY id DESC LIMIT 1`).Scan(&gwRejectedAuditAfter); err != nil {
		t.Fatalf("查询 Gateway 拒绝远程控制审计失败: %v", err)
	}
	if !strings.Contains(gwRejectedAuditAfter, `"accepted":false`) || !strings.Contains(gwRejectedAuditAfter, "设备存在正在充电的端口") {
		t.Fatalf("Gateway 拒绝远程控制必须记录 accepted=false 及原因: %s", gwRejectedAuditAfter)
	}
	gwMu.Lock()
	remoteStatus = http.StatusOK
	remoteCode = 0
	remoteErrMsg = ""
	gwMu.Unlock()

	// 4. 手动重试下发：Gateway 404/500/503 错误需精确映射并透传，不可全收成 503。
	gwMu.Lock()
	syncStatus = http.StatusNotFound
	syncCode = 1004
	syncErrMsg = "设备尚未保存期望参数配置"
	gwMu.Unlock()
	recRetryNotFound := doReq(9, http.MethodPost, "/devices/DEV-S1-1/config/retry", nil)
	if recRetryNotFound.Code != http.StatusNotFound {
		t.Fatalf("Gateway 404 时重试接口应透传 404，实际 %d body=%s", recRetryNotFound.Code, recRetryNotFound.Body.String())
	}
	if env404 := decodeEnvelope(t, recRetryNotFound); env404.Code != 1004 {
		t.Fatalf("Gateway 404 业务码期望 1004，实际 %+v", env404)
	}

	gwMu.Lock()
	syncStatus = http.StatusInternalServerError
	syncCode = 5001
	syncErrMsg = ""
	gwMu.Unlock()
	recRetryInternal := doReq(9, http.MethodPost, "/devices/DEV-S1-1/config/retry", nil)
	if recRetryInternal.Code != http.StatusBadGateway {
		t.Fatalf("Gateway 500 时重试接口应映射 502，实际 %d body=%s", recRetryInternal.Code, recRetryInternal.Body.String())
	}

	gwMu.Lock()
	syncStatus = http.StatusServiceUnavailable
	syncCode = 5003
	syncErrMsg = "网关同步暂时不可用"
	gwMu.Unlock()
	recRetryErr := doReq(9, http.MethodPost, "/devices/DEV-S1-1/config/retry", nil)
	if recRetryErr.Code != http.StatusServiceUnavailable {
		t.Fatalf("Gateway 503 时重试接口应透传 503，实际 %d body=%s", recRetryErr.Code, recRetryErr.Body.String())
	}

	// 4b. Gateway 返回 500 无可读文案时，批量下发应给出友好中文异常提示而非内部 HTTP 状态拼接。
	gwMu.Lock()
	syncStatus = http.StatusInternalServerError
	syncCode = 5001
	syncErrMsg = ""
	gwMu.Unlock()
	recBatchErr := doReq(9, http.MethodPost, "/devices/batch-config", map[string]any{
		"station_id":  1,
		"template_id": tplID,
	})
	if recBatchErr.Code != http.StatusOK {
		t.Fatalf("批量单机同步异常仍应返回 200 逐台结果，实际 %d body=%s", recBatchErr.Code, recBatchErr.Body.String())
	}
	var batchErrEnv struct {
		Code int64                        `json:"code"`
		Data device.BatchApplyConfigReply `json:"data"`
	}
	if err := json.Unmarshal(recBatchErr.Body.Bytes(), &batchErrEnv); err != nil {
		t.Fatalf("解析批量异常响应失败: %v", err)
	}
	if len(batchErrEnv.Data.Items) != 1 || batchErrEnv.Data.Items[0].SyncStatus != "pending" ||
		batchErrEnv.Data.Items[0].ErrorMsg == nil || strings.Contains(*batchErrEnv.Data.Items[0].ErrorMsg, "HTTP 500") {
		t.Fatalf("批量同步无文案错误应归一化为友好中文: %+v", batchErrEnv.Data.Items)
	}

	// 5. 恢复 Gateway 200 后按站点批量下发模板快照，验证汇总与审计落库。
	gwMu.Lock()
	syncStatus = http.StatusOK
	syncCallsBeforeBatch := syncCalls
	gwMu.Unlock()
	recBatch := doReq(9, http.MethodPost, "/devices/batch-config", map[string]any{
		"station_id":  1,
		"template_id": tplID,
	})
	if recBatch.Code != http.StatusOK {
		t.Fatalf("批量下发失败: %d body=%s", recBatch.Code, recBatch.Body.String())
	}
	var batchEnv struct {
		Code int64                        `json:"code"`
		Data device.BatchApplyConfigReply `json:"data"`
	}
	if err := json.Unmarshal(recBatch.Body.Bytes(), &batchEnv); err != nil {
		t.Fatalf("解析批量下发响应失败: %v", err)
	}
	if batchEnv.Data.Total != 1 || batchEnv.Data.SyncedCount != 1 {
		t.Fatalf("站点1 批量下发汇总异常: %+v", batchEnv.Data)
	}
	gwMu.Lock()
	syncAfterBatch := syncCalls
	gwMu.Unlock()
	if syncAfterBatch <= syncCallsBeforeBatch {
		t.Fatalf("批量下发应对在线设备调用 Gateway /config/sync")
	}
	var batchAuditAfter string
	if err := sqlDB.QueryRow(`SELECT after_json FROM audit_log WHERE action = 'device.config.batch_apply' ORDER BY id DESC LIMIT 1`).Scan(&batchAuditAfter); err != nil {
		t.Fatalf("查询批量下发审计记录失败: %v", err)
	}
	if strings.Contains(batchAuditAfter, "54321") || !strings.Contains(batchAuditAfter, `"******"`) {
		t.Fatalf("批量下发审计快照未对分体板密码脱敏: %s", batchAuditAfter)
	}
}

func ptrStr(s string) *string { return &s }

func parseRemoteCmdMust(t *testing.T, r device.DeviceRemoteControlRequest) dc589.RemoteControlCommand {
	t.Helper()
	cmd, _, bad := r.ParseCommand()
	if bad != "" {
		t.Fatalf("ParseCommand 失败: %s", bad)
	}
	return cmd
}
