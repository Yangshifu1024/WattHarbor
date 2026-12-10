package internalapi

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/routing"

	"wattharbor/internal/gateway/session"
	"wattharbor/internal/platform/metrics"
	"wattharbor/internal/platform/server"
)

func init() {
	sql.Register("gwreleasefake", releaseFakeDriver{})
}

func TestReleaseRouteRollsBackWhenEndEventConfirmWriteFails(t *testing.T) {
	sqlDB, err := sql.Open("gwreleasefake", t.Name())
	if err != nil {
		t.Fatalf("打开脚本连接失败: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	collector, err := metrics.New("gateway", "0.1.0-test", nil)
	if err != nil {
		t.Fatalf("创建指标收集器失败: %v", err)
	}
	env := config.NewEnv(map[string]string{
		"APP_ENV":     "testing",
		"APP_KEY":     "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"LOG_CHANNEL": "stderr",
	})
	app, err := server.NewApp(server.AppOptions{
		Env:       env,
		Collector: collector,
		BareRoutes: func(route *routing.Router, _ *config.Config) {
			internal := route.Prefix("/api/v1/internal")
			RegisterRoutes(internal, Deps{
				DB:       sqlDB,
				Registry: session.NewRegistryWithClock(func() time.Time { return time.Unix(1_700_000_000, 0).UTC() }),
			})
		},
	})
	if err != nil {
		t.Fatalf("构建测试应用失败: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })

	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/ports/release", bytes.NewBufferString(`{"device_event_id":9,"port_id":3,"order_no":"C1"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("确认写入失败应返回 503，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	var envOut struct {
		Code    int64  `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envOut); err != nil {
		t.Fatalf("解码响应失败: %v body=%s", err, rec.Body.String())
	}
	if envOut.Code != 5008 {
		t.Fatalf("确认写入失败应返回业务码 5008，实际 %d %s", envOut.Code, envOut.Message)
	}
	conn := releaseFakeConnFor(t.Name())
	tx := conn.tx
	if tx == nil || !tx.rolledBack || tx.committed || !tx.portUpdated || tx.eventUpdated {
		t.Fatalf("确认写入失败后应回滚未提交的端口更新: %+v", tx)
	}
}

type releaseFakeDriver struct{}

func (releaseFakeDriver) Open(name string) (driver.Conn, error) {
	c := &releaseFakeConn{}
	releaseFakeConns.Store(name, c)
	return c, nil
}

var releaseFakeConns sync.Map

func releaseFakeConnFor(name string) *releaseFakeConn {
	v, ok := releaseFakeConns.Load(name)
	if !ok {
		panic("缺少脚本连接 " + name)
	}
	return v.(*releaseFakeConn)
}

type releaseFakeConn struct {
	tx *releaseFakeTx
}

func (c *releaseFakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("测试连接不使用 Prepare")
}
func (c *releaseFakeConn) Close() error { return nil }
func (c *releaseFakeConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *releaseFakeConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	c.tx = &releaseFakeTx{}
	return c.tx, nil
}
func (c *releaseFakeConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "SELECT device_id FROM device_port") {
		return scriptRows([]string{"device_id"}, [][]driver.Value{{"DEV-1"}}), nil
	}
	if c.tx != nil {
		return c.tx.QueryContext(ctx, query, args)
	}
	return nil, fmt.Errorf("未预期的连接查询: %s", query)
}
func (c *releaseFakeConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.tx != nil {
		return c.tx.ExecContext(ctx, query, args)
	}
	return nil, errors.New("连接上不应执行写入")
}

type releaseFakeTx struct {
	committed    bool
	rolledBack   bool
	portUpdated  bool
	eventUpdated bool
}

func (t *releaseFakeTx) Commit() error {
	t.committed = true
	return nil
}
func (t *releaseFakeTx) Rollback() error {
	t.rolledBack = true
	return nil
}
func (t *releaseFakeTx) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	switch {
	case strings.Contains(query, "processed_at IS NOT NULL"):
		return scriptRows([]string{"processed"}, [][]driver.Value{{false}}), nil
	case strings.Contains(query, "FROM device_port WHERE id"):
		return scriptRows([]string{"status", "current_order_id"}, [][]driver.Value{{"charging", "C1"}}), nil
	default:
		return nil, fmt.Errorf("未预期的事务查询: %s", query)
	}
}
func (t *releaseFakeTx) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	switch {
	case strings.Contains(query, "UPDATE device_port SET status"):
		t.portUpdated = true
		return scriptResult(1), nil
	case strings.Contains(query, "UPDATE device_event SET processed_at"):
		return nil, errors.New("confirm write failed")
	default:
		return nil, fmt.Errorf("未预期的事务写入: %s", query)
	}
}

type scriptRowSet struct {
	cols []string
	vals [][]driver.Value
	i    int
}

func scriptRows(cols []string, vals [][]driver.Value) *scriptRowSet {
	return &scriptRowSet{cols: cols, vals: vals}
}
func (r *scriptRowSet) Columns() []string { return r.cols }
func (r *scriptRowSet) Close() error      { return nil }
func (r *scriptRowSet) Next(dest []driver.Value) error {
	if r.i >= len(r.vals) {
		return io.EOF
	}
	copy(dest, r.vals[r.i])
	r.i++
	return nil
}

type scriptResult int64

func (r scriptResult) LastInsertId() (int64, error) { return 0, nil }
func (r scriptResult) RowsAffected() (int64, error) { return int64(r), nil }
