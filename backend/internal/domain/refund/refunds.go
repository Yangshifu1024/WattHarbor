// Package refund 实现自动与人工退款队列、渠道对账与提交、人工退款审核及退款视图。
package refund

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/domain/wallet"
	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/outbox"
)

var (
	// ErrConflict 表示退款单状态、支付单可退余额或渠道回执校验冲突。
	ErrConflict = errors.New("退款、渠道回执或支付不一致")
	// ErrUnsettled 表示实充已完成订单尚未生成费用回执，暂不可发起退款。
	ErrUnsettled = errors.New("充电费用尚未结算")
)

type refundIdentityEntity struct {
	number       string
	payment      uint64
	userID       uint64
	bizType      string
	bizID        uint64
	cents        int64
	insuranceFee int64
}

type refundEntity struct {
	id       uint64
	identity refundIdentityEntity
	policy   string
	status   string
	ready    bool
	attempts uint32
}

type refundRowDBEntity struct {
	RefundNo        string `db:"refund_no"`
	PaymentOrderID  uint64 `db:"payment_order_id"`
	UserID          uint64 `db:"user_id"`
	BizType         string `db:"biz_type"`
	BizID           uint64 `db:"biz_id"`
	RefundCents     int64  `db:"refund_cents"`
	InsuranceFee    int64  `db:"insurance_fee_cents"`
	ExecutionPolicy string `db:"policy"`
	Status          string `db:"status"`
	RetryCount      uint32 `db:"retry_count"`
	Ready           bool   `db:"ready"`
}

type paymentEntity struct {
	number      string
	userID      uint64
	bizID       uint64
	kind        string
	method      string
	transaction sql.NullString
	status      string
	total       int64
	paid        int64
	refunded    int64
}

type paymentRowDBEntity struct {
	OrderNo     string         `db:"order_no"`
	UserID      uint64         `db:"user_id"`
	BizID       uint64         `db:"biz_id"`
	BizType     string         `db:"biz_type"`
	PayMethod   string         `db:"pay_method"`
	Transaction sql.NullString `db:"wechat_transaction_id"`
	Status      string         `db:"status"`
	TotalCents  int64          `db:"total_cents"`
	PaidCents   int64          `db:"paid_cents"`
	Refunded    int64          `db:"refunded_cents"`
}

type walletRefundPartEntity struct {
	WalletAccountID uint64 `db:"wallet_account_id"`
	AmountCents     int64  `db:"amount_cents"`
	Settled         bool   `db:"settled"`
}

type claimEntity struct {
	refund    refundEntity
	request   paychannel.RefundRequest
	queryOnly bool // 已有渠道尝试但仍待入账，只能查询历史结果。
}

// Worker 执行待处理自动退款批次并与支付渠道对齐终态。
type Worker struct {
	db       *sql.DB
	provider *paychannel.Provider
}

// NewWorker 构造渠道退款执行器（provider 为 nil 时处于禁用空转状态）。
func NewWorker(db *sql.DB, provider *paychannel.Provider) *Worker {
	return &Worker{db: db, provider: provider}
}

// Enabled 返回是否配置了可用的退款执行渠道。
func (w *Worker) Enabled() bool {
	return w != nil && w.provider != nil
}

// Run 按秒定时扫描待执行退款，直至上下文取消并更新诊断快照。
func (w *Worker) Run(ctx context.Context, scanners *diagnostics.Scanners) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if ctx.Err() != nil {
			return
		}
		runOnce := func() error {
			_, err := w.Batch(ctx)
			return err
		}
		var err error
		if scanners != nil {
			err = scanners.Run("refund dispatch", runOnce)
		} else {
			err = runOnce()
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			slog.Warn("退款批次等待重试", "error", err)
		}
	}
}

