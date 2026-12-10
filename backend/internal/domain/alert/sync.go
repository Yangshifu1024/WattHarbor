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
	"strconv"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/serviceclient"
	"wattharbor/internal/protocol/dc589"
)

const (
	alertBatchLimit     = 100
	recoverBatchLimit   = 24
	faultBatchTimeout   = 12 * time.Second
	recoverBatchTimeout = 5 * time.Second
	recoverItemTimeout  = 700 * time.Millisecond
	offlineBatchTimeout = 7 * time.Second
	offlinePageSize     = 128
	metricDeviceOffline = "device_offline"
)

var errFaultWatermarkChanged = errors.New("前序故障已变化，等待重新读取水位")

// Sync 封装设备告警拉取同步与自动恢复所需的中央库与网关客户端。
type Sync struct {
	central *sql.DB
	gateway *serviceclient.Client

	// 进程内唯一恢复任务持有下面的游标。手工触发与定时任务重叠时继续各自的离线扫描。
	recovering     atomic.Bool
	recoverAfterID uint64
	recoverEndID   uint64

	offlineScanning atomic.Bool
	offlineAfterID  uint64
	offlineThrough  uint64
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

type offlineDeviceReply struct {
	DeviceID     string    `json:"device_id"`
	OfflineSince time.Time `json:"offline_since"`
	OfflineSecs  int64     `json:"offline_secs"`
}

type offlineStatusReply struct {
	CheckedAt       time.Time            `json:"checked_at"`
	GraceSecs       int64                `json:"grace_secs"`
	Ready           bool                 `json:"ready"`
	OfflineDevices  []offlineDeviceReply `json:"offline_devices"`
	OnlineDeviceIDs []string             `json:"online_device_ids"`
	ThroughID       *uint64              `json:"through_id"`
	NextAfterID     *uint64              `json:"next_after_id"`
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
	if e.Protocol != "dc589" ||
		e.Type != kind ||
		e.DeviceID != device ||
		at.IsZero() ||
		e.ReceivedAt.IsZero() ||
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
	if s == nil || (!mysql.HasDB(ctx) && s.central == nil) || s.gateway == nil {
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
	if s == nil || (!mysql.HasDB(ctx) && s.central == nil) || s.gateway == nil {
		return 0, errors.New("设备告警 Gateway 未配置")
	}
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, s.central)
		if err != nil {
			return 0, err
		}
	}
	scanCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	return s.sweep(scanCtx)
}

func (s *Sync) sweep(ctx context.Context) (int, error) {
	faultCtx, cancel := context.WithTimeout(ctx, faultBatchTimeout)
	raised, firstErr, ready := s.syncFaults(faultCtx)
	cancel()
	if !ready {
		return raised, firstErr
	}

	recoverCtx, cancelRecovery := context.WithTimeout(ctx, recoverBatchTimeout)
	recoverErr := s.recover(recoverCtx)
	cancelRecovery()
	if recoverErr != nil && firstErr == nil {
		firstErr = recoverErr
	}

	offlineCtx, cancelOffline := context.WithTimeout(ctx, offlineBatchTimeout)
	defer cancelOffline()
	offRaised, offErr := s.syncOfflineAlerts(offlineCtx)
	if offErr != nil && firstErr == nil {
		firstErr = offErr
	}
	return raised + offRaised, firstErr
}

