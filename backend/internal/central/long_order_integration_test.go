package central

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"wattharbor/internal/platform/mysql"
)

type longOrderEvidenceReply struct {
	Evidence []struct {
		LatestOnly bool `json:"latest_only"`
		Complete   bool `json:"complete"`
		Samples    []struct {
			ReceivedAt    string `json:"ReceivedAt"`
			ChargingPorts []struct {
				Port           int    `json:"Port"`
				ChargedSeconds uint32 `json:"ChargedSeconds"`
				ChargedMWh     uint32 `json:"ChargedMWh"`
			} `json:"ChargingPorts"`
		} `json:"samples"`
	} `json:"evidence"`
}

// TestLongOrderIntegration 在隔离真库与 Redis 环境下启动真实 Gateway/Central 进程，
// 验证 15.6 万秒长订单的预算封顶停机、延迟结束回执、费用入账与多端口实时证据分页截断。
func TestLongOrderIntegration(t *testing.T) {
	mysqlURL := os.Getenv("TEST_MYSQL_URL")
	redisURL := os.Getenv("TEST_REDIS_URL")
	if mysqlURL == "" || redisURL == "" {
		t.Skip("缺少 TEST_MYSQL_URL 或 TEST_REDIS_URL，跳过真库长订单集成测试")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	backendDir := filepath.Clean(filepath.Join("..", ".."))
	binDir := t.TempDir()
	gatewayBin := filepath.Join(binDir, "gateway")
	centralBin := filepath.Join(binDir, "central")

	buildBinary(ctx, t, backendDir, "./cmd/gateway", gatewayBin)
	buildBinary(ctx, t, backendDir, "./cmd/central", centralBin)

	addrs := reserveLoopbackAddrs(ctx, t, 3)
	gatewayAddr, centralAddr, publicAddr := addrs[0], addrs[1], addrs[2]
	scanUnix := time.Now().Unix() - 60
	const serviceToken = "private-loopback-test"

	baseEnv := append(os.Environ(),
		"SERVICE_TOKEN="+serviceToken,
		"DATABASE_URL="+mysqlURL,
		"REDIS_CACHE_URL="+redisURL,
		"REDIS_STREAM_URL="+redisURL,
		"APP_HTTP_ADDR="+publicAddr,
		"CENTRAL_INTERNAL_ADDR="+centralAddr,
		"GATEWAY_INTERNAL_ADDR="+gatewayAddr,
		"DC589_ADDR=127.0.0.1:0",
		"CENTRAL_INTERNAL_URL=http://"+centralAddr,
		"GATEWAY_REMOTE_URL=http://"+gatewayAddr,
		"LOGIN_MODE=development",
		"PAYMENT_MODE=simulation",
		"JWT_SECRET=fixture-session-secret-at-least-32-bytes",
	)

	gwCmd := exec.CommandContext(ctx, gatewayBin)
	gwCmd.Env = baseEnv
	gwCmd.Stdout = os.Stdout
	gwCmd.Stderr = os.Stderr
	if err := gwCmd.Start(); err != nil {
		t.Fatalf("启动 gateway 失败: %v", err)
	}
	t.Cleanup(func() { stopProcess(gwCmd) })

	centralCmd := exec.CommandContext(ctx, centralBin, "serve")
	centralCmd.Env = append(baseEnv, "TEST_LONG_ORDER_SCAN_UNIX="+strconv.FormatInt(scanUnix, 10))
	centralCmd.Stdout = os.Stdout
	centralCmd.Stderr = os.Stderr
	if err := centralCmd.Start(); err != nil {
		t.Fatalf("启动 central 失败: %v", err)
	}
	t.Cleanup(func() { stopProcess(centralCmd) })

	httpClient := &http.Client{Timeout: 30 * time.Second}
	waitReady(ctx, t, httpClient, "http://"+gatewayAddr+"/health/ready")
	waitReady(ctx, t, httpClient, "http://"+publicAddr+"/health/ready")

	// 通过 MultiStatements 单条物理连接装载夹具，确保 @scan_unix 等会话变量同一连接可见。
	db, err := mysql.ConnectForMigration(ctx, mysqlURL, "")
	if err != nil {
		t.Fatalf("连接测试 MySQL 失败: %v", err)
	}
	defer func() { _ = db.Close() }()

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("获取测试数据库连接失败: %v", err)
	}
	defer func() { _ = conn.Close() }()

	fixtureSQL, err := os.ReadFile(filepath.Join("testdata", "long_order.sql"))
	if err != nil {
		t.Fatalf("读取 long_order.sql 失败: %v", err)
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("SET @scan_unix = %d;\n%s", scanUnix, fixtureSQL)); err != nil {
		t.Fatalf("装载长订单夹具失败: %v", err)
	}

	var latestUnix int64
	if err := conn.QueryRowContext(
		ctx,
		"SELECT TIMESTAMPDIFF(SECOND, '1970-01-01 00:00:00', MAX(received_at)) FROM wattharbor.device_event WHERE device_id = 'long-order-fixture'",
	).Scan(&latestUnix); err != nil {
		t.Fatalf("查询最新心跳失败: %v", err)
	}
	if latestUnix != scanUnix-4 {
		t.Fatalf("期望最新心跳=%d，实际=%d", scanUnix-4, latestUnix)
	}
	if time.Now().Unix()-latestUnix <= 30 {
		t.Fatalf("最新心跳未领先 30 秒以上: latest=%d", latestUnix)
	}

	postInternalJSON(ctx, t, httpClient, "http://"+centralAddr+"/api/v1/internal/charge-orders/auto-stop", map[string]any{}, serviceToken, nil)

	var cutoffSummary string
	if err := conn.QueryRowContext(
		ctx,
		`SELECT CONCAT_WS(',', b.reason, b.electric_cents, b.service_cents, TIMESTAMPDIFF(SECOND, c.started_at, b.cutoff_at))
		 FROM wattharbor.charge_billing_cutoff b
		 JOIN wattharbor.charge_order c ON c.id = b.charge_order_id
		 WHERE c.id = 91751001`,
	).Scan(&cutoffSummary); err != nil {
		t.Fatalf("查询计费截止记录失败: %v", err)
	}
	if cutoffSummary != "budget_exhausted,5000,0,156060" {
		t.Fatalf("计费截止汇总不匹配: got=%q", cutoffSummary)
	}

	var stopCount int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM wattharbor.charge_stop_command WHERE charge_order_id = 91751001").Scan(&stopCount); err != nil {
		t.Fatalf("查询停机指令失败: %v", err)
	}
	if stopCount != 1 {
		t.Fatalf("期望 1 条停机指令，实际 %d", stopCount)
	}

	// 设备在截止点后三秒才结束，校验只补写入结束事件而不污染既定费用与状态。
	if _, err := conn.ExecContext(ctx, `INSERT INTO wattharbor.device_event (event_key, protocol_name, device_id, event_type, port_no, received_at, event_json)
		SELECT SHA2('long-order-end', 256), 'dc589', device_id, 'charge_end', 1, started_at + INTERVAL 156063 SECOND,
			JSON_OBJECT('Type', 'charge_end', 'DeviceID', device_id, 'Port', 1, 'OrderNumber', CAST(id AS CHAR), 'ConsumerType', 2,
				'StartedAt', DATE_FORMAT(started_at, '%Y-%m-%dT%H:%i:%sZ'), 'EnergyMilliKWh', 10405, 'ChargedSeconds', 156063,
				'EndedAt', DATE_FORMAT(started_at + INTERVAL 156063 SECOND, '%Y-%m-%dT%H:%i:%sZ'),
				'ReceivedAt', DATE_FORMAT(started_at + INTERVAL 156063 SECOND, '%Y-%m-%dT%H:%i:%sZ'))
		FROM wattharbor.charge_order WHERE id = 91751001`); err != nil {
		t.Fatalf("写入结束事件失败: %v", err)
	}

	waitForBill(ctx, t, conn)

	var orderSummary string
	if err := conn.QueryRowContext(
		ctx,
		`SELECT CONCAT_WS(',', c.business_status, c.total_cents, b.total_cents, b.prepaid_cents, b.refund_cents, j.status, d.delivered,
			f.result_json->>'$.total_cents', JSON_LENGTH(e.meter_json, '$.segments'), JSON_LENGTH(f.result_json, '$.source.meter.segments'))
		 FROM wattharbor.charge_order c
		 JOIN wattharbor.charge_bill b ON b.charge_order_id = c.id
		 JOIN wattharbor.charge_end_receipt e ON e.charge_order_id = c.id
		 JOIN wattharbor.charge_fee_receipt f ON f.charge_order_id = c.id
		 JOIN wattharbor.charge_billing_job j ON j.charge_order_id = c.id
		 JOIN wattharbor.fee_delivery d ON d.charge_order_id = c.id
		 WHERE c.id = 91751001`,
	).Scan(&orderSummary); err != nil {
		t.Fatalf("查询结算汇总失败: %v", err)
	}
	if orderSummary != "completed,5000,5000,5000,0,done,1,5000,10405,10404" {
		t.Fatalf("长订单结算结果不匹配: got=%q", orderSummary)
	}

	var fromTS, untilTS string
	if err := conn.QueryRowContext(
		ctx,
		"SELECT DATE_FORMAT(started_at + INTERVAL 36075 SECOND, '%Y-%m-%dT%H:%i:%sZ'), DATE_FORMAT(started_at + INTERVAL 156060 SECOND, '%Y-%m-%dT%H:%i:%sZ') FROM wattharbor.charge_order WHERE id = 91751001",
	).Scan(&fromTS, &untilTS); err != nil {
		t.Fatalf("查询采样时间窗失败: %v", err)
	}

	var evidenceReply longOrderEvidenceReply
	reqBody := map[string]any{
		"live_until": untilTS,
		"requests": []map[string]any{
			{"device_id": "long-order-fixture", "port_no": 1, "started_at": fromTS},
			{"device_id": "long-order-fixture", "port_no": 2, "started_at": fromTS},
			{"device_id": "long-order-fixture", "port_no": 3, "started_at": fromTS},
		},
	}
	respBytes := postInternalJSON(ctx, t, httpClient, "http://"+gatewayAddr+"/api/v1/internal/charging-evidence", reqBody, serviceToken, &evidenceReply)
	if respBytes >= 4<<20 {
		t.Fatalf("charging-evidence 响应超过 4 MiB 限制: %d", respBytes)
	}
	if len(evidenceReply.Evidence) != 3 {
		t.Fatalf("期望 3 个端口证据，实际 %d", len(evidenceReply.Evidence))
	}
	hasLatestOnly := false
	untilParsed, err := time.Parse(time.RFC3339, untilTS)
	if err != nil {
		t.Fatalf("解析截止时间失败: %v", err)
	}
	for idx, page := range evidenceReply.Evidence {
		if page.LatestOnly {
			hasLatestOnly = true
		}
		expectedLen := 1
		if page.Complete {
			expectedLen = 8000
		}
		if len(page.Samples) != expectedLen {
			t.Fatalf("端口 %d 采样条数=%d，期望=%d", idx+1, len(page.Samples), expectedLen)
		}
		last := page.Samples[len(page.Samples)-1]
		gotAt, err := time.Parse(time.RFC3339, last.ReceivedAt)
		if err != nil || !gotAt.Equal(untilParsed) {
			t.Fatalf("端口 %d 末条时间=%q (err=%v)，期望=%q", idx+1, last.ReceivedAt, err, untilTS)
		}
		if len(last.ChargingPorts) == 0 || last.ChargingPorts[0].Port != idx+1 ||
			last.ChargingPorts[0].ChargedSeconds != 156060 || last.ChargingPorts[0].ChargedMWh != 10404000 {
			t.Fatalf("端口 %d 末条读数异常: %+v", idx+1, last.ChargingPorts)
		}
	}
	if !hasLatestOnly {
		t.Fatal("期望至少一个端口触发 latest_only 截断")
	}
}

