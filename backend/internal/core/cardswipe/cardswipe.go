// Package cardswipe 实现在线卡余额查询、设备刷卡起充与加时事务，以及 Gateway 卡事件队列同步。
package cardswipe

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"wattharbor/internal/core/cards"
	"wattharbor/internal/core/devices"
	"wattharbor/internal/core/payments"
	"wattharbor/internal/core/pricing"
	"wattharbor/internal/core/snowflake"
	"wattharbor/internal/core/wallet"
	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/serviceclient"
	"wattharbor/internal/protocol/dc589"
)

// Balance 描述设备查询在线卡时返回的可消费有效性及可用余额（分）。
type Balance struct {
	Valid        bool  `json:"valid"`
	BalanceCents int64 `json:"balance_cents"`
}

// Swipe 描述刷卡启动或续时请求参数。
type Swipe struct {
	CardNo     string     `json:"card_no"`
	EventID    string     `json:"event_id"`
	PortID     string     `json:"port_id"`
	OccurredAt *time.Time `json:"occurred_at"`
}

// Valid 检查刷卡输入基本字段合法性。
func (s Swipe) Valid() bool {
	return devices.CodeValid(s.PortID) &&
		strings.TrimSpace(s.CardNo) != "" && len(s.CardNo) <= 64 &&
		strings.TrimSpace(s.EventID) != "" && len(s.EventID) <= 128
}

// Operation 描述持久化返还给设备/Gateway 的刷卡操作记录。
type Operation struct {
	OperationID   string `json:"operation_id"`
	DeviceID      string `json:"device_id"`
	EventID       string `json:"event_id"`
	ChargeOrderID uint64 `json:"charge_order_id"`
	CardID        uint64 `json:"card_id"`
	Kind          string `json:"kind"`
	PriceCents    int64  `json:"price_cents"`
	Minutes       uint16 `json:"minutes"`
	Status        string `json:"status"`
}

// DeclinedError 表示刷卡因卡状态、余额或订单状态被拒绝；InsufficientBalance 区分是否为余额不足。
type DeclinedError struct {
	Message             string
	InsufficientBalance bool
}

func (e DeclinedError) Error() string { return e.Message }

// ConflictError 表示临时状态（如过期、离线、暂停或无可用套餐）导致刷卡拒绝。
type ConflictError struct {
	Message string
}

func (e ConflictError) Error() string { return e.Message }

const declinedMsg = "刷卡不可用：卡状态、余额、端口、累计上限或设备确认状态不满足要求"

// GetBalance 同时校验卡、用户与钱包均处于激活态，返回余额（分，非负）。
func GetBalance(ctx context.Context, db *sql.DB, cardNo string) (Balance, error) {
	var avail sql.NullInt64
	err := db.QueryRowContext(
		ctx,
		`SELECT w.balance_cents - w.frozen_cents FROM online_card c
		 JOIN user u ON u.id = c.user_id AND u.status = 'active' AND u.deleted_at IS NULL
		 JOIN wallet_account w ON w.user_id = c.user_id AND w.status = 'active' AND w.deleted_at IS NULL
		 WHERE c.card_no = ? AND c.status = 'active' LIMIT 1`,
		cardNo,
	).Scan(&avail)
	if errors.Is(err, sql.ErrNoRows) || !avail.Valid {
		return Balance{Valid: false, BalanceCents: 0}, nil
	}
	if err != nil {
		return Balance{}, err
	}
	return Balance{
		Valid:        true,
		BalanceCents: max(avail.Int64, 0),
	}, nil
}

