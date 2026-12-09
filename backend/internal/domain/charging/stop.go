package charging

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"time"

	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/serviceclient"
)

var (
	// ErrStopConflict 表示订单当前不可停机。
	ErrStopConflict = errors.New("订单无权停机或状态不允许")
	// ErrStopRejected 表示 Gateway 拒绝停机请求。
	ErrStopRejected = errors.New("Gateway 拒绝停机")
	// ErrStopInvalid 表示 Gateway 停机回执字段无效。
	ErrStopInvalid = errors.New("Gateway 停机回执无效")
	// ErrStopTransport 表示调用 Gateway 停机网络异常。
	ErrStopTransport = errors.New("无法连接停机服务")

	// ErrNotCharging 表示非该用户在充订单。
	ErrNotCharging = errors.New("order is not charging for this user")
	// ErrPortIdentity 表示端口物理标识无效。
	ErrPortIdentity = errors.New("port identity unavailable")
	// ErrStopCutoff 表示停机计费截止保存失败。
	ErrStopCutoff = errors.New("计费截止暂时无法保存")
)

// StopAuthorization 描述冻结计费截止后返给 Gateway 的停机授权记录。
type StopAuthorization struct {
	ChargeOrderID  uint64 `json:"charge_order_id"`
	OrderNo        string `json:"order_no"`
	UserID         uint64 `json:"user_id"`
	DeviceID       string `json:"device_id"`
	PortNo         uint8  `json:"port_no"`
	PortID         uint64 `json:"port_id"`
	StartCommandID string `json:"start_command_id"`
}

// RequestStop 按内部契约向 Gateway 提交停机指令并校验受理回执。
func RequestStop(ctx context.Context, gw *serviceclient.Client, orderNo string, userID uint64, source string) (*StopAcceptance, error) {
	if gw == nil {
		return nil, fmt.Errorf("%w: gateway 未配置", ErrStopTransport)
	}
	payload, err := json.Marshal(map[string]any{
		"order_no": orderNo,
		"user_id":  userID,
		"source":   source,
	})
	if err != nil {
		return nil, err
	}
	req, err := gw.BuildRequest(ctx, http.MethodPost, []string{"api", "v1", "internal", "charge-orders", "stop"}, nil, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStopTransport, err)
	}
	resp, err := gw.Send(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStopTransport, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusConflict {
		return nil, ErrStopConflict
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, ErrStopRejected
	}
	acc, err := serviceclient.BoundedJSON[StopAcceptance](resp, http.StatusAccepted, 16<<10)
	if err != nil {
		var bErr *serviceclient.BusinessError
		if errors.As(err, &bErr) {
			return nil, ErrStopRejected
		}
		return nil, ErrStopInvalid
	}
	if !acc.Accepted || acc.Stopped || acc.CommandID == "" || acc.Status == "" {
		return nil, ErrStopInvalid
	}
	return &acc, nil
}

// FreezeForUser 校验用户在充归属并首写 user stop_request 计费截止点（复用订单行锁先于截止锁顺序）。
func FreezeForUser(ctx context.Context, db *sql.DB, orderNo string, userID uint64) (*StopAuthorization, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var reply StopAuthorization
	err = tx.QueryRowContext(
		ctx,
		`SELECT c.id, c.order_no, c.user_id, c.device_id, c.port_no, s.port_id, s.command_id
		 FROM charge_order c JOIN charge_start_receipt s ON s.charge_order_id = c.id AND s.success = TRUE
		 WHERE c.order_no = ? AND c.user_id = ? AND c.business_status = 'charging' AND c.deleted_at IS NULL
		 AND s.port_id IS NOT NULL LIMIT 1 FOR UPDATE OF c`,
		orderNo, userID,
	).Scan(
		&reply.ChargeOrderID, &reply.OrderNo, &reply.UserID, &reply.DeviceID, &reply.PortNo,
		&reply.PortID, &reply.StartCommandID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotCharging
	}
	if err != nil {
		return nil, err
	}
	if reply.PortID == 0 {
		return nil, ErrPortIdentity
	}
	if reply.PortID > math.MaxInt64 {
		return nil, errors.New("port_id out of int64 range")
	}
	if err := insertCutoff(ctx, tx, reply.ChargeOrderID, nil, "stop_request", nil, nil); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStopCutoff, err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStopCutoff, err)
	}
	return &reply, nil
}