// Batch 在 20 秒时间预算内领取最多 20 条到期自动退款并执行渠道提交或对账。
func (w *Worker) Batch(ctx context.Context) (int, error) {
	if !w.Enabled() {
		return 0, nil
	}
	batchCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	batchCtx, err := mysql.EnsureContext(batchCtx, w.db)
	if err != nil {
		return 0, fmt.Errorf("读取待执行退款: %w", err)
	}

	ids, err := dueRefundIDsCtx(batchCtx)
	if err != nil {
		return 0, fmt.Errorf("读取待执行退款: %w", err)
	}
	completed := 0
	var firstErr error
	for _, id := range ids {
		if batchCtx.Err() != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("退款批次超时: %w", batchCtx.Err())
			}
			break
		}
		processed, err := w.executeOne(batchCtx, id)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if processed {
			completed++
		}
	}
	return completed, firstErr
}

func (w *Worker) executeOne(ctx context.Context, id uint64) (bool, error) {
	c, ok, err := claimRefundCtx(ctx, id, w.provider.Name())
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			const reason = "退款关联数据缺失，保留退款号等待核查"
			return false, errors.Join(errors.New(reason), deferRefundCtx(ctx, id, reason))
		}
		if errors.Is(err, ErrConflict) {
			err = errors.Join(err, deferRefundCtx(ctx, id, "退款领取条件冲突，等待重新核对"))
		}
		return false, err
	}
	if !ok {
		return false, nil
	}

	attemptCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	receipt, err := w.provider.QueryRefund(attemptCtx, c.request)
	if err != nil {
		_ = markUnknownOutcomeCtx(ctx, id)
		return false, err
	}
	if receipt == nil {
		if c.queryOnly {
			return false, nil
		}
		created, err := w.provider.CreateRefund(attemptCtx, c.request)
		if err != nil {
			_ = markUnknownOutcomeCtx(ctx, id)
			return false, err
		}
		receipt = &created
	}
	if err := applyReceiptCtx(ctx, c, *receipt); err != nil {
		return false, err
	}
	return true, nil
}

func dueRefundIDsCtx(ctx context.Context) ([]uint64, error) {
	return db.Table("refund_record").
		WhereEq("execution_policy", "automatic").
		WhereIn("biz_type", []string{"charge", "wallet_recharge"}).
		WhereIn("status", []string{"pending", "processing"}).
		WhereRaw("next_attempt_at <= UTC_TIMESTAMP(3)").
		WhereNull("deleted_at").
		OrderBy("next_attempt_at").
		OrderBy("id").
		Limit(20).
		Pluck[uint64](ctx, "id")
}

func deferRefundCtx(ctx context.Context, id uint64, reason string) error {
	_, err := db.Table("refund_record").
		WhereEq("id", id).
		WhereEq("execution_policy", "automatic").
		WhereIn("status", []string{"pending", "processing"}).
		WhereNull("deleted_at").
		WhereRaw("next_attempt_at <= UTC_TIMESTAMP(3)").
		Update(ctx, db.Values{
			"next_attempt_at": db.Raw("UTC_TIMESTAMP(3) + INTERVAL 1 MINUTE"),
			"failure_reason":  reason,
		})
	return err
}

func markUnknownOutcomeCtx(ctx context.Context, id uint64) error {
	_, err := db.Table("refund_record").
		WhereEq("id", id).
		WhereEq("status", "processing").
		Update(ctx, db.Values{
			"failure_reason": "provider result unknown; query scheduled",
		})
	return err
}

func loadRefundRowCtx(ctx context.Context, id uint64, lock bool) (refundEntity, error) {
	// 退款没有软删入口。锁定读取仍排除 deleted_at，与到期扫描和未锁定读取一致，
	// 避免以后补上删除后，领取、确认或关单仍处理该行。
	q := db.Table("refund_record").
		Select("refund_no", "payment_order_id", "user_id").
		SelectRaw("CAST(biz_type AS CHAR) AS biz_type").
		Select("biz_id", "refund_cents", "insurance_fee_cents").
		SelectRaw("CAST(execution_policy AS CHAR) AS policy, CAST(status AS CHAR) AS status").
		Select("retry_count").
		SelectRaw("next_attempt_at <= UTC_TIMESTAMP(3) AS ready").
		WhereEq("id", id).
		WhereNull("deleted_at")
	if lock {
		q = q.LockForUpdate()
	}
	row, err := q.First[refundRowDBEntity](ctx)
	if err != nil {
		return refundEntity{}, err
	}
	return refundEntity{
		id: id,
		identity: refundIdentityEntity{
			number:       row.RefundNo,
			payment:      row.PaymentOrderID,
			userID:       row.UserID,
			bizType:      row.BizType,
			bizID:        row.BizID,
			cents:        row.RefundCents,
			insuranceFee: row.InsuranceFee,
		},
		policy:   row.ExecutionPolicy,
		status:   row.Status,
		ready:    row.Ready,
		attempts: row.RetryCount,
	}, nil
}

