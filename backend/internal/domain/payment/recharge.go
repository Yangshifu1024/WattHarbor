package payment

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/idgen"
	"wattharbor/internal/platform/mysql"
)

// RechargeRequest 描述用户发起钱包充值下单的参数。
type RechargeRequest struct {
	RequestID   string `json:"request_id"`
	AmountCents int64  `json:"amount_cents"`
}

// RechargeReply 描述钱包充值下单及幂等恢复响应。
type RechargeReply struct {
	RequestID       string                  `json:"request_id"`
	PaymentOrderID  uint64                  `json:"payment_order_id"`
	MerchantOrderNo string                  `json:"merchant_order_no"`
	AmountCents     int64                   `json:"amount_cents"`
	Status          string                  `json:"status"`
	CanPay          bool                    `json:"can_pay"`
	PaymentParams   *paychannel.PrepayReply `json:"payment_params,omitempty"`
}

type rechargePaymentEntity struct {
	ID        uint64       `db:"id"`
	OrderNo   string       `db:"order_no"`
	Status    string       `db:"status"`
	ExpiresAt sql.NullTime `db:"expired_at"`
}

type rechargeReserveEntity struct {
	pay       rechargePaymentEntity
	expiresAt *time.Time
	openid    string
}

type rechargeUserEntity struct {
	OpenID []byte `db:"openid"`
	Status string `db:"status"`
}

type priorRechargeReqEntity struct {
	UserID         uint64        `db:"user_id"`
	AmountCents    int64         `db:"amount_cents"`
	PaymentOrderID sql.NullInt64 `db:"payment_order_id"`
}

// CreateRecharge 在写事务中按用户、钱包顺序加锁登记充值申请并按支付单号准备渠道预支付参数。
func CreateRecharge(ctx context.Context, sqlDB *sql.DB, provider *paychannel.Provider, userID uint64, in RechargeRequest) (RechargeReply, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return RechargeReply{}, err
	}
	res, err := reserveRechargePaymentCtx(ctx, userID, in)
	if err != nil {
		return RechargeReply{}, err
	}
	canPay := false
	var params *paychannel.PrepayReply
	now := time.Now().UTC()
	if res.pay.Status == "initiated" && res.expiresAt != nil && res.expiresAt.After(now) {
		canPay = true
		p, err := PreparePrepay(ctx, sqlDB, provider, res.pay.ID, paychannel.PrepayRequest{
			OrderNo:   res.pay.OrderNo,
			OpenID:    res.openid,
			Cents:     in.AmountCents,
			ExpiresAt: *res.expiresAt,
		})
		if err != nil {
			return RechargeReply{}, fmtPrepayErr{err: err}
		}
		params = &p
	}
	return RechargeReply{
		RequestID:       in.RequestID,
		PaymentOrderID:  res.pay.ID,
		MerchantOrderNo: res.pay.OrderNo,
		AmountCents:     in.AmountCents,
		Status:          res.pay.Status,
		CanPay:          canPay,
		PaymentParams:   params,
	}, nil
}