// FreezeAuto 在仍在充电时为订单首写自动停机截止点与可选固定拆分费用。
func FreezeAuto(ctx context.Context, db *sql.DB, orderID uint64, at time.Time, reason string, elecCents, svcCents *int64) (bool, error) {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	started, err := lockChargingStart(ctx, tx, orderID)
	if err != nil {
		return false, err
	}
	if started == nil {
		return false, nil
	}
	utc := dbtime.UTCMillis(at)
	if err := insertCutoff(ctx, tx, orderID, &utc, reason, elecCents, svcCents); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// FreezeCardDeadline 先锁定刷卡购买时长后再锁订单行，防止续购与截止同时生效。
func FreezeCardDeadline(ctx context.Context, db *sql.DB, orderID uint64, now time.Time) (bool, error) {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	var current uint16
	if err := tx.QueryRowContext(
		ctx,
		"SELECT purchased_minutes FROM card_charge WHERE charge_order_id = ? FOR UPDATE",
		orderID,
	).Scan(&current); err != nil {
		return false, err
	}
	started, err := lockChargingStart(ctx, tx, orderID)
	if err != nil {
		return false, err
	}
	if started == nil {
		return false, nil
	}
	var exists bool
	if err := tx.QueryRowContext(
		ctx,
		"SELECT EXISTS (SELECT 1 FROM charge_billing_cutoff WHERE charge_order_id = ?)",
		orderID,
	).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return true, nil
	}
	deadline := started.Add(time.Duration(current) * time.Minute)
	if current == 0 || now.UTC().Before(deadline) {
		return false, nil
	}
	if err := insertCutoff(ctx, tx, orderID, &deadline, "card_duration_exhausted", nil, nil); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func lockChargingStart(ctx context.Context, tx *sql.Tx, orderID uint64) (*time.Time, error) {
	var started sql.NullTime
	err := tx.QueryRowContext(
		ctx,
		`SELECT started_at FROM charge_order WHERE id = ? AND business_status = 'charging'
		 AND started_at IS NOT NULL AND deleted_at IS NULL LIMIT 1 FOR UPDATE`,
		orderID,
	).Scan(&started)
	if errors.Is(err, sql.ErrNoRows) || !started.Valid {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t := started.Time.UTC()
	return &t, nil
}

func insertCutoff(ctx context.Context, tx *sql.Tx, orderID uint64, at *time.Time, reason string, elec, svc *int64) error {
	var atParam any
	if at != nil {
		atParam = dbtime.FormatMySQLParam(*at)
	}
	_, err := tx.ExecContext(
		ctx,
		`INSERT INTO charge_billing_cutoff (charge_order_id, cutoff_at, reason, electric_cents, service_cents)
		 VALUES (?, COALESCE(?, UTC_TIMESTAMP(3)), ?, ?, ?)
		 ON DUPLICATE KEY UPDATE charge_order_id = charge_order_id`,
		orderID, atParam, reason, elec, svc,
	)
	return err
}

// AutoStop 扫描超期、预算触顶及连续零功率充电订单并触发 Gateway 停机。
type AutoStop struct {
	db      *sql.DB
	gateway *serviceclient.Client
	clock   func() time.Time
}

// NewAutoStop 创建自动停机扫描器，允许注入测试时钟。
func NewAutoStop(db *sql.DB, gw *serviceclient.Client, clock func() time.Time) *AutoStop {
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &AutoStop{db: db, gateway: gw, clock: clock}
}

const (
	autoStopGap          = 30 * time.Second
	autoStopInterval     = 10 * time.Second
	autoStopSweepTimeout = 25 * time.Second
	autoStopPageSize     = 4032
	autoStopMaxPages     = MaxSessionSamples / autoStopPageSize
)

type autoStopOrder struct {
	id        uint64
	orderNo   string
	userID    uint64
	deviceID  string
	portNo    uint8
	startedAt time.Time
	snapshot  []byte
	hasCutoff bool
}

type autoStopFrozen struct {
	Rule  *pricing.Rule `json:"rule"`
	Offer pricing.Offer `json:"offer"`
}

// Run 每 10 秒运行一次自动停机巡检，直至 ctx 取消。
func (a *AutoStop) Run(ctx context.Context, scanners *diagnostics.Scanners) {
	if a == nil || a.db == nil || a.gateway == nil {
		return
	}
	ticker := time.NewTicker(autoStopInterval)
	defer ticker.Stop()

	var cursor uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runFn := func() error {
				_, err := a.Sweep(ctx, &cursor)
				return err
			}
			var err error
			if scanners != nil {
				err = scanners.Run("charge auto stop", runFn)
			} else {
				err = runFn()
			}
			if err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("自动停机扫描等待重试", "error", err)
			}
		}
	}
}