func loadPaymentRowCtx(ctx context.Context, id uint64, includeDeleted bool) (paymentEntity, error) {
	q := db.Table("payment_order").
		Select("order_no", "user_id", "biz_id").
		SelectRaw("CAST(biz_type AS CHAR) AS biz_type, CAST(pay_method AS CHAR) AS pay_method").
		Select("wechat_transaction_id").
		SelectRaw("CAST(status AS CHAR) AS status").
		Select("total_cents", "paid_cents", "refunded_cents").
		WhereEq("id", id)
	if !includeDeleted {
		q = q.WhereNull("deleted_at")
	}
	row, err := q.LockForUpdate().First[paymentRowDBEntity](ctx)
	if err != nil {
		return paymentEntity{}, err
	}
	return paymentEntity{
		number:      row.OrderNo,
		userID:      row.UserID,
		bizID:       row.BizID,
		kind:        row.BizType,
		method:      row.PayMethod,
		transaction: row.Transaction,
		status:      row.Status,
		total:       row.TotalCents,
		paid:        row.PaidCents,
		refunded:    row.Refunded,
	}, nil
}

func lockRefundWalletCtx(ctx context.Context, ref refundEntity) (*wallet.LockedWallet, error) {
	if ref.identity.bizType != "wallet_recharge" {
		return nil, nil
	}
	part, err := db.Table("wallet_refund_part").
		Select("wallet_account_id", "amount_cents").
		WhereEq("refund_record_id", ref.id).
		First[walletRefundPartEntity](ctx)
	if err != nil {
		return nil, err
	}
	w, err := wallet.LockCtx(ctx, ref.identity.userID)
	if err != nil {
		return nil, err
	}
	if part.AmountCents != ref.identity.cents || part.WalletAccountID != w.ID {
		return nil, ErrConflict
	}
	return w, nil
}