func reserveRechargePaymentCtx(ctx context.Context, userID uint64, in RechargeRequest) (rechargeReserveEntity, error) {
	return db.TransactionValue(mysql.ReadCommitted(ctx), func(ctx context.Context) (rechargeReserveEntity, error) {
		user, err := db.Table("user").
			Select("openid").
			SelectRaw("CAST(status AS CHAR) AS status").
			WhereEq("id", userID).
			WhereNull("deleted_at").
			LockForUpdate().
			First[rechargeUserEntity](ctx)
		if db.IsNotFound(err) || (err == nil && (user.Status != "active" || len(user.OpenID) == 0)) {
			return rechargeReserveEntity{}, ErrConflict
		}
		if err != nil {
			return rechargeReserveEntity{}, err
		}
		openid := string(user.OpenID)

		walletStatus, err := db.Table("wallet_account").
			SelectRaw("CAST(status AS CHAR) AS status").
			WhereEq("user_id", userID).
			WhereNull("deleted_at").
			LockForUpdate().
			Value[string](ctx, "status")
		if db.IsNotFound(err) {
			if err := db.Table("wallet_account").Insert(ctx, db.Values{
				"user_id":       userID,
				"balance_cents": 0,
				"frozen_cents":  0,
				"status":        "active",
			}); err != nil {
				return rechargeReserveEntity{}, err
			}
		} else if err != nil {
			return rechargeReserveEntity{}, err
		} else if walletStatus != "active" {
			return rechargeReserveEntity{}, ErrConflict
		}

		prior, err := db.Table("wallet_recharge_request").
			Select("user_id", "amount_cents", "payment_order_id").
			WhereEq("request_id", in.RequestID).
			First[priorRechargeReqEntity](ctx)
		var pay rechargePaymentEntity
		if err == nil {
			if prior.UserID != userID || prior.AmountCents != in.AmountCents || !prior.PaymentOrderID.Valid {
				return rechargeReserveEntity{}, ErrConflict
			}
			pay, err = loadRechargePaymentCtx(ctx, userID, prior.AmountCents, uint64(prior.PaymentOrderID.Int64))
			if err != nil {
				return rechargeReserveEntity{}, err
			}
		} else if db.IsNotFound(err) {
			pay, err = newRechargePaymentCtx(ctx, userID, in.AmountCents)
			if err != nil {
				return rechargeReserveEntity{}, err
			}
			reqBytes, err := json.Marshal(in)
			if err != nil {
				return rechargeReserveEntity{}, err
			}
			if err := db.Table("wallet_recharge_request").Insert(ctx, db.Values{
				"request_id":       in.RequestID,
				"user_id":          userID,
				"amount_cents":     in.AmountCents,
				"payment_order_id": pay.ID,
				"request_json":     string(reqBytes),
			}); err != nil {
				if mysql.IsUniqueViolation(err) {
					return rechargeReserveEntity{}, ErrConflict
				}
				return rechargeReserveEntity{}, err
			}
		} else {
			return rechargeReserveEntity{}, err
		}

		var exp *time.Time
		if pay.ExpiresAt.Valid {
			t := pay.ExpiresAt.Time.UTC()
			exp = &t
		}
		return rechargeReserveEntity{pay: pay, expiresAt: exp, openid: openid}, nil
	})
}

func loadRechargePaymentCtx(ctx context.Context, userID uint64, cents int64, payID uint64) (rechargePaymentEntity, error) {
	return db.Table("payment_order").
		Select("id", "order_no").
		SelectRaw("CAST(status AS CHAR) AS status").
		Select("expired_at").
		WhereEq("id", payID).
		WhereEq("user_id", userID).
		WhereEq("total_cents", cents).
		WhereEq("biz_type", "wallet_recharge").
		WhereEq("pay_method", "wechat").
		WhereNull("deleted_at").
		First[rechargePaymentEntity](ctx)
}

func newRechargePaymentCtx(ctx context.Context, userID uint64, cents int64) (rechargePaymentEntity, error) {
	seq, err := idgen.NextCtx(ctx)
	if err != nil {
		return rechargePaymentEntity{}, err
	}
	orderNo := "P" + formatUint64(seq)
	exp := time.Now().UTC().Add(30 * time.Minute)
	id64, err := db.Table("payment_order").InsertGetID(ctx, db.Values{
		"order_no":    orderNo,
		"biz_type":    "wallet_recharge",
		"biz_id":      0,
		"user_id":     userID,
		"pay_method":  "wechat",
		"total_cents": cents,
		"status":      "initiated",
		"expired_at":  dbtime.FormatMySQLParam(exp),
	})
	if err != nil {
		return rechargePaymentEntity{}, err
	}
	return loadRechargePaymentCtx(ctx, userID, cents, uint64(id64))
}