// syncFaults 返回摘要是否有效。无效批次不推进恢复窗口，避免漏掉尚未同步的新故障。
func (s *Sync) syncFaults(ctx context.Context) (int, error, bool) {
	req, err := s.gateway.BuildRequest(ctx, http.MethodGet, []string{"api", "v1", "internal", "device-faults"}, nil, nil)
	if err != nil {
		return 0, err, false
	}
	resp, err := s.gateway.Send(req)
	if err != nil {
		return 0, err, false
	}
	defer func() { _ = resp.Body.Close() }()
	batch, err := serviceclient.BoundedJSON[faultBatchReply](resp, http.StatusOK, 2<<20)
	if err != nil {
		return 0, err, false
	}
	if len(batch.Reports) > alertBatchLimit {
		return 0, errors.New("故障摘要批次数量超限"), false
	}
	seen := make(map[uint64]struct{}, len(batch.Reports))
	for _, r := range batch.Reports {
		if _, dup := seen[r.ID]; dup {
			return 0, errors.New("故障摘要批次存在重复事件主键"), false
		}
		seen[r.ID] = struct{}{}
	}

	var raised int
	var processed []uint64
	var firstErr error
	for _, r := range batch.Reports {
		if ctx.Err() != nil {
			return raised, errors.Join(firstErr, ctx.Err()), true
		}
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
	return raised, firstErr, true
}

type alertEntity struct {
	ID         uint64     `db:"id"`
	DeviceID   string     `db:"device_id"`
	Metric     string     `db:"metric"`
	EventID    *string    `db:"event_id"`
	Status     string     `db:"status"`
	CreatedAt  time.Time  `db:"created_at"`
	ResolvedAt *time.Time `db:"resolved_at"`
}

func (alertEntity) TableName() string { return "alert_event" }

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
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, s.central)
		if err != nil {
			return false, err
		}
	}
	metric, severity, note := dc589.AlertDescription(ev.Port, ev.FaultCode)

	receivedUTC := report.ReceivedAt.UTC()
	before, err := latestAlert(ctx, report.DeviceID, metric, nil)
	if err != nil || skipFault(before, report.EventKey, receivedUTC) {
		return false, err
	}
	var after time.Time
	if before != nil {
		if before.EventID == nil || *before.EventID == "" {
			return false, errors.New("旧告警缺少故障事件键")
		}
		hb, err := fetchLatestHeartbeat(ctx, s.gateway, before.DeviceID, *before.EventID)
		if err != nil {
			return false, err
		}
		if hb.AfterReceivedAt == nil {
			return false, errors.New("旧告警缺少接收时间证据")
		}
		after = hb.AfterReceivedAt.UTC()
	}

	// Gateway 请求不持有告警行锁。写入前若遇并发写入则重新拉水位，避免在锁上等待后使用旧证据。
	return db.TransactionValue(ctx, func(ctx context.Context) (bool, error) {
		prev, err := latestAlert(ctx, report.DeviceID, metric, func(q *db.Query) *db.Query { return q.LockForUpdate().NoWait() })
		if db.FailureOf(err) == db.LockTimeout {
			return false, errFaultWatermarkChanged
		}
		if err != nil || skipFault(prev, report.EventKey, receivedUTC) {
			return false, err
		}
		if prev != nil {
			if before == nil || prev.ID != before.ID || prev.EventID == nil || *prev.EventID != *before.EventID {
				return false, errFaultWatermarkChanged
			}
			if !receivedUTC.After(after) {
				return false, nil
			}
			if prev.Status == "active" || prev.Status == "acknowledged" {
				if _, err := db.Table("alert_event").
					WhereEq("id", prev.ID).
					Update(ctx, db.Values{"event_id": report.EventKey, "value": ev.FaultCode}); err != nil {
					return false, err
				}
				return false, nil
			}
		} else if before != nil {
			return false, errFaultWatermarkChanged
		}

		if err := db.Table("alert_event").Insert(ctx, db.Values{
			"device_id":  report.DeviceID,
			"metric":     metric,
			"severity":   severity,
			"value":      ev.FaultCode,
			"status":     "active",
			"note":       note,
			"event_id":   report.EventKey,
			"created_at": dbtime.FormatMySQLParam(receivedUTC),
		}); err != nil {
			return false, err
		}
		return true, nil
	})
}

func skipFault(prev *alertEntity, key string, received time.Time) bool {
	return prev != nil && ((prev.EventID != nil && *prev.EventID == key) ||
		received.Before(prev.CreatedAt) || (prev.ResolvedAt != nil && !received.After(*prev.ResolvedAt)))
}

func (s *Sync) recover(ctx context.Context) error {
	if !s.recovering.CompareAndSwap(false, true) {
		return nil
	}
	defer s.recovering.Store(false)
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, s.central)
		if err != nil {
			return err
		}
	}
	if s.recoverEndID == 0 {
		end, err := db.SelectOne[uint64](ctx, "SELECT COALESCE(MAX(id),0) FROM alert_event")
		if err != nil {
			return err
		}
		s.recoverEndID = end
	}
	list, err := db.Table("alert_event").
		Select("id", "device_id", "metric", "event_id").
		WhereEq("recovery_marker", 1).
		WhereGt("id", s.recoverAfterID).
		WhereLe("id", s.recoverEndID).
		OrderBy("id").
		Limit(recoverBatchLimit).
		Get[alertEntity](ctx)
	if err != nil {
		return err
	}
	var firstErr error
	for i := range list {
		if ctx.Err() != nil {
			return errors.Join(firstErr, ctx.Err())
		}
		itemCtx, cancel := context.WithTimeout(ctx, recoverItemTimeout)
		err := s.recoverOne(itemCtx, &list[i])
		cancel()
		// 失败水印下轮循环重试；当前页仍要推进，避免慢设备挡住后续告警。
		s.recoverAfterID = list[i].ID
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if len(list) < recoverBatchLimit || s.recoverAfterID == s.recoverEndID {
		s.recoverAfterID, s.recoverEndID = 0, 0
	}
	return firstErr
}