func claimRefundCtx(ctx context.Context, id uint64, providerName string) (claimEntity, bool, error) {
	type claimResEntity struct {
		c  claimEntity
		ok bool
	}
	res, err := db.TransactionValue(mysql.ReadCommitted(ctx), func(ctx context.Context) (claimResEntity, error) {
		initial, err := loadRefundRowCtx(ctx, id, false)
		if err != nil {
			return claimResEntity{}, err
		}
		w, err := lockRefundWalletCtx(ctx, initial)
		if err != nil {
			return claimResEntity{}, err
		}
		pay, payErr := loadPaymentRowCtx(ctx, initial.identity.payment, false)
		if payErr != nil && !db.IsNotFound(payErr) {
			return claimResEntity{}, payErr
		}
		// 与计费入账共用支付单、订单、退款行的顺序。未入账时只推迟下一次检查。
		settlementErr := requireSettlementCtx(ctx, initial)
		if settlementErr != nil && !errors.Is(settlementErr, ErrUnsettled) {
			return claimResEntity{}, settlementErr
		}
		ref, err := loadRefundRowCtx(ctx, id, true)
		if err != nil {
			return claimResEntity{}, err
		}
		if ref.status == "success" || !ref.ready {
			return claimResEntity{}, nil
		}
		if initial.identity != ref.identity ||
			ref.policy != "automatic" ||
			(ref.status != "pending" && ref.status != "processing") ||
			(ref.identity.bizType != "charge" && ref.identity.bizType != "wallet_recharge") {
			return claimResEntity{}, ErrConflict
		}
		if payErr != nil {
			// 渠道未受理过的充值退款可以原子释放预占。已经尝试的退款保留原编号和预占。
			if w == nil || ref.status != "pending" || ref.attempts != 0 {
				return claimResEntity{}, payErr
			}
			if err := finishRefundWalletCtx(ctx, ref, w, false); err != nil {
				return claimResEntity{}, err
			}
			_, err := db.Table("refund_record").WhereEq("id", ref.id).Update(ctx, db.Values{
				"status": "failed", "failure_reason": "原充值支付单缺失，已释放钱包退款预占",
			})
			return claimResEntity{}, err
		}
		if (pay.status != "paid" && pay.status != "partial_refunded") || !validPaymentForRefund(pay, ref.identity) {
			return claimResEntity{}, ErrConflict
		}
		if !pay.transaction.Valid || pay.transaction.String == "" ||
			strings.HasPrefix(pay.transaction.String, "SIM") != (providerName == "simulation") {
			return claimResEntity{}, ErrConflict
		}
		if ref.identity.bizType == "charge" {
			savedProvider, err := db.SelectOne[sql.NullString](
				ctx,
				"SELECT JSON_UNQUOTE(JSON_EXTRACT(params_json, '$.provider')) FROM charge_prepay WHERE payment_order_id = ? LIMIT 1",
				ref.identity.payment,
			)
			if err != nil {
				return claimResEntity{}, err
			}
			if !savedProvider.Valid || savedProvider.String != providerName {
				return claimResEntity{}, ErrConflict
			}
		}
		reserved, err := sumReservedRefundsCtx(ctx, ref.identity.payment, &id)
		if err != nil {
			return claimResEntity{}, err
		}
		if reserved > pay.paid-pay.refunded-ref.identity.cents {
			return claimResEntity{}, ErrConflict
		}
		req := paychannel.RefundRequest{
			RefundNo:        ref.identity.number,
			MerchantOrderNo: pay.number,
			TransactionID:   pay.transaction.String,
			TotalCents:      pay.total,
			RefundCents:     ref.identity.cents,
		}
		if errors.Is(settlementErr, ErrUnsettled) {
			rows, err := db.Table("refund_record").WhereEq("id", id).Update(ctx, db.Values{
				"next_attempt_at": db.Raw("UTC_TIMESTAMP(3) + INTERVAL 1 MINUTE"),
				"failure_reason":  "充电费用尚未结算，保留原退款号等待费用回执",
			})
			if err != nil {
				return claimResEntity{}, err
			}
			if rows != 1 {
				return claimResEntity{}, ErrConflict
			}
			if ref.status == "processing" || ref.attempts > 0 {
				return claimResEntity{c: claimEntity{refund: ref, request: req, queryOnly: true}, ok: true}, nil
			}
			return claimResEntity{}, nil
		}
		shift := min(ref.attempts, 7)
		backoff := uint32(30) << shift
		if _, err := db.Table("refund_record").WhereEq("id", id).Update(ctx, db.Values{
			"status":          "processing",
			"retry_count":     db.Raw("retry_count + 1"),
			"next_attempt_at": db.Raw("UTC_TIMESTAMP(3) + INTERVAL ? SECOND", backoff),
		}); err != nil {
			return claimResEntity{}, err
		}
		return claimResEntity{c: claimEntity{refund: ref, request: req}, ok: true}, nil
	})
	return res.c, res.ok, err
}

func validPaymentForRefund(pay paymentEntity, ref refundIdentityEntity) bool {
	return pay.userID == ref.userID &&
		pay.bizID == ref.bizID &&
		pay.kind == ref.bizType &&
		pay.method == "wechat" &&
		pay.paid == pay.total &&
		pay.paid > 0 &&
		pay.refunded >= 0 &&
		pay.refunded <= pay.paid &&
		ref.cents > 0 &&
		ref.cents <= pay.paid-pay.refunded
}

func sumAmountsChecked(amounts []int64) (int64, error) {
	var sum int64
	for _, c := range amounts {
		if c <= 0 {
			return 0, ErrConflict
		}
		next := sum + c
		if next < sum {
			return 0, ErrConflict
		}
		sum = next
	}
	return sum, nil
}