// ApplySwipe 执行单次刷卡校验、幂等重放、设备状态与方案核对以及起充/加时事务。
func ApplySwipe(ctx context.Context, db *sql.DB, gw *serviceclient.Client, input Swipe) (*Operation, error) {
	if prev, err := replaySwipe(ctx, db, input); err != nil {
		return nil, fmt.Errorf("刷卡事件暂不可读取: %w", err)
	} else if prev != nil {
		return prev, nil
	}

	now := time.Now().UTC()
	if input.OccurredAt == nil || now.Sub(input.OccurredAt.UTC()) > 30*time.Second || input.OccurredAt.UTC().After(now.Add(time.Second)) {
		return nil, ConflictError{Message: "刷卡事件已过期，不创建新扣款"}
	}

	scan, err := devices.LookupScan(ctx, db, gw, input.PortID)
	if err != nil || scan.Port == nil || scan.Kind != "port" || !scan.Port.Online || scan.Port.PortID != input.PortID || scan.Port.DeviceID != scan.DeviceID || scan.Port.PortNo == 0 {
		return nil, ConflictError{Message: "设备离线或端口无效"}
	}
	port := *scan.Port
	if scan.DeviceStatus != "enabled" {
		return nil, ConflictError{Message: "设备已暂停服务，不接受新的刷卡启动或加时"}
	}
	if err := pricing.CheckDeviceAdapter(ctx, db, scan.StationID, port.DeviceID); err != nil {
		return nil, fmt.Errorf("设备协议能力暂不可读取: %w", err)
	}

	var active bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM card_charge WHERE active_port = ?)", port.PortID).Scan(&active); err != nil {
		return nil, fmt.Errorf("当前刷卡订单暂不可读取: %w", err)
	}
	var quote *pricing.CardQuote
	if !active {
		q, qErr := pricing.CardCheckoutQuote(ctx, db, scan.StationID, port.DeviceID)
		if qErr != nil {
			if errors.Is(qErr, pricing.ErrCheckoutPricing) {
				return nil, ConflictError{Message: "当前没有可用充电方案"}
			}
			if errors.Is(qErr, pricing.ErrCheckoutOffer) {
				return nil, DeclinedError{Message: declinedMsg}
			}
			return nil, fmt.Errorf("方案暂不可读取: %w", qErr)
		}
		quote = q
	}
	return applySwipeTx(ctx, db, input, port, scan.StationID, quote)
}

