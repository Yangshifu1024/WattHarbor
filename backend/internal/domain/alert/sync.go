// Package alert 实现从 Gateway 拉取已持久化设备故障报告、维护 Central `alert_event` 及自动销警恢复。
package alert

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"

	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/serviceclient"
	"wattharbor/internal/protocol/dc589"
)

const alertBatchLimit = 100

// Sync 封装设备告警拉取同步与自动恢复所需的中央库与网关客户端。
type Sync struct {
	central *sql.DB
	gateway *serviceclient.Client
}

// New 创建设备告警同步器。
func New(central *sql.DB, gateway *serviceclient.Client) *Sync {
	return &Sync{central: central, gateway: gateway}
}

type faultBatchReply struct {
	Reports []faultReport `json:"reports"`
}

type faultReport struct {
	ID         uint64    `json:"id"`
	EventKey   string    `json:"event_key"`
	DeviceID   string    `json:"device_id"`
	ReceivedAt time.Time `json:"received_at"`
	Payload    string    `json:"payload"`
}

type markProcessedReply struct {
	Marked int `json:"marked"`
}

type heartbeatReply struct {
	Found           bool       `json:"found"`
	AfterReceivedAt *time.Time `json:"after_received_at"`
	ReceivedAt      *time.Time `json:"received_at"`
	Payload         *string    `json:"payload"`
}

type portStatesReply struct {
	bytesVal []byte
	present  bool
}

func (p *portStatesReply) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return fmt.Errorf("恢复心跳端口状态编码无效: %w", err)
		}
		p.bytesVal = b
		p.present = true
		return nil
	}
	var arr []uint8
	if err := json.Unmarshal(data, &arr); err == nil {
		p.bytesVal = arr
		p.present = true
		return nil
	}
	return errors.New("端口状态格式无效")
}

type deviceAlertEvent struct {
	Protocol     string          `json:"Protocol"`
	DeviceID     string          `json:"DeviceID"`
	Type         string          `json:"Type"`
	ReceivedAt   time.Time       `json:"ReceivedAt"`
	Port         uint8           `json:"Port"`
	FaultCode    uint8           `json:"FaultCode"`
	DeviceStatus *uint8          `json:"DeviceStatus"`
	PortStates   portStatesReply `json:"PortStates"`
}

func (e *deviceAlertEvent) validate(kind, device string, at time.Time) error {
	zero := pricing.GoZeroTime()
	if e.Protocol != "dc589" ||
		e.Type != kind ||
		e.DeviceID != device ||
		at.Equal(zero) ||
		e.ReceivedAt.Equal(zero) ||
		absDuration(e.ReceivedAt.Sub(at)) >= time.Millisecond {
		return errors.New("设备告警证据身份或时间不一致")
	}
	return nil
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// Run 每秒调度设备告警同步与恢复扫描，并在 ctx 取消时优雅退出。
func (s *Sync) Run(ctx context.Context, scanners *diagnostics.Scanners) {
	if s == nil || s.central == nil || s.gateway == nil {
		return
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runFn := func() error {
				_, err := s.Batch(ctx)
				return err
			}
			var err error
			if scanners != nil {
				err = scanners.Run("device alerts", runFn)
			} else {
				err = runFn()
			}
			if err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("设备告警同步未完成", "error", err)
			}
		}
	}
}

// Batch 在 25 秒预算内执行一轮设备故障拉取、落库与心跳恢复检查，返回新建告警条数与首个错误。
func (s *Sync) Batch(ctx context.Context) (int, error) {
	if s == nil || s.central == nil || s.gateway == nil {
		return 0, errors.New("设备告警 Gateway 未配置")
	}
	scanCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	return s.sweep(scanCtx)
}