func sumReservedRefundsCtx(ctx context.Context, paymentID uint64, excluding *uint64) (int64, error) {
	q := db.Table("refund_record").
		WhereIn("status", []string{"pending", "processing"}).
		WhereNull("deleted_at").
		WhereEq("payment_order_id", paymentID)
	if excluding != nil {
		q = q.WhereNe("id", *excluding)
	}
	amounts, err := q.LockForUpdate().Pluck[int64](ctx, "refund_cents")
	if err != nil {
		return 0, err
	}
	return sumAmountsChecked(amounts)
}

// InvoiceFundingEntity 描述开票锁定支付单时的实付净额以及退保在途/已退金额。
type InvoiceFundingEntity struct {
	NetPaidCents           int64
	HasPendingInsurance    bool
	RefundedInsuranceCents int64
}

type invoiceRefundRowEntity struct {
	RefundCents       int64  `db:"refund_cents"`
	InsuranceFeeCents int64  `db:"insurance_fee_cents"`
	Status            string `db:"status"`
}

// LockChargeNetPaidCtx 在调用方事务内锁定归属一致的支付单并返回扣除成功及在途退款的实付净额（分）。
// 调用方在加锁充电订单前取得该锁，与结算和退款使用同一支付单加锁顺序。
func LockChargeNetPaidCtx(ctx context.Context, paymentID, orderID, userID uint64) (int64, error) {
	funding, err := LockChargeInvoiceFundingCtx(ctx, paymentID, orderID, userID)
	if err != nil {
		return 0, err
	}
	return funding.NetPaidCents, nil
}

// LockChargeInvoiceFundingCtx 在调用方事务内锁定支付单并返回开票所需的实付净额、在途退保标记及已成功退保额。
func LockChargeInvoiceFundingCtx(ctx context.Context, paymentID, orderID, userID uint64) (InvoiceFundingEntity, error) {
	pay, err := loadPaymentRowCtx(ctx, paymentID, false)
	if err != nil {
		return InvoiceFundingEntity{}, err
	}
	if pay.kind != "charge" || pay.bizID != orderID || pay.userID != userID {
		return InvoiceFundingEntity{}, sql.ErrNoRows
	}
	rows, err := db.Table("refund_record").
		Select("refund_cents", "insurance_fee_cents").
		SelectRaw("CAST(status AS CHAR) AS status").
		WhereEq("payment_order_id", paymentID).
		WhereIn("status", []string{"pending", "processing", "success"}).
		WhereNull("deleted_at").
		LockForUpdate().
		Get[invoiceRefundRowEntity](ctx)
	if err != nil {
		return InvoiceFundingEntity{}, err
	}
	var res InvoiceFundingEntity
	var reserved int64
	for _, r := range rows {
		if r.Status == "pending" || r.Status == "processing" {
			if r.RefundCents <= 0 {
				return InvoiceFundingEntity{}, ErrConflict
			}
			next := reserved + r.RefundCents
			if next < reserved {
				return InvoiceFundingEntity{}, ErrConflict
			}
			reserved = next
			if r.InsuranceFeeCents > 0 {
				res.HasPendingInsurance = true
			}
		} else if r.Status == "success" && r.InsuranceFeeCents > 0 {
			res.RefundedInsuranceCents += r.InsuranceFeeCents
		}
	}
	if pay.status == "paid" || pay.status == "partial_refunded" {
		res.NetPaidCents = max(pay.paid-pay.refunded-reserved, 0)
	}
	return res, nil
}

func lockedOrderSettlementCtx(ctx context.Context, orderID uint64, bizStatus string, started bool) error {
	if started && bizStatus == "completed" {
		_, err := db.Table("charge_fee_receipt").
			WhereEq("charge_order_id", orderID).
			SharedLock().
			Value[uint64](ctx, "charge_order_id")
		if db.IsNotFound(err) {
			return ErrUnsettled
		}
		return err
	}
	return nil
}