func replaySwipe(ctx context.Context, db *sql.DB, input Swipe) (*Operation, error) {
	row := db.QueryRowContext(
		ctx,
		`SELECT o.operation_id, o.device_id, o.event_id, o.charge_order_id, o.card_id,
		 CAST(o.kind AS CHAR) AS kind, o.price_cents, o.minutes, CAST(o.status AS CHAR) AS status
		 FROM card_operation o JOIN online_card c ON c.id = o.card_id
		 JOIN card_charge s ON s.charge_order_id = o.charge_order_id
		 WHERE o.event_id = ? AND c.card_no = ? AND s.port_code = ? LIMIT 1`,
		input.EventID, input.CardNo, input.PortID,
	)
	var op Operation
	err := row.Scan(&op.OperationID, &op.DeviceID, &op.EventID, &op.ChargeOrderID, &op.CardID, &op.Kind, &op.PriceCents, &op.Minutes, &op.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &op, nil
}

func applySwipeTx(ctx context.Context, db *sql.DB, input Swipe, port devices.DiscoveryPort, stationID uint64, quote *pricing.CardQuote) (*Operation, error) {
	if !cards.ValidCardNumber(input.CardNo) {
		return nil, DeclinedError{Message: declinedMsg}
	}
	if num, err := strconv.ParseUint(input.CardNo, 10, 32); err != nil || num == 0 {
		return nil, DeclinedError{Message: declinedMsg}
	}

	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var cardID, userID uint64
	var cardStatus string
	err = tx.QueryRowContext(
		ctx,
		"SELECT id, user_id, CAST(status AS CHAR) FROM online_card WHERE card_no = ? FOR UPDATE",
		input.CardNo,
	).Scan(&cardID, &userID, &cardStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, DeclinedError{Message: declinedMsg}
	}
	if err != nil {
		return nil, err
	}

	var prev Operation
	var origPort sql.NullString
	exErr := tx.QueryRowContext(
		ctx,
		`SELECT o.operation_id, o.device_id, o.event_id, o.charge_order_id, o.card_id,
		 CAST(o.kind AS CHAR) AS kind, o.price_cents, o.minutes, CAST(o.status AS CHAR) AS status, s.port_code
		 FROM card_operation o LEFT JOIN card_charge s ON s.charge_order_id = o.charge_order_id
		 WHERE o.device_id = ? AND o.event_id = ?`,
		port.DeviceID, input.EventID,
	).Scan(&prev.OperationID, &prev.DeviceID, &prev.EventID, &prev.ChargeOrderID, &prev.CardID, &prev.Kind, &prev.PriceCents, &prev.Minutes, &prev.Status, &origPort)
	if exErr != nil && !errors.Is(exErr, sql.ErrNoRows) {
		return nil, exErr
	}
	if exErr == nil {
		if prev.CardID != cardID || !origPort.Valid || origPort.String != port.PortID {
			return nil, DeclinedError{Message: declinedMsg}
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return &prev, nil
	}

	if cardStatus != "active" {
		return nil, DeclinedError{Message: declinedMsg}
	}
	var uidCheck uint64
	if err := tx.QueryRowContext(
		ctx,
		"SELECT id FROM user WHERE id = ? AND status = 'active' AND deleted_at IS NULL",
		userID,
	).Scan(&uidCheck); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, DeclinedError{Message: declinedMsg}
		}
		return nil, err
	}

	w, err := wallet.Lock(ctx, tx, userID)
	if err != nil {
		return nil, err
	}
	op := Operation{
		OperationID: uuid.NewString(),
		DeviceID:    port.DeviceID,
		EventID:     input.EventID,
		CardID:      cardID,
		Kind:        "start",
		Status:      "confirming",
	}

	var sessOrder, sessCard uint64
	var sessPurchased, sessMax uint16
	var pkgRaw []byte
	sessErr := tx.QueryRowContext(
		ctx,
		"SELECT charge_order_id, card_id, purchased_minutes, max_minutes, package_json FROM card_charge WHERE active_port = ? FOR UPDATE",
		port.PortID,
	).Scan(&sessOrder, &sessCard, &sessPurchased, &sessMax, &pkgRaw)
	if sessErr != nil && !errors.Is(sessErr, sql.ErrNoRows) {
		return nil, sessErr
	}

	if sessErr == nil {
		var pkg pricing.Package
		if json.Unmarshal(pkgRaw, &pkg) != nil {
			return nil, DeclinedError{Message: declinedMsg}
		}
		op.Kind = "extend"
		op.Status = "confirmed"
		op.ChargeOrderID = sessOrder
		mins, cents, eErr := extendSwipe(ctx, tx, sessOrder, sessCard, sessPurchased, sessMax, pkg, cardID, userID, w)
		if eErr != nil {
			return nil, eErr
		}
		op.Minutes = mins
		op.PriceCents = cents
	} else {
		if quote == nil || !port.Available {
			return nil, DeclinedError{Message: declinedMsg}
		}
		mins, cents, pErr := purchaseCheck(w, quote.Package, 0, quote.MaxMinutes)
		if pErr != nil {
			return nil, pErr
		}
		op.Minutes = mins
		op.PriceCents = cents
		orderID, iErr := insertSwipeStart(ctx, tx, port, stationID, userID, input.CardNo, quote, &op, w.Available()-cents)
		if iErr != nil {
			return nil, iErr
		}
		op.ChargeOrderID = orderID
	}

	if err := w.DebitCard(ctx, tx, op.PriceCents, "CP"+op.OperationID, "在线刷卡"+op.Kind); err != nil {
		return nil, err
	}
	if err := recordSwipeOperation(ctx, tx, &op); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &op, nil
}

func purchaseCheck(w *wallet.LockedWallet, pkg pricing.Package, purchased, maximum uint16) (uint16, int64, error) {
	mins, cents, ok := pkg.CardDuration()
	if !ok || uint32(purchased)+uint32(mins) > uint32(maximum) {
		return 0, 0, DeclinedError{Message: declinedMsg}
	}
	if w.Available() < cents {
		return 0, 0, DeclinedError{Message: declinedMsg, InsufficientBalance: true}
	}
	if !w.Active() {
		return 0, 0, DeclinedError{Message: declinedMsg}
	}
	return mins, cents, nil
}

