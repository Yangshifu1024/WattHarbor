package payment

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/mysql"
)

// RunMaintenance 在进程生命周期内分批释放过期意图，并对微信直连订单主动查单。
// 两个任务分别记录健康状态。每笔渠道请求在短领取事务提交后才发生。
func RunMaintenance(ctx context.Context, pool *sql.DB, provider *paychannel.Provider, scanners *diagnostics.Scanners) {
	ctx, err := mysql.EnsureContext(ctx, pool)
	if err != nil {
		slog.Error("支付巡检连接初始化失败", "error", err)
		return
	}
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := scanners.Run("expired payment intents", func() error { return sweepExpiredCtx(ctx) }); err != nil && ctx.Err() == nil {
				slog.Warn("清理过期意图失败", "error", err)
			}
			if provider.IsWechatDirect() {
				if err := scanners.Run("wechat payment recovery", func() error { return recoverDuePayments(ctx, pool, provider) }); err != nil && ctx.Err() == nil {
					slog.Warn("微信主动查单等待重试", "error", err)
				}
			}
		}
	}
}

func sweepExpiredCtx(ctx context.Context) error {
	return db.Transaction(mysql.ReadCommitted(ctx), func(ctx context.Context) error {
		ids, err := db.Table("charge_payment_intent").WhereEq("status", "initiated").WhereRaw("expires_at <= UTC_TIMESTAMP(3)").
			OrderBy("expires_at").OrderBy("intent_id").Limit(expiryBatchSize).Pluck[string](ctx, "intent_id")
		if err != nil {
			return err
		}
		return releaseExpiredIDsCtx(ctx, ids)
	})
}

type paymentQueryClient interface {
	QueryPayment(context.Context, string) (paychannel.PaymentQueryReply, error)
}

type recoveryPaymentEntity struct {
	ID      uint64 `db:"payment_order_id"`
	OrderNo string `db:"order_no"`
	Pending bool   `db:"pending"`
}

// recoverDuePayments 的条件更新在多个 Central 实例间领取同一预支付单；中途退出可在租期后恢复。
func recoverDuePayments(ctx context.Context, pool *sql.DB, channel paymentQueryClient) error {
	rows, err := db.Select[recoveryPaymentEntity](ctx, `SELECT c.payment_order_id,p.order_no,
		(p.status='initiated' AND p.pay_method='wechat' AND p.deleted_at IS NULL AND c.params_json->>'$.provider'='wechat_direct') AS pending
		FROM charge_prepay c JOIN payment_order p ON p.id=c.payment_order_id
		WHERE c.next_query_at <= UTC_TIMESTAMP(3) ORDER BY c.next_query_at,c.payment_order_id LIMIT 16`)
	if err != nil {
		return err
	}
	var batchErr error
	for _, r := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := recoverPayment(ctx, pool, channel, r)
		if err != nil {
			slog.Warn("支付单查单未完成", "payment_id", r.ID, "error", err)
			batchErr = err
		}
	}
	return batchErr
}

func recoverPayment(ctx context.Context, pool *sql.DB, channel paymentQueryClient, r recoveryPaymentEntity) error {
	// 延后领取时间，同时把长期未支付订单的重试频率降为每小时一次。
	affected, err := db.Exec(ctx, `UPDATE charge_prepay SET next_query_at=IF(created_at < UTC_TIMESTAMP(3) - INTERVAL 1 DAY,
		UTC_TIMESTAMP(3) + INTERVAL 1 HOUR,UTC_TIMESTAMP(3) + INTERVAL 2 MINUTE)
		WHERE payment_order_id=? AND next_query_at <= UTC_TIMESTAMP(3)`, r.ID)
	if err != nil {
		return err
	}
	n, err := affected.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	if r.Pending {
		result, err := channel.QueryPayment(ctx, r.OrderNo)
		if err != nil {
			return err
		}
		if result.Payment != nil {
			if result.Payment.OrderNo != r.OrderNo {
				return errors.New("渠道查单返回了其他订单")
			}
			// 与通知共用到账事务、交易号摘要及迟到付款退款处理。
			if _, err := ApplyVerifiedPayment(ctx, pool, *result.Payment); err != nil {
				return err
			}
		} else if !result.FinalUnpaid {
			return nil
		}
	}
	_, err = db.Table("charge_prepay").WhereEq("payment_order_id", r.ID).Update(ctx, db.Values{"next_query_at": nil})
	return err
}
