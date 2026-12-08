package payments

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"wattharbor/internal/core/dbtime"
	"wattharbor/internal/core/paymentchannel"
	"wattharbor/internal/core/snowflake"
	"wattharbor/internal/platform/mysql"
)

// RechargeInput 描述用户发起钱包充值下单的参数。
type RechargeInput struct {
	RequestID   string `json:"request_id"`
	AmountCents int64  `json:"amount_cents"`
}

// RechargeReply 描述钱包充值下单及幂等恢复响应。
type RechargeReply struct {
	RequestID       string                       `json:"request_id"`
	PaymentOrderID  uint64                       `json:"payment_order_id"`
	MerchantOrderNo string                       `json:"merchant_order_no"`
	AmountCents     int64                        `json:"amount_cents"`
	Status          string                       `json:"status"`
	CanPay          bool                         `json:"can_pay"`
	PaymentParams   *paymentchannel.PrepayParams `json:"payment_params,omitempty"`
}

type rechargePayment struct {
	id        uint64
	orderNo   string
	status    string
	expiresAt *time.Time
}

// CreateRecharge 在写事务中按用户、钱包顺序加锁登记充值申请并按支付单号准备渠道预支付参数。
func CreateRecharge(ctx context.Context, db *sql.DB, provider *paymentchannel.Provider, userID uint64, in RechargeInput) (RechargeReply, error) {
	pay, openid, err := reserveRechargePayment(ctx, db, userID, in)
	if err != nil {
		return RechargeReply{}, err
	}
	canPay := false
	var params *paymentchannel.PrepayParams
	now := time.Now().UTC()
	if pay.status == "initiated" && pay.expiresAt != nil && pay.expiresAt.After(now) {
		canPay = true
		p, err := PreparePrepay(ctx, db, provider, pay.id, paymentchannel.PrepayRequest{
			OrderNo:   pay.orderNo,
			OpenID:    openid,
			Cents:     in.AmountCents,
			ExpiresAt: *pay.expiresAt,
		})
		if err != nil {
			return RechargeReply{}, fmtPrepayErr{err: err}
		}
		params = &p
	}
	return RechargeReply{
		RequestID:       in.RequestID,
		PaymentOrderID:  pay.id,
		MerchantOrderNo: pay.orderNo,
		AmountCents:     in.AmountCents,
		Status:          pay.status,
		CanPay:          canPay,
		PaymentParams:   params,
	}, nil
}

func reserveRechargePayment(ctx context.Context, db *sql.DB, userID uint64, in RechargeInput) (rechargePayment, string, error) {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return rechargePayment{}, "", err
	}
	defer func() { _ = tx.Rollback() }()

	var openidBytes []byte
	var userStatus string
	err = tx.QueryRowContext(
		ctx,
		"SELECT openid, CAST(status AS CHAR) FROM `user` WHERE id = ? AND deleted_at IS NULL FOR UPDATE",
		userID,
	).Scan(&openidBytes, &userStatus)
	if errors.Is(err, sql.ErrNoRows) || userStatus != "active" || len(openidBytes) == 0 {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return rechargePayment{}, "", err
		}
		return rechargePayment{}, "", ErrConflict
	}
	openid := string(openidBytes)

	var walletStatus string
	err = tx.QueryRowContext(
		ctx,
		"SELECT CAST(status AS CHAR) FROM wallet_account WHERE user_id = ? AND deleted_at IS NULL FOR UPDATE",
		userID,
	).Scan(&walletStatus)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx, "INSERT INTO wallet_account (user_id, balance_cents, frozen_cents, status) VALUES (?, 0, 0, 'active')", userID); err != nil {
			return rechargePayment{}, "", err
		}
	} else if err != nil {
		return rechargePayment{}, "", err
	} else if walletStatus != "active" {
		return rechargePayment{}, "", ErrConflict
	}

	var priorUser uint64
	var priorCents int64
	var priorPay sql.NullInt64
	err = tx.QueryRowContext(
		ctx,
		"SELECT user_id, amount_cents, payment_order_id FROM wallet_recharge_request WHERE request_id = ?",
		in.RequestID,
	).Scan(&priorUser, &priorCents, &priorPay)
	var pay rechargePayment
	if err == nil {
		if priorUser != userID || priorCents != in.AmountCents || !priorPay.Valid {
			return rechargePayment{}, "", ErrConflict
		}
		pay, err = loadRechargePayment(ctx, tx, userID, priorCents, uint64(priorPay.Int64))
		if err != nil {
			return rechargePayment{}, "", err
		}
	} else if errors.Is(err, sql.ErrNoRows) {
		pay, err = newRechargePayment(ctx, tx, userID, in.AmountCents)
		if err != nil {
			return rechargePayment{}, "", err
		}
		reqBytes, err := json.Marshal(in)
		if err != nil {
			return rechargePayment{}, "", err
		}
		if _, err := tx.ExecContext(
			ctx,
			"INSERT INTO wallet_recharge_request (request_id, user_id, amount_cents, payment_order_id, request_json) VALUES (?, ?, ?, ?, ?)",
			in.RequestID, userID, in.AmountCents, pay.id, string(reqBytes),
		); err != nil {
			if mysql.IsUniqueViolation(err) {
				return rechargePayment{}, "", ErrConflict
			}
			return rechargePayment{}, "", err
		}
	} else {
		return rechargePayment{}, "", err
	}

	if err := tx.Commit(); err != nil {
		return rechargePayment{}, "", err
	}
	return pay, openid, nil
}

func loadRechargePayment(ctx context.Context, tx *sql.Tx, userID uint64, cents int64, payID uint64) (rechargePayment, error) {
	var p rechargePayment
	var exp sql.NullTime
	err := tx.QueryRowContext(
		ctx,
		`SELECT id, order_no, CAST(status AS CHAR) AS status, expired_at FROM payment_order
		 WHERE id = ? AND user_id = ? AND total_cents = ? AND biz_type = 'wallet_recharge' AND pay_method = 'wechat' AND deleted_at IS NULL LIMIT 1`,
		payID, userID, cents,
	).Scan(&p.id, &p.orderNo, &p.status, &exp)
	if err != nil {
		return rechargePayment{}, err
	}
	if exp.Valid {
		t := exp.Time.UTC()
		p.expiresAt = &t
	}
	return p, nil
}

func newRechargePayment(ctx context.Context, tx *sql.Tx, userID uint64, cents int64) (rechargePayment, error) {
	seq, err := snowflake.Next(ctx, tx)
	if err != nil {
		return rechargePayment{}, err
	}
	orderNo := "P" + formatUint64(seq)
	exp := time.Now().UTC().Add(30 * time.Minute)
	res, err := tx.ExecContext(
		ctx,
		`INSERT INTO payment_order (order_no, biz_type, biz_id, user_id, pay_method, total_cents, status, expired_at, created_month)
		 VALUES (?, 'wallet_recharge', 0, ?, 'wechat', ?, 'initiated', ?, UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)`,
		orderNo, userID, cents, dbtime.FormatMySQLParam(exp),
	)
	if err != nil {
		return rechargePayment{}, err
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return rechargePayment{}, err
	}
	return loadRechargePayment(ctx, tx, userID, cents, uint64(id64))
}