func (s *Sync) recoverOne(ctx context.Context, a *alertEntity) error {
	if a.EventID == nil || *a.EventID == "" {
		return nil
	}
	key := *a.EventID
	hb, err := fetchLatestHeartbeat(ctx, s.gateway, a.DeviceID, key)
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
	if err := ev.validate("heartbeat", a.DeviceID, at); err != nil {
		return err
	}
	if (a.Metric == "smoke" || a.Metric == "high_temperature" || a.Metric == "device_fault") && ev.DeviceStatus == nil {
		return errors.New("恢复心跳缺少整机状态")
	}
	if !ev.PortStates.present {
		return nil
	}
	if dc589.AlertRecovered(a.Metric, ev.DeviceStatus, ev.PortStates.bytesVal) {
		_, err := db.Table("alert_event").
			WhereEq("id", a.ID).
			WhereEq("event_id", key).
			WhereIn("status", []string{"active", "acknowledged"}).
			Update(ctx, db.Values{
				"status":      "auto_resolved",
				"resolved_at": dbtime.FormatMySQLParam(at),
			})
		return err
	}
	return nil
}

func (s *Sync) syncOfflineAlerts(ctx context.Context) (int, error) {
	if !s.offlineScanning.CompareAndSwap(false, true) {
		return 0, nil
	}
	defer s.offlineScanning.Store(false)
	query := url.Values{"page_size": {strconv.Itoa(offlinePageSize)}}
	if s.offlineAfterID != 0 {
		query.Set("after_id", strconv.FormatUint(s.offlineAfterID, 10))
		query.Set("through_id", strconv.FormatUint(s.offlineThrough, 10))
	}
	req, err := s.gateway.BuildRequest(ctx, http.MethodGet, []string{"api", "v1", "internal", "device-offline-status"}, query, nil)
	if err != nil {
		return 0, err
	}
	resp, err := s.gateway.Send(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	st, err := serviceclient.BoundedJSON[offlineStatusReply](resp, http.StatusOK, 2<<20)
	if err != nil {
		return 0, err
	}
	if st.ThroughID != nil && (len(st.OfflineDevices)+len(st.OnlineDeviceIDs) > offlinePageSize || st.CheckedAt.IsZero() ||
		*st.ThroughID < s.offlineAfterID || (s.offlineThrough != 0 && *st.ThroughID != s.offlineThrough) ||
		(st.NextAfterID != nil && (*st.NextAfterID <= s.offlineAfterID || *st.NextAfterID >= *st.ThroughID))) {
		return 0, errors.New("设备离线扫描页的水位、记录数或游标无效")
	}
	if st.ThroughID == nil && st.NextAfterID != nil {
		return 0, errors.New("设备离线扫描页缺少主键上界")
	}

	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, s.central)
		if err != nil {
			return 0, err
		}
	}

	checkedAt := st.CheckedAt.UTC()
	if checkedAt.IsZero() {
		checkedAt = time.Now().UTC()
	}
	onlineSet := make(map[string]struct{}, len(st.OnlineDeviceIDs))
	for _, id := range st.OnlineDeviceIDs {
		if id != "" {
			onlineSet[id] = struct{}{}
		}
	}

	var raised int
	var firstErr error
	if st.Ready {
		for _, c := range st.OfflineDevices {
			if len(c.DeviceID) < 1 || len(c.DeviceID) > 64 || c.OfflineSince.IsZero() {
				continue
			}
			if _, ok := onlineSet[c.DeviceID]; ok {
				continue
			}
			created, recErr := recordOfflineAlert(ctx, c, st.GraceSecs, checkedAt)
			if recErr != nil {
				if firstErr == nil {
					firstErr = recErr
				}
				continue
			}
			if created {
				raised++
			}
		}
	}

	if recovErr := recoverOfflineAlerts(ctx, onlineSet, checkedAt, st.NextAfterID != nil); recovErr != nil && firstErr == nil {
		firstErr = recovErr
	}
	// 只有 Gateway 已度过启动宽限且页内写入成功，才提交游标。重试仍读取本页最新状态。
	if st.Ready && firstErr == nil && ctx.Err() == nil {
		s.offlineAfterID, s.offlineThrough = 0, 0
		if st.NextAfterID != nil {
			s.offlineAfterID, s.offlineThrough = *st.NextAfterID, *st.ThroughID
		}
	}
	return raised, firstErr
}