func extendSwipe(ctx context.Context, tx *sql.Tx, orderID, sessCard uint64, purchased, maximum uint16, pkg pricing.Package, cardID, userID uint64, w *wallet.LockedWallet) (uint16, int64, error) {
	if sessCard != cardID {
		return 0, 0, DeclinedError{Message: declinedMsg}
	}
	var paymentID uint64
	var startedAt time.Time
	err := tx.QueryRowContext(
		ctx,
		`SELECT payment_order_id, started_at FROM charge_order
		 WHERE id = ? AND user_id = ? AND business_status = 'charging' AND deleted_at IS NULL
		 AND payment_order_id IS NOT NULL AND started_at IS NOT NULL LIMIT 1 FOR UPDATE`,
		orderID, userID,
	).Scan(&paymentID, &startedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, DeclinedError{Message: declinedMsg}
	}
	if err != nil {
		return 0, 0, err
	}
	if !time.Now().UTC().Before(startedAt.UTC().Add(time.Duration(purchased) * time.Minute)) {
		return 0, 0, DeclinedError{Message: declinedMsg}
	}
	var blocked bool
	if err := tx.QueryRowContext(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM charge_billing_cutoff WHERE charge_order_id = ?)
		 OR EXISTS (SELECT 1 FROM card_operation WHERE charge_order_id = ? AND status = 'confirming')`,
		orderID, orderID,
	).Scan(&blocked); err != nil {
		return 0, 0, err
	}
	if blocked {
		return 0, 0, DeclinedError{Message: declinedMsg}
	}
	mins, cents, err := purchaseCheck(w, pkg, purchased, maximum)
	if err != nil {
		return 0, 0, err
	}
	upd, err := tx.ExecContext(
		ctx,
		`UPDATE payment_order SET total_cents = total_cents + ?, paid_cents = paid_cents + ?
		 WHERE id = ? AND user_id = ? AND biz_type = 'charge' AND biz_id = ? AND pay_method = 'balance'
		 AND status IN ('paid','partial_refunded') AND deleted_at IS NULL`,
		cents, cents, paymentID, userID, orderID,
	)
	if err != nil {
		return 0, 0, err
	}
	if aff, _ := upd.RowsAffected(); aff != 1 {
		return 0, 0, DeclinedError{Message: declinedMsg}
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE charge_order c JOIN payment_order p ON p.id = c.payment_order_id
		 SET c.payment_status = CASE WHEN p.refunded_cents >= p.paid_cents THEN 'refunded'
		                             WHEN p.refunded_cents > 0 THEN 'partial_refunded' ELSE 'paid' END
		 WHERE c.id = ?`,
		orderID,
	); err != nil {
		return 0, 0, err
	}
	if _, err := tx.ExecContext(
		ctx,
		"UPDATE card_charge SET paid_cents = paid_cents + ?, purchased_minutes = purchased_minutes + ? WHERE charge_order_id = ?",
		cents, mins, orderID,
	); err != nil {
		return 0, 0, err
	}
	return mins, cents, nil
}

