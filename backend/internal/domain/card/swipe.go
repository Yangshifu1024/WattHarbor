// 本文件实现在线卡余额查询、设备刷卡起充与加时事务，以及 Gateway 卡事件队列同步。

package card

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
	"go.laravel.com/db"

	"wattharbor/internal/domain/device"
	"wattharbor/internal/domain/payment"
	"wattharbor/internal/domain/pricing"
	"wattharbor/internal/domain/wallet"
	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/idgen"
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
	return device.CodeValid(s.PortID) &&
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

type swipeReplayEntity struct {
	OperationID   string         `db:"operation_id"`
	DeviceID      string         `db:"device_id"`
	EventID       string         `db:"event_id"`
	ChargeOrderID uint64         `db:"charge_order_id"`
	CardID        uint64         `db:"card_id"`
	Kind          string         `db:"kind"`
	PriceCents    int64          `db:"price_cents"`
	Minutes       uint16         `db:"minutes"`
	Status        string         `db:"status"`
	OrigPort      sql.NullString `db:"port_code"`
}

type cardLockEntity struct {
	ID     uint64 `db:"id"`
	UserID uint64 `db:"user_id"`
	Status string `db:"status"`
}

type cardChargeLockEntity struct {
	ChargeOrderID    uint64 `db:"charge_order_id"`
	CardID           uint64 `db:"card_id"`
	PurchasedMinutes uint16 `db:"purchased_minutes"`
	MaxMinutes       uint16 `db:"max_minutes"`
	PackageJSON      []byte `db:"package_json"`
}