func recordOfflineAlert(ctx context.Context, c offlineDeviceReply, graceSecs int64, checkedAt time.Time) (bool, error) {
	offlineSince := c.OfflineSince.UTC()
	graceMins := max(graceSecs/60, 1)
	return db.TransactionValue(ctx, func(ctx context.Context) (bool, error) {
		_, err := db.Table("device_meta").
			Select("id").
			WhereEq("device_id", c.DeviceID).
			WhereNull("deleted_at").
			WhereEq("status", "enabled").
			Limit(1).
			First[uint64](ctx)
		if db.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}

		prev, err := latestAlert(ctx, c.DeviceID, metricDeviceOffline, (*db.Query).LockForUpdate)
		if err != nil {
			return false, err
		}
		if prev != nil {
			if prev.Status == "active" || prev.Status == "acknowledged" {
				return false, nil
			}
			if prev.ResolvedAt != nil && offlineSince.Before(*prev.ResolvedAt) {
				return false, nil
			}
		}

		if err := db.Table("alert_event").Insert(ctx, db.Values{
			"device_id":  c.DeviceID,
			"metric":     metricDeviceOffline,
			"severity":   "warning",
			"value":      c.OfflineSecs,
			"threshold":  fmt.Sprintf("%ds", graceSecs),
			"status":     "active",
			"note":       fmt.Sprintf("设备持续离线超过 %d 分钟", graceMins),
			"created_at": dbtime.FormatMySQLParam(checkedAt),
		}); err != nil {
			return false, err
		}
		return true, nil
	})
}

func recoverOfflineAlerts(ctx context.Context, onlineSet map[string]struct{}, checkedAt time.Time, partialPage bool) error {
	q := db.Table("alert_event").
		WhereNull("rule_id").
		WhereEq("metric", metricDeviceOffline).
		WhereIn("status", []string{"active", "acknowledged"})
	at := dbtime.FormatMySQLParam(checkedAt)
	if len(onlineSet) != 0 {
		onlineIDs := make([]string, 0, len(onlineSet))
		for id := range onlineSet {
			onlineIDs = append(onlineIDs, id)
		}
		// 查询时可能已创建更新的离线告警。只有早于本页水位的告警可凭在线事实恢复。
		if _, err := q.WhereIn("device_id", onlineIDs).WhereLe("created_at", at).
			Update(ctx, db.Values{"status": "auto_resolved", "resolved_at": at}); err != nil {
			return err
		}
	}
	if partialPage {
		return nil
	}
	// 配置撤销也应消警。每轮末尾执行一次，避免每页扫描全部活动离线告警。
	_, err := q.WhereRaw(`NOT EXISTS (SELECT 1 FROM device_meta d WHERE d.device_id=alert_event.device_id
		AND d.deleted_at IS NULL AND d.status='enabled')`).Update(ctx, db.Values{
		"status":      "auto_resolved",
		"resolved_at": db.Raw("CASE WHEN created_at > ? THEN created_at ELSE ? END", at, at),
	})
	return err
}

func latestAlert(ctx context.Context, device, metric string, lock func(*db.Query) *db.Query) (*alertEntity, error) {
	q := db.Table("alert_event").
		Select("id", "device_id", "metric", "event_id", "created_at", "resolved_at").
		SelectRaw("CAST(status AS CHAR) AS status").
		WhereEq("device_id", device).
		WhereEq("metric", metric).
		WhereNull("rule_id").
		OrderByDesc("created_at").
		OrderByDesc("id").
		Limit(1)
	if lock != nil && db.From(ctx).Dialect() != db.SQLite {
		q = lock(q)
	}
	a, err := q.First[alertEntity](ctx)
	if db.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a.CreatedAt = a.CreatedAt.UTC()
	if a.ResolvedAt != nil {
		t := a.ResolvedAt.UTC()
		a.ResolvedAt = &t
	}
	return &a, nil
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