// Sweep 在 25 秒超时内执行一轮自动停机扫描，返回已停机笔数及首个异常。
func (a *AutoStop) Sweep(ctx context.Context, cursor *uint64) (int, error) {
	if a == nil || a.db == nil || a.gateway == nil {
		return 0, errors.New("未配置 Gateway 停机服务")
	}
	scanCtx, cancel := context.WithTimeout(ctx, autoStopSweepTimeout)
	defer cancel()

	var accepted int
	var firstErr error
	for {
		orders, err := loadAutoStopPage(scanCtx, a.db, *cursor)
		if err != nil {
			return accepted, err
		}
		if len(orders) == 0 {
			*cursor = 0
			break
		}
		for _, o := range orders {
			*cursor = o.id
			var didStop bool
			var stepErr error
			if o.hasCutoff {
				didStop, stepErr = a.sendStopIfEligible(scanCtx, o, true)
			} else {
				didStop, stepErr = a.stopOrder(scanCtx, o)
			}
			if stepErr != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("自动停机订单 %d: %w", o.id, stepErr)
				}
				continue
			}
			if didStop {
				accepted++
			}
		}
	}
	return accepted, firstErr
}

func loadAutoStopPage(ctx context.Context, db *sql.DB, cursor uint64) ([]autoStopOrder, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT c.id, c.order_no, c.user_id, c.device_id, c.port_no, c.started_at, p.pricing_snapshot,
		 b.cutoff_at IS NOT NULL AS has_cutoff
		 FROM charge_order c
		 LEFT JOIN charge_order_pricing p ON p.charge_order_id = c.id
		 LEFT JOIN charge_billing_cutoff b ON b.charge_order_id = c.id
		 WHERE c.business_status = 'charging' AND c.started_at IS NOT NULL AND c.deleted_at IS NULL AND c.id > ?
		 ORDER BY c.id LIMIT 100`,
		cursor,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]autoStopOrder, 0)
	for rows.Next() {
		var o autoStopOrder
		var snap sql.NullString
		if err := rows.Scan(&o.id, &o.orderNo, &o.userID, &o.deviceID, &o.portNo, &o.startedAt, &snap, &o.hasCutoff); err != nil {
			return nil, err
		}
		o.startedAt = o.startedAt.UTC()
		if snap.Valid {
			o.snapshot = []byte(snap.String)
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func (a *AutoStop) completeEvidence(ctx context.Context, o autoStopOrder) ([]Event, error) {
	var samples []Event
	target := EvidenceTarget{
		DeviceID:  o.deviceID,
		PortNo:    o.portNo,
		StartedAt: o.startedAt,
		AfterID:   0,
	}
	pageSize := autoStopPageSize
	for i := 0; i < autoStopMaxPages; i++ {
		pages, err := ReadEvidencePages(ctx, a.gateway, []EvidenceTarget{target}, &pageSize)
		if err != nil {
			return nil, err
		}
		if len(pages) == 0 {
			return nil, errors.New("缺少自动停机心跳页")
		}
		page := pages[0]
		if len(samples)+len(page.Samples) > autoStopMaxPages*autoStopPageSize {
			return nil, errors.New("自动停机证据超过最大行数")
		}
		samples = append(samples, page.Samples...)
		if page.Complete {
			return samples, nil
		}
		target.AfterID = page.NextAfterID
	}
	return nil, errors.New("自动停机证据超过最大页数")
}

func (a *AutoStop) stopOrder(ctx context.Context, o autoStopOrder) (bool, error) {
	now := a.clock().UTC()
	if len(o.snapshot) == 0 {
		return false, nil
	}
	var frozen autoStopFrozen
	if err := json.Unmarshal(o.snapshot, &frozen); err != nil || !frozen.Offer.Valid() {
		return false, nil //nolint:nilerr // 畸形历史快照跳过自动停机，避免阻塞其余订单扫描
	}
	if frozen.Offer.Mode == "duration" {
		var purchased sql.NullInt64
		err := a.db.QueryRowContext(ctx, "SELECT purchased_minutes FROM card_charge WHERE charge_order_id = ?", o.id).Scan(&purchased)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		if purchased.Valid && purchased.Int64 > 0 {
			mins := uint16(purchased.Int64)
			frozen.Offer.DurationMinutes = mins
			if !now.Before(o.startedAt.Add(time.Duration(mins) * time.Minute)) {
				eligible, err := FreezeCardDeadline(ctx, a.db, o.id, now)
				if err != nil {
					return false, err
				}
				return a.sendStopIfEligible(ctx, o, eligible)
			}
		}
	}

	var limitMins uint16
	var limitReason string
	switch frozen.Offer.Mode {
	case "duration":
		limitMins = frozen.Offer.DurationMinutes
		limitReason = "duration_exhausted"
	case "amount":
		if frozen.Rule != nil && frozen.Rule.Spec.TimeCharge != nil && frozen.Rule.Spec.TimeCharge.MaxMinutes > 0 {
			limitMins = frozen.Rule.Spec.TimeCharge.MaxMinutes
			limitReason = "duration_limit"
		}
	}

	var cutoffAt time.Time
	var cutoffReason string
	var cutoffElec, cutoffSvc *int64
	if limitReason != "" {
		dl := o.startedAt.Add(time.Duration(limitMins) * time.Minute)
		if !now.Before(dl) {
			cutoffAt = dl
			cutoffReason = limitReason
		}
	}
	if cutoffReason == "" {
		samples, err := a.completeEvidence(ctx, o)
		if err != nil {
			return false, err
		}
		nowAfter := a.clock().UTC()
		if NoPower(samples, o.deviceID, o.portNo, nowAfter) {
			cutoffAt = nowAfter
			cutoffReason = "automatic_stop"
		} else {
			at, reason, elec, svc := checkBudgetCutoff(o, frozen, samples, nowAfter)
			if reason == "" {
				return false, nil
			}
			cutoffAt = at
			cutoffReason = reason
			cutoffElec = elec
			cutoffSvc = svc
		}
	}
	eligible, err := FreezeAuto(ctx, a.db, o.id, cutoffAt, cutoffReason, cutoffElec, cutoffSvc)
	if err != nil {
		return false, err
	}
	return a.sendStopIfEligible(ctx, o, eligible)
}

func checkBudgetCutoff(o autoStopOrder, frozen autoStopFrozen, samples []Event, now time.Time) (time.Time, string, *int64, *int64) {
	if frozen.Offer.Mode != "amount" || frozen.Rule == nil {
		return time.Time{}, "", nil, nil
	}
	meter, ok := BudgetMeter(o.startedAt, now, o.deviceID, o.portNo, samples, autoStopGap)
	if !ok {
		return time.Time{}, "", nil, nil
	}
	plan, err := pricing.CheckBudgetReached(*frozen.Rule, frozen.Offer, meter)
	if err != nil {
		slog.Warn("充电计量不足以判定预算", "order_id", o.id, "error", err)
		return time.Time{}, "", nil, nil
	}
	if plan == nil {
		return time.Time{}, "", nil, nil
	}
	var elec, svc *int64
	if plan.ExactFee != nil {
		e := plan.ExactFee.ElectricCents
		s := plan.ExactFee.ServiceCents
		elec = &e
		svc = &s
	}
	slog.Info("达到充电金额预算", "order_id", o.id, "lower_cents", plan.AccruedCents, "exact", plan.ExactFee != nil)
	return meter.EndedAt, "budget_exhausted", elec, svc
}

func (a *AutoStop) sendStopIfEligible(ctx context.Context, o autoStopOrder, eligible bool) (bool, error) {
	if !eligible {
		return false, nil
	}
	if _, err := RequestStop(ctx, a.gateway, o.orderNo, o.userID, "auto"); err != nil {
		return false, err
	}
	return true, nil
}

// NoPower 检查最近心跳是否满足持续 >=60s 且无超过 30s 间隙的同端口零功率状态（防时间戳回退）。
func NoPower(samples []Event, device string, port uint8, now time.Time) bool {
	zero := pricing.GoZeroTime()
	nUTC := now.UTC()
	var last time.Time
	hasLast := false
	var since time.Time
	hasSince := false

	for i := range samples {
		at, ok := samples[i].HeartbeatAt()
		if !ok {
			continue
		}
		if at.Equal(zero) || at.After(nUTC) {
			return false
		}
		if hasLast && !at.After(last) {
			hasSince = false
			continue
		}
		if hasLast && at.Sub(last) > autoStopGap {
			hasSince = false
		}
		last = at
		hasLast = true
		hasPwr, ok := samples[i].HasPower(port)
		if samples[i].DeviceID != device || !ok || hasPwr {
			hasSince = false
		} else if !hasSince {
			since = at
			hasSince = true
		}
	}
	return hasLast && hasSince && nUTC.Sub(last) <= autoStopGap && last.Sub(since) >= time.Minute
}