// requireSettlementCtx 在已持有支付单锁时核对正式费用回执。
func requireSettlementCtx(ctx context.Context, ref refundEntity) error {
	if ref.identity.bizType != "charge" || ref.identity.bizID == 0 {
		return nil
	}
	ord, err := db.Table("charge_order").
		SelectRaw("CAST(business_status AS CHAR) AS business_status").
		Select("started_at", "insurance_fee_cents").
		WhereEq("id", ref.identity.bizID).
		WhereNull("deleted_at").
		SharedLock().
		First[chargeSettlementRowEntity](ctx)
	if db.IsNotFound(err) {
		// 缺少订单时继续保留原退款身份。已尝试的渠道结果仍允许查询。
		return ErrUnsettled
	}
	if err != nil {
		return err
	}
	if ref.identity.insuranceFee > 0 {
		isStartFailureRefund := ref.policy == "automatic" && !ord.StartedAt.Valid && ord.BusinessStatus == "failed"
		if !isStartFailureRefund && (!ord.StartedAt.Valid || ord.BusinessStatus != "completed" || ord.InsuranceFeeCents <= 0) {
			return ErrUnsettled
		}
	}
	return lockedOrderSettlementCtx(ctx, ref.identity.bizID, ord.BusinessStatus, ord.StartedAt.Valid)
}

func applyReceiptCtx(ctx context.Context, c claimEntity, receipt paychannel.RefundReceipt) error {
	if receipt.Original != c.request || receipt.RefundID == "" || len(receipt.RefundID) > 64 {
		return ErrConflict
	}
	switch receipt.Status {
	case "PROCESSING":
		return nil
	case "ABNORMAL":
		_, err := db.Table("refund_record").
			WhereEq("id", c.refund.id).
			WhereEq("status", "processing").
			Update(ctx, db.Values{
				"wechat_refund_id": receipt.RefundID,
				"failure_reason":   "渠道退款异常，需在商户平台核实；资金保持预占",
			})
		return err
	case "CLOSED":
		return closeChannelRefundCtx(ctx, c.refund, receipt.RefundID)
	case "SUCCESS":
		if receipt.SuccessAt == nil {
			return ErrConflict
		}
		return confirmChannelRefundCtx(ctx, c, receipt.RefundID, *receipt.SuccessAt)
	default:
		return ErrConflict
	}
}

func closeChannelRefundCtx(ctx context.Context, original refundEntity, providerRefundID string) error {
	return db.Transaction(mysql.ReadCommitted(ctx), func(ctx context.Context) error {
		w, err := lockRefundWalletCtx(ctx, original)
		if err != nil {
			return err
		}
		ref, err := loadRefundRowCtx(ctx, original.id, true)
		if err != nil {
			return err
		}
		if ref.identity != original.identity {
			return ErrConflict
		}
		if ref.status == "failed" {
			return nil
		}
		if ref.status != "processing" {
			return ErrConflict
		}
		if err := finishRefundWalletCtx(ctx, ref, w, false); err != nil {
			return err
		}
		_, err = db.Table("refund_record").WhereEq("id", ref.id).Update(ctx, db.Values{
			"status":           "failed",
			"wechat_refund_id": providerRefundID,
			"failure_reason":   "provider refund CLOSED",
		})
		return err
	})
}

func finishRefundWalletCtx(ctx context.Context, ref refundEntity, w *wallet.LockedWallet, succeeded bool) error {
	if w == nil {
		return nil
	}
	part, err := db.Table("wallet_refund_part").
		Select("wallet_account_id", "amount_cents", "settled").
		WhereEq("refund_record_id", ref.id).
		LockForUpdate().
		First[walletRefundPartEntity](ctx)
	if err != nil {
		return err
	}
	if part.Settled || part.WalletAccountID != w.ID || part.AmountCents != ref.identity.cents {
		return ErrConflict
	}
	sucNo := ""
	if succeeded {
		sucNo = ref.identity.number
	}
	if err := w.FinishChannelRefundCtx(ctx, part.AmountCents, sucNo); err != nil {
		return err
	}
	_, err = db.Table("wallet_refund_part").WhereEq("refund_record_id", ref.id).Update(ctx, db.Values{
		"settled": true,
	})
	return err
}