type extendOrderEntity struct {
	PaymentOrderID uint64    `db:"payment_order_id"`
	StartedAt      time.Time `db:"started_at"`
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
func GetBalance(ctx context.Context, sqlDB *sql.DB, cardNo string) (Balance, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return Balance{}, err
	}
	avail, err := db.SelectOne[sql.NullInt64](
		ctx,
		`SELECT w.balance_cents - w.frozen_cents FROM online_card c
		 JOIN user u ON u.id = c.user_id AND u.status = 'active' AND u.deleted_at IS NULL
		 JOIN wallet_account w ON w.user_id = c.user_id AND w.status = 'active' AND w.deleted_at IS NULL
		 WHERE c.card_no = ? AND c.status = 'active' LIMIT 1`,
		cardNo,
	)
	if db.IsNotFound(err) || (err == nil && !avail.Valid) {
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
func ApplySwipe(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client, input Swipe) (*Operation, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	if prev, err := replaySwipeCtx(ctx, input); err != nil {
		return nil, fmt.Errorf("刷卡事件暂不可读取: %w", err)
	} else if prev != nil {
		return prev, nil
	}

	now := time.Now().UTC()
	if input.OccurredAt == nil || now.Sub(input.OccurredAt.UTC()) > 30*time.Second || input.OccurredAt.UTC().After(now.Add(time.Second)) {
		return nil, ConflictError{Message: "刷卡事件已过期，不创建新扣款"}
	}

	scan, err := device.LookupScan(ctx, sqlDB, gw, input.PortID)
	if err != nil || scan.Port == nil || scan.Kind != "port" || !scan.Port.Online || scan.Port.PortID != input.PortID || scan.Port.DeviceID != scan.DeviceID || scan.Port.PortNo == 0 {
		return nil, ConflictError{Message: "设备离线或端口无效"}
	}
	port := *scan.Port
	if scan.DeviceStatus != "enabled" {
		return nil, ConflictError{Message: "设备已暂停服务，不接受新的刷卡启动或加时"}
	}
	if err := pricing.CheckDeviceAdapter(ctx, sqlDB, scan.StationID, port.DeviceID); err != nil {
		return nil, fmt.Errorf("设备协议能力暂不可读取: %w", err)
	}

	active, err := db.Table("card_charge").WhereEq("active_port", port.PortID).Exists(ctx)
	if err != nil {
		return nil, fmt.Errorf("当前刷卡订单暂不可读取: %w", err)
	}
	var quote *pricing.CardQuote
	if !active {
		q, qErr := pricing.CardCheckoutQuote(ctx, sqlDB, scan.StationID, port.DeviceID)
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
	return applySwipeTxCtx(ctx, input, port, scan.StationID, quote)
}

func replaySwipeCtx(ctx context.Context, input Swipe) (*Operation, error) {
	row, err := db.SelectOne[swipeReplayEntity](
		ctx,
		`SELECT o.operation_id, o.device_id, o.event_id, o.charge_order_id, o.card_id,
		 CAST(o.kind AS CHAR) AS kind, o.price_cents, o.minutes, CAST(o.status AS CHAR) AS status,
		 s.port_code
		 FROM card_operation o JOIN online_card c ON c.id = o.card_id
		 JOIN card_charge s ON s.charge_order_id = o.charge_order_id
		 WHERE o.event_id = ? AND c.card_no = ? AND s.port_code = ? LIMIT 1`,
		input.EventID, input.CardNo, input.PortID,
	)
	if db.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &Operation{
		OperationID:   row.OperationID,
		DeviceID:      row.DeviceID,
		EventID:       row.EventID,
		ChargeOrderID: row.ChargeOrderID,
		CardID:        row.CardID,
		Kind:          row.Kind,
		PriceCents:    row.PriceCents,
		Minutes:       row.Minutes,
		Status:        row.Status,
	}, nil
}

func applySwipeTxCtx(ctx context.Context, input Swipe, port device.DiscoveryPort, stationID uint64, quote *pricing.CardQuote) (*Operation, error) {
	if !ValidCardNumber(input.CardNo) {
		return nil, DeclinedError{Message: declinedMsg}
	}
	if num, err := strconv.ParseUint(input.CardNo, 10, 32); err != nil || num == 0 {
		return nil, DeclinedError{Message: declinedMsg}
	}

	return db.TransactionValue(mysql.ReadCommitted(ctx), func(ctx context.Context) (*Operation, error) {
		card, err := db.Table("online_card").
			Select("id", "user_id").
			SelectRaw("CAST(status AS CHAR) AS status").
			WhereEq("card_no", input.CardNo).
			LockForUpdate().
			First[cardLockEntity](ctx)
		if db.IsNotFound(err) {
			return nil, DeclinedError{Message: declinedMsg}
		}
		if err != nil {
			return nil, err
		}

		prev, exErr := db.SelectOne[swipeReplayEntity](
			ctx,
			`SELECT o.operation_id, o.device_id, o.event_id, o.charge_order_id, o.card_id,
			 CAST(o.kind AS CHAR) AS kind, o.price_cents, o.minutes, CAST(o.status AS CHAR) AS status, s.port_code
			 FROM card_operation o LEFT JOIN card_charge s ON s.charge_order_id = o.charge_order_id
			 WHERE o.device_id = ? AND o.event_id = ? LIMIT 1`,
			port.DeviceID, input.EventID,
		)
		if exErr != nil && !db.IsNotFound(exErr) {
			return nil, exErr
		}
		if exErr == nil {
			if prev.CardID != card.ID || !prev.OrigPort.Valid || prev.OrigPort.String != port.PortID {
				return nil, DeclinedError{Message: declinedMsg}
			}
			return &Operation{
				OperationID:   prev.OperationID,
				DeviceID:      prev.DeviceID,
				EventID:       prev.EventID,
				ChargeOrderID: prev.ChargeOrderID,
				CardID:        prev.CardID,
				Kind:          prev.Kind,
				PriceCents:    prev.PriceCents,
				Minutes:       prev.Minutes,
				Status:        prev.Status,
			}, nil
		}

		if card.Status != "active" {
			return nil, DeclinedError{Message: declinedMsg}
		}
		if _, err := db.Table("user").
			WhereEq("id", card.UserID).
			WhereEq("status", "active").
			WhereNull("deleted_at").
			Value[uint64](ctx, "id"); err != nil {
			if db.IsNotFound(err) {
				return nil, DeclinedError{Message: declinedMsg}
			}
			return nil, err
		}

		w, err := wallet.LockCtx(ctx, card.UserID)
		if err != nil {
			return nil, err
		}
		op := Operation{
			OperationID: uuid.NewString(),
			DeviceID:    port.DeviceID,
			EventID:     input.EventID,
			CardID:      card.ID,
			Kind:        "start",
			Status:      "confirming",
		}

		sess, sessErr := db.Table("card_charge").
			Select("charge_order_id", "card_id", "purchased_minutes", "max_minutes", "package_json").
			WhereEq("active_port", port.PortID).
			LockForUpdate().
			First[cardChargeLockEntity](ctx)
		if sessErr != nil && !db.IsNotFound(sessErr) {
			return nil, sessErr
		}

		if sessErr == nil {
			var pkg pricing.Package
			if json.Unmarshal(sess.PackageJSON, &pkg) != nil {
				return nil, DeclinedError{Message: declinedMsg}
			}
			op.Kind = "extend"
			op.Status = "confirmed"
			op.ChargeOrderID = sess.ChargeOrderID
			mins, cents, eErr := extendSwipeCtx(ctx, sess, pkg, card.ID, card.UserID, w)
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
			orderID, iErr := insertSwipeStartCtx(ctx, port, stationID, card.UserID, input.CardNo, quote, &op, w.Available()-cents)
			if iErr != nil {
				return nil, iErr
			}
			op.ChargeOrderID = orderID
		}

		if err := w.DebitCardCtx(ctx, op.PriceCents, "CP"+op.OperationID, "在线刷卡"+op.Kind); err != nil {
			return nil, err
		}
		if err := recordSwipeOperationCtx(ctx, &op); err != nil {
			return nil, err
		}
		return &op, nil
	})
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

func extendSwipeCtx(ctx context.Context, sess cardChargeLockEntity, pkg pricing.Package, cardID, userID uint64, w *wallet.LockedWallet) (uint16, int64, error) {
	if sess.CardID != cardID {
		return 0, 0, DeclinedError{Message: declinedMsg}
	}
	// 支付主键先无锁定位，再按支付单、订单顺序加锁。订单加锁后复核身份及原支付单。
	paymentID, err := db.Table("charge_order").
		WhereEq("id", sess.ChargeOrderID).
		WhereEq("user_id", userID).
		WhereEq("business_status", "charging").
		WhereNull("deleted_at").
		WhereNotNull("payment_order_id").
		Value[uint64](ctx, "payment_order_id")
	if db.IsNotFound(err) {
		return 0, 0, DeclinedError{Message: declinedMsg}
	}
	if err != nil {
		return 0, 0, err
	}
	if _, err := db.Table("payment_order").
		WhereEq("id", paymentID).
		WhereEq("biz_type", "charge").
		WhereEq("biz_id", sess.ChargeOrderID).
		WhereEq("user_id", userID).
		WhereEq("pay_method", "balance").
		WhereNull("deleted_at").LockForUpdate().Value[uint64](ctx, "id"); db.IsNotFound(err) {
		return 0, 0, DeclinedError{Message: declinedMsg}
	} else if err != nil {
		return 0, 0, err
	}
	ord, err := db.Table("charge_order").
		Select("payment_order_id", "started_at").
		WhereEq("id", sess.ChargeOrderID).
		WhereEq("user_id", userID).
		WhereEq("business_status", "charging").
		WhereNull("deleted_at").
		WhereEq("payment_order_id", paymentID).
		WhereNotNull("started_at").
		LockForUpdate().
		First[extendOrderEntity](ctx)
	if db.IsNotFound(err) {
		return 0, 0, DeclinedError{Message: declinedMsg}
	}
	if err != nil {
		return 0, 0, err
	}
	if !time.Now().UTC().Before(ord.StartedAt.UTC().Add(time.Duration(sess.PurchasedMinutes) * time.Minute)) {
		return 0, 0, DeclinedError{Message: declinedMsg}
	}
	blocked, err := db.SelectOne[bool](
		ctx,
		`SELECT EXISTS (SELECT 1 FROM charge_billing_cutoff WHERE charge_order_id = ?)
		 OR EXISTS (SELECT 1 FROM card_operation WHERE charge_order_id = ? AND status = 'confirming')`,
		sess.ChargeOrderID, sess.ChargeOrderID,
	)
	if err != nil {
		return 0, 0, err
	}
	if blocked {
		return 0, 0, DeclinedError{Message: declinedMsg}
	}
	mins, cents, err := purchaseCheck(w, pkg, sess.PurchasedMinutes, sess.MaxMinutes)
	if err != nil {
		return 0, 0, err
	}
	aff, err := db.Table("payment_order").
		WhereEq("id", ord.PaymentOrderID).
		WhereEq("user_id", userID).
		WhereEq("biz_type", "charge").
		WhereEq("biz_id", sess.ChargeOrderID).
		WhereEq("pay_method", "balance").
		WhereIn("status", []string{"paid", "partial_refunded"}).
		WhereNull("deleted_at").
		Update(ctx, db.Values{
			"total_cents": db.Raw("total_cents + ?", cents),
			"paid_cents":  db.Raw("paid_cents + ?", cents),
		})
	if err != nil {
		return 0, 0, err
	}
	if aff != 1 {
		return 0, 0, DeclinedError{Message: declinedMsg}
	}
	if _, err := db.Exec(
		ctx,
		`UPDATE charge_order c JOIN payment_order p ON p.id = c.payment_order_id
		 SET c.payment_status = CASE WHEN p.refunded_cents >= p.paid_cents THEN 'refunded'
		                             WHEN p.refunded_cents > 0 THEN 'partial_refunded' ELSE 'paid' END
		 WHERE c.id = ?`,
		sess.ChargeOrderID,
	); err != nil {
		return 0, 0, err
	}
	if _, err := db.Table("card_charge").WhereEq("charge_order_id", sess.ChargeOrderID).Update(ctx, db.Values{
		"paid_cents":        db.Raw("paid_cents + ?", cents),
		"purchased_minutes": db.Raw("purchased_minutes + ?", mins),
	}); err != nil {
		return 0, 0, err
	}
	return mins, cents, nil
}

func insertSwipeStartCtx(ctx context.Context, port device.DiscoveryPort, stationID, userID uint64, cardNo string, quote *pricing.CardQuote, op *Operation, walletAfter int64) (uint64, error) {
	seq, err := idgen.NextCtx(ctx)
	if err != nil {
		return 0, err
	}
	merchantNo := "P" + strconv.FormatUint(seq, 10)
	occupied, err := payment.OccupiedPortCtx(ctx, port.PortID)
	if err != nil {
		return 0, err
	}
	if occupied {
		return 0, DeclinedError{Message: declinedMsg}
	}
	orderNo, ok := payment.ChargeOrderNo(port.DeviceID, port.PortNo, time.Now().UTC())
	if !ok {
		return 0, DeclinedError{Message: declinedMsg}
	}
	exists, err := db.Table("charge_order").WhereEq("order_no", orderNo).Exists(ctx)
	if err != nil {
		return 0, err
	}
	if exists {
		return 0, DeclinedError{Message: declinedMsg}
	}

	paymentID, err := db.Table("payment_order").InsertGetID(ctx, db.Values{
		"order_no":    merchantNo,
		"biz_type":    "charge",
		"biz_id":      0,
		"user_id":     userID,
		"pay_method":  "balance",
		"total_cents": op.PriceCents,
		"paid_cents":  op.PriceCents,
		"status":      "paid",
		"paid_at":     db.Raw("UTC_TIMESTAMP(3)"),
	})
	if err != nil {
		return 0, err
	}

	orderIDInt, err := db.Table("charge_order").InsertGetID(ctx, db.Values{
		"order_no":         orderNo,
		"user_id":          userID,
		"device_id":        port.DeviceID,
		"port_no":          port.PortNo,
		"port_code":        port.PortID,
		"payment_order_id": paymentID,
		"business_status":  "pending_start",
		"payment_status":   "paid",
		"charge_mode":      4,
		"charge_quantity":  quote.MaxMinutes,
	})
	if err != nil {
		if mysql.IsUniqueViolation(err) {
			return 0, DeclinedError{Message: declinedMsg}
		}
		return 0, err
	}
	if orderIDInt <= 0 {
		return 0, DeclinedError{Message: declinedMsg}
	}
	orderID := uint64(orderIDInt)
	if orderID > math.MaxInt64 {
		return 0, DeclinedError{Message: declinedMsg}
	}

	if _, err := db.Table("payment_order").WhereEq("id", paymentID).Update(ctx, db.Values{
		"biz_id": orderID,
	}); err != nil {
		return 0, err
	}

	intentID := uuid.NewString()
	if err := db.Table("charge_payment_intent").Insert(ctx, db.Values{
		"intent_id":            intentID,
		"client_request_id":    op.OperationID,
		"merchant_order_no":    merchantNo,
		"payment_order_id":     paymentID,
		"user_id":              userID,
		"openid":               "",
		"device_id":            port.DeviceID,
		"port_no":              port.PortNo,
		"port_code":            port.PortID,
		"station_id":           stationID,
		"pricing_rule_id":      quote.RuleID,
		"pricing_rule_version": quote.Version,
		"pricing_snapshot":     string(quote.Snapshot),
		"estimated_kwh":        0.000,
		"estimated_minutes":    op.Minutes,
		"electric_cents":       0,
		"service_cents":        0,
		"total_cents":          op.PriceCents,
		"charge_mode":          4,
		"charge_quantity":      quote.MaxMinutes,
		"status":               "paid",
		"expires_at":           db.Raw("UTC_TIMESTAMP(3) + INTERVAL 5 MINUTE"),
		"charge_order_id":      orderID,
		"coupon_grant_id":      0,
	}); err != nil {
		if mysql.IsUniqueViolation(err) {
			return 0, DeclinedError{Message: declinedMsg}
		}
		return 0, err
	}
	if err := db.Table("charge_order_pricing").Insert(ctx, db.Values{
		"charge_order_id":   orderID,
		"payment_intent_id": intentID,
		"user_id":           userID,
		"port_code":         port.PortID,
		"pricing_snapshot":  string(quote.Snapshot),
	}); err != nil {
		return 0, err
	}
	pkgJSON, err := json.Marshal(quote.Package)
	if err != nil {
		return 0, err
	}
	if err := db.Table("card_charge").Insert(ctx, db.Values{
		"charge_order_id":    orderID,
		"card_id":            op.CardID,
		"port_code":          port.PortID,
		"active_port":        port.PortID,
		"paid_cents":         op.PriceCents,
		"purchased_minutes":  op.Minutes,
		"max_minutes":        quote.MaxMinutes,
		"card_no":            cardNo,
		"wallet_after_cents": walletAfter,
		"package_json":       string(pkgJSON),
	}); err != nil {
		if mysql.IsUniqueViolation(err) {
			return 0, DeclinedError{Message: declinedMsg}
		}
		return 0, err
	}
	return orderID, nil
}

func recordSwipeOperationCtx(ctx context.Context, op *Operation) error {
	var confirmedAt any
	if op.Kind == "extend" {
		confirmedAt = db.Raw("UTC_TIMESTAMP(3)")
	}
	if err := db.Table("card_operation").Insert(ctx, db.Values{
		"operation_id":    op.OperationID,
		"device_id":       op.DeviceID,
		"event_id":        op.EventID,
		"charge_order_id": op.ChargeOrderID,
		"card_id":         op.CardID,
		"kind":            op.Kind,
		"price_cents":     op.PriceCents,
		"minutes":         op.Minutes,
		"status":          op.Status,
		"confirmed_at":    confirmedAt,
	}); err != nil {
		if mysql.IsUniqueViolation(err) {
			return DeclinedError{Message: declinedMsg}
		}
		return err
	}
	return db.Table("charge_event_log").Insert(ctx, db.Values{
		"charge_order_id": op.ChargeOrderID,
		"event_id":        op.OperationID,
		"event":           fmt.Sprintf("card_%s_%s", op.Kind, op.Status),
		"actor":           "card",
		"detail":          fmt.Sprintf("card=%d cents=%d minutes=%d", op.CardID, op.PriceCents, op.Minutes),
		"occurred_at":     db.Raw("UTC_TIMESTAMP(3)"),
	})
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
func RunWorker(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client, scanners *diagnostics.Scanners) {
	if sqlDB == nil || gw == nil {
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
				return swipeRound(ctx, sqlDB, gw)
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

func swipeRound(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client) error {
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
		if err := deliverCardEvent(ctx, sqlDB, gw, item); err != nil {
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

func deliverCardEvent(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client, item cardEventDelivery) error {
	var reply cardGatewayReply
	if item.Response == "" {
		var ev cardGatewayEvent
		if err := json.Unmarshal([]byte(item.Payload), &ev); err != nil {
			return fmt.Errorf("刷卡载荷无法读取: %w", err)
		}
		if _, err := uuid.Parse(ev.EventID); err != nil || ev.EventID != item.EventKey || ev.DeviceID == "" || ev.Protocol != "dc589" {
			return errors.New("刷卡事件标识或协议不一致")
		}
		decided, err := decideCardEvent(ctx, sqlDB, gw, ev)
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

func decideCardEvent(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client, ev cardGatewayEvent) (cardGatewayReply, error) {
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
		op, err := ApplySwipe(ctx, sqlDB, gw, Swipe{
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

	bal, err := GetBalance(ctx, sqlDB, cardStr)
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