func (s *Sync) sweep(ctx context.Context) (int, error) {
	req, err := s.gateway.BuildRequest(ctx, http.MethodGet, []string{"api", "v1", "internal", "device-faults"}, nil, nil)
	if err != nil {
		return 0, err
	}
	resp, err := s.gateway.Send(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	batch, err := serviceclient.BoundedJSON[faultBatchReply](resp, http.StatusOK, 2<<20)
	if err != nil {
		return 0, err
	}
	if len(batch.Reports) > alertBatchLimit {
		return 0, errors.New("故障摘要批次数量超限")
	}
	seen := make(map[uint64]struct{}, len(batch.Reports))
	for _, r := range batch.Reports {
		if _, dup := seen[r.ID]; dup {
			return 0, errors.New("故障摘要批次存在重复事件主键")
		}
		seen[r.ID] = struct{}{}
	}

	var raised int
	var processed []uint64
	var firstErr error
	for _, r := range batch.Reports {
		created, recErr := s.record(ctx, &r)
		if recErr != nil {
			if firstErr == nil {
				firstErr = recErr
			}
			continue
		}
		if created {
			raised++
		}
		processed = append(processed, r.ID)
	}
	if len(processed) > 0 {
		if markErr := markFaultsProcessed(ctx, s.gateway, processed); markErr != nil && firstErr == nil {
			firstErr = markErr
		}
	}
	if recovErr := s.recover(ctx); recovErr != nil && firstErr == nil {
		firstErr = recovErr
	}
	return raised, firstErr
}

type alertEntity struct {
	id         uint64
	month      string
	deviceID   string
	metric     string
	eventID    *string
	status     string
	createdAt  time.Time
	resolvedAt *time.Time
}

func (s *Sync) record(ctx context.Context, report *faultReport) (bool, error) {
	if report.ID == 0 || len(report.EventKey) < 1 || len(report.EventKey) > 64 || len(report.DeviceID) < 1 || len(report.DeviceID) > 64 {
		return false, errors.New("故障报告身份无效")
	}
	var ev deviceAlertEvent
	if err := json.Unmarshal([]byte(report.Payload), &ev); err != nil {
		return false, fmt.Errorf("故障报告无法解码: %w", err)
	}
	if err := ev.validate("fault", report.DeviceID, report.ReceivedAt); err != nil {
		return false, err
	}
	if ev.FaultCode == 0 {
		return false, nil
	}
	metric, severity, note := dc589.AlertDescription(ev.Port, ev.FaultCode)

	tx, err := beginRepeatableRead(ctx, s.central)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	prev, err := latestAlert(ctx, tx, report.DeviceID, metric)
	if err != nil {
		return false, err
	}
	receivedUTC := report.ReceivedAt.UTC()
	if prev != nil {
		if prev.eventID != nil && *prev.eventID == report.EventKey {
			return false, nil
		}
		if receivedUTC.Before(prev.createdAt) {
			return false, nil
		}
		if prev.resolvedAt != nil && !receivedUTC.After(*prev.resolvedAt) {
			return false, nil
		}
		if prev.eventID == nil || *prev.eventID == "" {
			return false, errors.New("旧告警缺少故障事件键")
		}
		hb, err := fetchLatestHeartbeat(ctx, s.gateway, prev.deviceID, *prev.eventID)
		if err != nil {
			return false, err
		}
		if hb.AfterReceivedAt == nil {
			return false, errors.New("旧告警缺少接收时间证据")
		}
		if !receivedUTC.After(hb.AfterReceivedAt.UTC()) {
			return false, nil
		}
		if prev.status == "active" || prev.status == "acknowledged" {
			if _, err := tx.ExecContext(
				ctx,
				`UPDATE alert_event SET event_id = ?, value = ? WHERE id = ? AND created_month = ?`,
				report.EventKey, ev.FaultCode, prev.id, prev.month,
			); err != nil {
				return false, err
			}
			if err := tx.Commit(); err != nil {
				return false, err
			}
			return false, nil
		}
	}

	month := dbtime.CurrentMonthStartUTC(receivedUTC)
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO alert_event (device_id, metric, severity, value, status, note, event_id, created_at, created_month)
		 VALUES (?, ?, ?, ?, 'active', ?, ?, ?, ?)`,
		report.DeviceID, metric, severity, ev.FaultCode, note, report.EventKey,
		dbtime.FormatMySQLParam(receivedUTC), month,
	); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Sync) recover(ctx context.Context) error {
	rows, err := s.central.QueryContext(
		ctx,
		`SELECT id, DATE_FORMAT(created_month, '%Y-%m-%d'), device_id, metric, event_id,
		 CAST(status AS CHAR) AS status, created_at, resolved_at
		 FROM alert_event
		 WHERE rule_id IS NULL AND status IN ('active', 'acknowledged')
		 AND (metric IN ('smoke', 'high_temperature', 'device_fault') OR metric LIKE 'port_fault_%')`,
	)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	var list []alertEntity
	for rows.Next() {
		var a alertEntity
		var evID sql.NullString
		var resolved sql.NullTime
		if err := rows.Scan(&a.id, &a.month, &a.deviceID, &a.metric, &evID, &a.status, &a.createdAt, &resolved); err != nil {
			return err
		}
		a.createdAt = a.createdAt.UTC()
		if evID.Valid {
			v := evID.String
			a.eventID = &v
		}
		if resolved.Valid {
			t := resolved.Time.UTC()
			a.resolvedAt = &t
		}
		list = append(list, a)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	var firstErr error
	for _, a := range list {
		if err := s.recoverOne(ctx, &a); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *Sync) recoverOne(ctx context.Context, a *alertEntity) error {
	if a.eventID == nil || *a.eventID == "" {
		return nil
	}
	key := *a.eventID
	hb, err := fetchLatestHeartbeat(ctx, s.gateway, a.deviceID, key)
	if err != nil {
		return err
	}
	if !hb.Found {
		return nil
	}
	if hb.AfterReceivedAt == nil || hb.ReceivedAt == nil || hb.Payload == nil {
		return errors.New("恢复心跳缺少水印或内容")
	}
	after := hb.AfterReceivedAt.UTC()
	at := hb.ReceivedAt.UTC()
	if !at.After(after) {
		return errors.New("恢复心跳早于故障水印")
	}
	var ev deviceAlertEvent
	if err := json.Unmarshal([]byte(*hb.Payload), &ev); err != nil {
		return fmt.Errorf("恢复心跳无法解码: %w", err)
	}
	if err := ev.validate("heartbeat", a.deviceID, at); err != nil {
		return err
	}
	if (a.metric == "smoke" || a.metric == "high_temperature" || a.metric == "device_fault") && ev.DeviceStatus == nil {
		return errors.New("恢复心跳缺少整机状态")
	}
	if !ev.PortStates.present {
		return nil
	}
	if dc589.AlertRecovered(a.metric, ev.DeviceStatus, ev.PortStates.bytesVal) {
		_, err := s.central.ExecContext(
			ctx,
			`UPDATE alert_event SET status = 'auto_resolved', resolved_at = ?
			 WHERE id = ? AND created_month = ? AND event_id = ? AND status IN ('active', 'acknowledged')`,
			dbtime.FormatMySQLParam(at), a.id, a.month, key,
		)
		return err
	}
	return nil
}

func latestAlert(ctx context.Context, tx *sql.Tx, device, metric string) (*alertEntity, error) {
	var a alertEntity
	var evID sql.NullString
	var resolved sql.NullTime
	err := tx.QueryRowContext(
		ctx,
		`SELECT id, DATE_FORMAT(created_month, '%Y-%m-%d'), device_id, metric, event_id,
		 CAST(status AS CHAR) AS status, created_at, resolved_at
		 FROM alert_event
		 WHERE device_id = ? AND metric = ? AND rule_id IS NULL
		 ORDER BY created_at DESC, id DESC LIMIT 1 FOR UPDATE`,
		device, metric,
	).Scan(&a.id, &a.month, &a.deviceID, &a.metric, &evID, &a.status, &a.createdAt, &resolved)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a.createdAt = a.createdAt.UTC()
	if evID.Valid {
		v := evID.String
		a.eventID = &v
	}
	if resolved.Valid {
		t := resolved.Time.UTC()
		a.resolvedAt = &t
	}
	return &a, nil
}

func beginRepeatableRead(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	return tx, nil
}

func markFaultsProcessed(ctx context.Context, gw *serviceclient.Client, ids []uint64) error {
	reply, err := serviceclient.DoJSON[markProcessedReply](
		ctx, gw, http.MethodPost,
		[]string{"api", "v1", "internal", "device-faults", "mark-processed"},
		nil, map[string]any{"ids": ids},
	)
	if err != nil {
		return err
	}
	if reply.Marked > len(ids) {
		return errors.New("Gateway 返回超出范围的故障确认数")
	}
	return nil
}

func fetchLatestHeartbeat(ctx context.Context, gw *serviceclient.Client, device, key string) (*heartbeatReply, error) {
	q := url.Values{}
	q.Set("after_key", key)
	req, err := gw.BuildRequest(
		ctx, http.MethodGet,
		[]string{"api", "v1", "internal", "devices", device, "latest-heartbeat"},
		q, nil,
	)
	if err != nil {
		return nil, err
	}
	resp, err := gw.Send(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	reply, err := serviceclient.BoundedJSON[heartbeatReply](resp, http.StatusOK, 64<<10)
	if err != nil {
		return nil, err
	}
	return &reply, nil
}

// ValidateEventKey 辅助检查告警或刷卡 UUID。
func ValidateEventKey(k string) bool {
	_, err := uuid.Parse(k)
	return err == nil
}