func insertSwipeStart(ctx context.Context, tx *sql.Tx, port devices.DiscoveryPort, stationID, userID uint64, cardNo string, quote *pricing.CardQuote, op *Operation, walletAfter int64) (uint64, error) {
	seq, err := snowflake.Next(ctx, tx)
	if err != nil {
		return 0, err
	}
	merchantNo := "P" + strconv.FormatUint(seq, 10)
	occupied, err := payments.OccupiedPort(ctx, tx, port.PortID)
	if err != nil {
		return 0, err
	}
	if occupied {
		return 0, DeclinedError{Message: declinedMsg}
	}
	orderNo, ok := payments.ChargeOrderNo(port.DeviceID, port.PortNo, time.Now().UTC())
	if !ok {
		return 0, DeclinedError{Message: declinedMsg}
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM charge_order WHERE order_no = ?)", orderNo).Scan(&exists); err != nil {
		return 0, err
	}
	if exists {
		return 0, DeclinedError{Message: declinedMsg}
	}

	payRes, err := tx.ExecContext(
		ctx,
		`INSERT INTO payment_order (order_no, biz_type, biz_id, user_id, pay_method, total_cents,
		 paid_cents, status, paid_at, created_month) VALUES (?, 'charge', 0, ?, 'balance', ?, ?, 'paid',
		 UTC_TIMESTAMP(3), UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)`,
		merchantNo, userID, op.PriceCents, op.PriceCents,
	)
	if err != nil {
		return 0, err
	}
	paymentID, err := payRes.LastInsertId()
	if err != nil {
		return 0, err
	}

	ordRes, err := tx.ExecContext(
		ctx,
		`INSERT INTO charge_order (order_no, user_id, device_id, port_no, port_code, payment_order_id,
		 business_status, payment_status, charge_mode, charge_quantity, created_month)
		 VALUES (?, ?, ?, ?, ?, ?, 'pending_start', 'paid', 4, ?, UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)`,
		orderNo, userID, port.DeviceID, port.PortNo, port.PortID, paymentID, quote.MaxMinutes,
	)
	if err != nil {
		if mysql.IsUniqueViolation(err) {
			return 0, DeclinedError{Message: declinedMsg}
		}
		return 0, err
	}
	orderIDInt, err := ordRes.LastInsertId()
	if err != nil || orderIDInt <= 0 {
		return 0, DeclinedError{Message: declinedMsg}
	}
	orderID := uint64(orderIDInt)
	if orderID > math.MaxInt64 {
		return 0, DeclinedError{Message: declinedMsg}
	}

	if _, err := tx.ExecContext(ctx, "UPDATE payment_order SET biz_id = ? WHERE id = ?", orderID, paymentID); err != nil {
		return 0, err
	}

	intentID := uuid.NewString()
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO charge_payment_intent (intent_id, client_request_id, merchant_order_no,
		 payment_order_id, user_id, openid, device_id, port_no, port_code, station_id,
		 pricing_rule_id, pricing_rule_version, pricing_snapshot, estimated_kwh, estimated_minutes,
		 electric_cents, service_cents, total_cents, charge_mode, charge_quantity, status, expires_at,
		 charge_order_id, coupon_grant_id)
		 VALUES (?, ?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?, 0.000, ?, 0, 0, ?, 4, ?, 'paid',
		 UTC_TIMESTAMP(3) + INTERVAL 5 MINUTE, ?, 0)`,
		intentID, op.OperationID, merchantNo, paymentID, userID, port.DeviceID, port.PortNo, port.PortID,
		stationID, quote.RuleID, quote.Version, string(quote.Snapshot), op.Minutes, op.PriceCents, quote.MaxMinutes, orderID,
	); err != nil {
		if mysql.IsUniqueViolation(err) {
			return 0, DeclinedError{Message: declinedMsg}
		}
		return 0, err
	}
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO charge_order_pricing (charge_order_id, payment_intent_id, user_id, port_code, pricing_snapshot)
		 VALUES (?, ?, ?, ?, ?)`,
		orderID, intentID, userID, port.PortID, string(quote.Snapshot),
	); err != nil {
		return 0, err
	}
	pkgJSON, err := json.Marshal(quote.Package)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO card_charge (charge_order_id, card_id, port_code, active_port, paid_cents,
		 purchased_minutes, max_minutes, card_no, wallet_after_cents, package_json)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		orderID, op.CardID, port.PortID, port.PortID, op.PriceCents, op.Minutes, quote.MaxMinutes,
		cardNo, walletAfter, string(pkgJSON),
	); err != nil {
		if mysql.IsUniqueViolation(err) {
			return 0, DeclinedError{Message: declinedMsg}
		}
		return 0, err
	}
	return orderID, nil
}

