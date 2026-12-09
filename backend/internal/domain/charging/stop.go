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

	"go.laravel.com/db"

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

type freezeOrderEntity struct {
	ChargeOrderID uint64 `db:"id"`
	OrderNo       string `db:"order_no"`
	UserID        uint64 `db:"user_id"`
	DeviceID      string `db:"device_id"`
	PortNo        uint8  `db:"port_no"`
}

type freezeStartReceiptEntity struct {
	PortID         uint64 `db:"port_id"`
	StartCommandID string `db:"command_id"`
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
func FreezeForUser(ctx context.Context, sqlDB *sql.DB, orderNo string, userID uint64) (*StopAuthorization, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	// 保留原默认连接池隔离级别（REPEATABLE READ）与先锁定 charge_order 再校验启动回执的锁顺序。
	return db.TransactionValue(ctx, func(ctx context.Context) (*StopAuthorization, error) {
		ord, err := db.Table("charge_order").
			Select("id", "order_no", "user_id", "device_id", "port_no").
			WhereEq("order_no", orderNo).
			WhereEq("user_id", userID).
			WhereEq("business_status", "charging").
			WhereNull("deleted_at").
			LockForUpdate().
			First[freezeOrderEntity](ctx)
		if db.IsNotFound(err) {
			return nil, ErrNotCharging
		}
		if err != nil {
			return nil, err
		}
		sr, err := db.Table("charge_start_receipt").
			Select("port_id", "command_id").
			WhereEq("charge_order_id", ord.ChargeOrderID).
			WhereEq("success", true).
			WhereNotNull("port_id").
			First[freezeStartReceiptEntity](ctx)
		if db.IsNotFound(err) {
			return nil, ErrNotCharging
		}
		if err != nil {
			return nil, err
		}
		if sr.PortID == 0 {
			return nil, ErrPortIdentity
		}
		if sr.PortID > math.MaxInt64 {
			return nil, errors.New("port_id out of int64 range")
		}
		if err := insertCutoffCtx(ctx, ord.ChargeOrderID, nil, "stop_request", nil, nil); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrStopCutoff, err)
		}
		return &StopAuthorization{
			ChargeOrderID:  ord.ChargeOrderID,
			OrderNo:        ord.OrderNo,
			UserID:         ord.UserID,
			DeviceID:       ord.DeviceID,
			PortNo:         ord.PortNo,
			PortID:         sr.PortID,
			StartCommandID: sr.StartCommandID,
		}, nil
	})
}

// FreezeAuto 在仍在充电时为订单首写自动停机截止点与可选固定拆分费用。
func FreezeAuto(ctx context.Context, sqlDB *sql.DB, orderID uint64, at time.Time, reason string, elecCents, svcCents *int64) (bool, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return false, err
	}
	return db.TransactionValue(mysql.ReadCommitted(ctx), func(ctx context.Context) (bool, error) {
		started, err := lockChargingStartCtx(ctx, orderID)
		if err != nil {
			return false, err
		}
		if started == nil {
			return false, nil
		}
		utc := dbtime.UTCMillis(at)
		if err := insertCutoffCtx(ctx, orderID, &utc, reason, elecCents, svcCents); err != nil {
			return false, err
		}
		return true, nil
	})
}

// FreezeCardDeadline 先锁定刷卡购买时长后再锁订单行，防止续购与截止同时生效。
func FreezeCardDeadline(ctx context.Context, sqlDB *sql.DB, orderID uint64, now time.Time) (bool, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return false, err
	}
	return db.TransactionValue(mysql.ReadCommitted(ctx), func(ctx context.Context) (bool, error) {
		current, err := db.Table("card_charge").
			WhereEq("charge_order_id", orderID).
			LockForUpdate().
			Value[uint16](ctx, "purchased_minutes")
		if err != nil {
			return false, err
		}
		started, err := lockChargingStartCtx(ctx, orderID)
		if err != nil {
			return false, err
		}
		if started == nil {
			return false, nil
		}
		exists, err := db.Table("charge_billing_cutoff").WhereEq("charge_order_id", orderID).Exists(ctx)
		if err != nil {
			return false, err
		}
		if exists {
			return true, nil
		}
		deadline := started.Add(time.Duration(current) * time.Minute)
		if current == 0 || now.UTC().Before(deadline) {
			return false, nil
		}
		if err := insertCutoffCtx(ctx, orderID, &deadline, "card_duration_exhausted", nil, nil); err != nil {
			return false, err
		}
		return true, nil
	})
}

func lockChargingStartCtx(ctx context.Context, orderID uint64) (*time.Time, error) {
	started, err := db.Table("charge_order").
		WhereEq("id", orderID).
		WhereEq("business_status", "charging").
		WhereNotNull("started_at").
		WhereNull("deleted_at").
		LockForUpdate().
		Value[sql.NullTime](ctx, "started_at")
	if db.IsNotFound(err) || (err == nil && !started.Valid) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t := started.Time.UTC()
	return &t, nil
}

func insertCutoffCtx(ctx context.Context, orderID uint64, at *time.Time, reason string, elec, svc *int64) error {
	var atParam any
	if at != nil {
		atParam = dbtime.FormatMySQLParam(*at)
	}
	_, err := db.Exec(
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

type autoStopOrderEntity struct {
	ID        uint64         `db:"id"`
	OrderNo   string         `db:"order_no"`
	UserID    uint64         `db:"user_id"`
	DeviceID  string         `db:"device_id"`
	PortNo    uint8          `db:"port_no"`
	StartedAt time.Time      `db:"started_at"`
	Snapshot  sql.NullString `db:"pricing_snapshot"`
	HasCutoff bool           `db:"has_cutoff"`
}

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
	if a == nil || (a.db == nil && !mysql.HasDB(ctx)) || a.gateway == nil {
		return 0, errors.New("未配置 Gateway 停机服务")
	}
	scanCtx, cancel := context.WithTimeout(ctx, autoStopSweepTimeout)
	defer cancel()
	scanCtx, err := mysql.EnsureContext(scanCtx, a.db)
	if err != nil {
		return 0, err
	}

	var accepted int
	var firstErr error
	for {
		orders, err := loadAutoStopPageCtx(scanCtx, *cursor)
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

func loadAutoStopPageCtx(ctx context.Context, cursor uint64) ([]autoStopOrder, error) {
	rows, err := db.Select[autoStopOrderEntity](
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
	out := make([]autoStopOrder, 0, len(rows))
	for _, r := range rows {
		o := autoStopOrder{
			id:        r.ID,
			orderNo:   r.OrderNo,
			userID:    r.UserID,
			deviceID:  r.DeviceID,
			portNo:    r.PortNo,
			startedAt: r.StartedAt.UTC(),
			hasCutoff: r.HasCutoff,
		}
		if r.Snapshot.Valid {
			o.snapshot = []byte(r.Snapshot.String)
		}
		out = append(out, o)
	}
	return out, nil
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
		purchased, err := db.Table("card_charge").
			WhereEq("charge_order_id", o.id).
			Value[sql.NullInt64](ctx, "purchased_minutes")
		if err != nil && !db.IsNotFound(err) {
			return false, err
		}
		if err == nil && purchased.Valid && purchased.Int64 > 0 {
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