func confirmChannelRefundCtx(ctx context.Context, c claimEntity, providerRefundID string, at time.Time) error {
	return db.Transaction(mysql.ReadCommitted(ctx), func(ctx context.Context) error {
		w, err := lockRefundWalletCtx(ctx, c.refund)
		if err != nil {
			return err
		}
		pay, err := loadPaymentRowCtx(ctx, c.refund.identity.payment, true)
		if err != nil {
			return err
		}
		ref, err := loadRefundRowCtx(ctx, c.refund.id, true)
		if err != nil {
			return err
		}
		if ref.identity != c.refund.identity {
			return ErrConflict
		}

		savedRefundID, err := db.Table("refund_success_receipt").
			WhereEq("refund_record_id", ref.id).
			LockForUpdate().
			Value[string](ctx, "wechat_refund_id")
		if err == nil {
			if ref.status == "success" && savedRefundID == providerRefundID {
				return nil
			}
			return ErrConflict
		} else if !db.IsNotFound(err) {
			return err
		}

		if ref.status != "processing" ||
			!validPaymentForRefund(pay, ref.identity) ||
			pay.total != c.request.TotalCents ||
			pay.number != c.request.MerchantOrderNo ||
			!pay.transaction.Valid || pay.transaction.String != c.request.TransactionID {
			return ErrConflict
		}

		if err := db.Table("refund_success_receipt").Insert(ctx, db.Values{
			"refund_record_id": ref.id,
			"wechat_refund_id": providerRefundID,
		}); err != nil {
			return err
		}
		refunded := pay.refunded + ref.identity.cents
		status := "partial_refunded"
		if refunded == pay.paid {
			status = "refunded"
		}
		if _, err := db.Table("payment_order").WhereEq("id", ref.identity.payment).Update(ctx, db.Values{
			"refunded_cents": refunded,
			"status":         status,
		}); err != nil {
			return err
		}
		if _, err := db.Table("refund_record").WhereEq("id", ref.id).Update(ctx, db.Values{
			"status":           "success",
			"wechat_refund_id": providerRefundID,
			"completed_at":     dbtime.FormatMySQLParam(at.UTC()),
			"failure_reason":   nil,
		}); err != nil {
			return err
		}
		if err := finishRefundWalletCtx(ctx, ref, w, true); err != nil {
			return err
		}
		// 订单业务履约状态（business_status）与支付资金状态（payment_status）严格正交：
		// 任何自动或人工退款仅同步 payment_status，绝不改写 business_status；
		// payment_status 不设 refunding 枚举，在途退款进度由查询层根据 refund_record 实时派生。
		if ref.identity.bizType == "charge" {
			if _, err := db.Table("charge_order").
				WhereEq("id", ref.identity.bizID).
				WhereEq("payment_order_id", ref.identity.payment).
				WhereEq("user_id", ref.identity.userID).
				Update(ctx, db.Values{"payment_status": status}); err != nil {
				return err
			}
			// 签发账单与渠道确认先锁同一支付单。已签发时同步累计退款，后签发时读取新累计额。
			if _, err := db.Table("charge_bill").
				WhereEq("charge_order_id", ref.identity.bizID).
				WhereEq("payment_order_id", ref.identity.payment).
				WhereEq("user_id", ref.identity.userID).
				Update(ctx, db.Values{"refund_cents": refunded}); err != nil {
				return err
			}
		}
		sum := sha256.Sum256([]byte("refund-success:" + ref.identity.number))
		evID := "RS" + hex.EncodeToString(sum[:16])
		return outbox.EnqueueCtx(ctx, evID, "refund_succeeded_stream", map[string]any{
			"event_id":           evID,
			"refund_no":          ref.identity.number,
			"payment_order_id":   ref.identity.payment,
			"charge_order_id":    ref.identity.bizID,
			"user_id":            ref.identity.userID,
			"refund_cents":       ref.identity.cents,
			"provider_refund_id": providerRefundID,
		})
	})
}