func recordSwipeOperation(ctx context.Context, tx *sql.Tx, op *Operation) error {
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO card_operation (operation_id, device_id, event_id, charge_order_id, card_id,
		 kind, price_cents, minutes, status, confirmed_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, IF(? = 'extend', UTC_TIMESTAMP(3), NULL))`,
		op.OperationID, op.DeviceID, op.EventID, op.ChargeOrderID, op.CardID,
		op.Kind, op.PriceCents, op.Minutes, op.Status, op.Kind,
	); err != nil {
		if mysql.IsUniqueViolation(err) {
			return DeclinedError{Message: declinedMsg}
		}
		return err
	}
	_, err := tx.ExecContext(
		ctx,
		`INSERT INTO charge_event_log (charge_order_id, event_id, event, actor, detail, occurred_at)
		 VALUES (?, ?, ?, 'card', ?, UTC_TIMESTAMP(3))`,
		op.ChargeOrderID, op.OperationID, fmt.Sprintf("card_%s_%s", op.Kind, op.Status),
		fmt.Sprintf("card=%d cents=%d minutes=%d", op.CardID, op.PriceCents, op.Minutes),
	)
	return err
}

type cardEventQueue struct {
	Items []cardEventDelivery `json:"items"`
}

type cardEventDelivery struct {
	EventKey string `json:"event_key"`
	Payload  string `json:"payload"`
	Response string `json:"response"`
}

type cardGatewayEvent struct {
	EventID    string    `json:"EventID"`
	DeviceID   string    `json:"DeviceID"`
	SessionID  [6]uint8  `json:"SessionID"`
	Protocol   string    `json:"Protocol"`
	Type       string    `json:"Type"`
	Port       uint8     `json:"Port"`
	CardNumber uint32    `json:"CardNumber"`
	ReceivedAt time.Time `json:"ReceivedAt"`
}

type cardGatewayReply struct {
	Accepted     bool   `json:"accepted"`
	DeviceID     string `json:"device_id"`
	Session      string `json:"session"`
	Kind         string `json:"kind"`
	CardNumber   uint32 `json:"card_number"`
	BalanceUnits uint16 `json:"balance_units"`
	Invalid      bool   `json:"invalid"`
}

type resolvePortReply struct {
	Found    bool   `json:"found"`
	PortCode string `json:"port_code"`
}

type decideFinishReply struct {
	ResponseJSON string `json:"response_json"`
}

type replyAccepted struct {
	Accepted bool `json:"accepted"`
}

// RunWorker 每秒从 Gateway 拉取并消化在线刷卡及卡余额查询队列，收到 ctx 取消后停止循环。
func RunWorker(ctx context.Context, db *sql.DB, gw *serviceclient.Client, scanners *diagnostics.Scanners) {
	if db == nil || gw == nil {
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
				return swipeRound(ctx, db, gw)
			}
			var err error
			if scanners != nil {
				err = scanners.Run("card events", runFn)
			} else {
				err = runFn()
			}
			if err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("刷卡事件扫描未完成", "error", err)
			}
		}
	}
}

func swipeRound(ctx context.Context, db *sql.DB, gw *serviceclient.Client) error {
	req, err := gw.BuildRequest(ctx, http.MethodGet, []string{"api", "v1", "internal", "card-events"}, nil, nil)
	if err != nil {
		return err
	}
	resp, err := gw.Send(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	queue, err := serviceclient.BoundedJSON[cardEventQueue](resp, http.StatusOK, 8<<20)
	if err != nil {
		return err
	}
	if len(queue.Items) > 100 {
		return errors.New("单批刷卡事件超过数量上限")
	}
	for _, item := range queue.Items {
		if err := deliverCardEvent(ctx, db, gw, item); err != nil {
			slog.Warn("刷卡事件延后重试", "event_key", item.EventKey, "error", err)
			if aErr := advanceCardEvent(ctx, gw, item.EventKey, "retry", "刷卡处理或设备回复暂未完成"); aErr != nil {
				return aErr
			}
			continue
		}
		if aErr := advanceCardEvent(ctx, gw, item.EventKey, "done", ""); aErr != nil {
			return aErr
		}
	}
	return nil
}

func deliverCardEvent(ctx context.Context, db *sql.DB, gw *serviceclient.Client, item cardEventDelivery) error {
	var reply cardGatewayReply
	if item.Response == "" {
		var ev cardGatewayEvent
		if err := json.Unmarshal([]byte(item.Payload), &ev); err != nil {
			return fmt.Errorf("刷卡载荷无法读取: %w", err)
		}
		if _, err := uuid.Parse(ev.EventID); err != nil || ev.EventID != item.EventKey || ev.DeviceID == "" || ev.Protocol != "dc589" {
			return errors.New("刷卡事件标识或协议不一致")
		}
		decided, err := decideCardEvent(ctx, db, gw, ev)
		if err != nil {
			return err
		}
		repBytes, err := json.Marshal(decided)
		if err != nil {
			return err
		}
		frozen, err := serviceclient.DoJSON[decideFinishReply](
			ctx, gw, http.MethodPost,
			[]string{"api", "v1", "internal", "card-events", "decide-finish"},
			nil, map[string]any{"event_key": item.EventKey, "response_json": string(repBytes)},
		)
		if err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(frozen.ResponseJSON), &reply); err != nil {
			return fmt.Errorf("已保存刷卡回复无法读取: %w", err)
		}
	} else {
		if err := json.Unmarshal([]byte(item.Response), &reply); err != nil {
			return fmt.Errorf("已冻结刷卡回复无法读取: %w", err)
		}
	}
	if !reply.Accepted {
		res, err := serviceclient.DoJSON[replyAccepted](
			ctx, gw, http.MethodPost,
			[]string{"api", "v1", "internal", "cards", "reply"},
			nil, reply,
		)
		if err != nil {
			return err
		}
		if !res.Accepted {
			return errors.New("Gateway 未确认写入设备回复")
		}
	}
	return nil
}

func decideCardEvent(ctx context.Context, db *sql.DB, gw *serviceclient.Client, ev cardGatewayEvent) (cardGatewayReply, error) {
	reply := cardGatewayReply{
		Accepted:   false,
		DeviceID:   ev.DeviceID,
		Session:    hex.EncodeToString(ev.SessionID[:]),
		CardNumber: ev.CardNumber,
	}
	cardStr := strconv.FormatUint(uint64(ev.CardNumber), 10)
	switch ev.Type {
	case "card_swipe":
		reply.Kind = "card_denied"
		if ev.Port == 255 {
			reply.Invalid = true
			return reply, nil
		}
		q := url.Values{}
		q.Set("device_id", reply.DeviceID)
		q.Set("port_no", strconv.FormatUint(uint64(ev.Port), 10))
		port, err := serviceclient.DoJSON[resolvePortReply](
			ctx, gw, http.MethodGet,
			[]string{"api", "v1", "internal", "ports", "resolve"},
			q, nil,
		)
		if err != nil {
			return cardGatewayReply{}, err
		}
		if !port.Found || port.PortCode == "" {
			return cardGatewayReply{}, errors.New("刷卡端口尚未开通")
		}
		recv := ev.ReceivedAt.UTC()
		op, err := ApplySwipe(ctx, db, gw, Swipe{
			CardNo:     cardStr,
			EventID:    ev.EventID,
			PortID:     port.PortCode,
			OccurredAt: &recv,
		})
		if err == nil {
			if _, uErr := uuid.Parse(op.OperationID); uErr != nil {
				return cardGatewayReply{}, errors.New("已受理刷卡缺少操作编号")
			}
			reply.Accepted = true
			reply.Kind = ""
			return reply, nil
		}
		var decErr DeclinedError
		var confErr ConflictError
		if errors.As(err, &decErr) {
			reply.Invalid = !decErr.InsufficientBalance
		} else if errors.As(err, &confErr) {
			reply.Invalid = true
		} else {
			return cardGatewayReply{}, err
		}
	case "card_balance_query":
		reply.Kind = "card_balance"
		if ev.CardNumber == 0 {
			reply.Invalid = true
			return reply, nil
		}
	default:
		return cardGatewayReply{}, fmt.Errorf("未知刷卡事件类型: %s", ev.Type)
	}

	bal, err := GetBalance(ctx, db, cardStr)
	if err != nil {
		return cardGatewayReply{}, err
	}
	reply.Invalid = reply.Invalid || !bal.Valid
	reply.BalanceUnits = dc589.CardBalanceUnits(bal.BalanceCents)
	return reply, nil
}

func advanceCardEvent(ctx context.Context, gw *serviceclient.Client, eventKey, outcome, errMsg string) error {
	_, err := serviceclient.DoJSON[any](
		ctx, gw, http.MethodPost,
		[]string{"api", "v1", "internal", "card-events", "advance"},
		nil, map[string]string{
			"event_key": eventKey,
			"outcome":   outcome,
			"error":     errMsg,
		},
	)
	return err
}