func buildBinary(ctx context.Context, t *testing.T, dir, pkg, out string) {
	t.Helper()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", out, pkg)
	cmd.Dir = dir
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("编译 %s 失败: %v\n%s", pkg, err, output)
	}
}

func reserveLoopbackAddrs(ctx context.Context, t *testing.T, count int) []string {
	t.Helper()
	var lc net.ListenConfig
	listeners := make([]net.Listener, 0, count)
	defer func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}()
	addrs := make([]string, 0, count)
	for range count {
		ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("分配回环端口失败: %v", err)
		}
		listeners = append(listeners, ln)
		addrs = append(addrs, ln.Addr().String())
	}
	return addrs
}

func waitReady(ctx context.Context, t *testing.T, client *http.Client, url string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err == nil {
			resp, err := client.Do(req)
			if err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					return
				}
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatalf("等待服务就绪超时: %s", url)
}

func waitForBill(ctx context.Context, t *testing.T, conn *sql.Conn) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		var count int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM wattharbor.charge_bill WHERE charge_order_id = 91751001").Scan(&count); err == nil && count == 1 {
			return
		}
		time.Sleep(400 * time.Millisecond)
	}
	t.Fatal("等待长订单费用入账及出账单超时")
}

func postInternalJSON(ctx context.Context, t *testing.T, client *http.Client, url string, payload any, token string, dst any) int {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("编码请求失败: %v", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Service-Token", token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("请求 %s 失败: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读取响应 %s 失败: %v", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s HTTP=%d: %s", url, resp.StatusCode, string(body))
	}
	var env struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("解析响应 %s 失败: %v", url, err)
	}
	if env.Code != 0 {
		t.Fatalf("%s 返回业务错误 code=%d: %s", url, env.Code, string(body))
	}
	if dst != nil && len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, dst); err != nil {
			t.Fatalf("解码响应 data 失败: %v", err)
		}
	}
	return len(body)
}

func stopProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		_, err := <-done, errors.New("killed")
		_ = err
	}
}
