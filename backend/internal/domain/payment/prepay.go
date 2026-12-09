package payment

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"wattharbor/internal/integration/paychannel"
)

var (
	// ErrPrepayDisabled 表示支付渠道尚未配置。
	ErrPrepayDisabled = errors.New("支付渠道未配置")
	// ErrPrepayConflict 表示已冻结的预支付参数与当前支付渠道不一致。
	ErrPrepayConflict = errors.New("已保存的预支付参数与支付渠道不一致")
)

// PreparePrepay 在支付事务提交后请求支付渠道并按 payment_order_id 幂等冻结首次预付参数。
func PreparePrepay(ctx context.Context, db *sql.DB, provider *paychannel.Provider, paymentID uint64, req paychannel.PrepayRequest) (paychannel.PrepayReply, error) {
	if provider == nil {
		return paychannel.PrepayReply{}, ErrPrepayDisabled
	}
	if saved, ok, err := readSavedPrepay(ctx, db, paymentID); err != nil {
		return paychannel.PrepayReply{}, err
	} else if ok {
		if err := validatePrepayParams(saved, provider); err != nil {
			return paychannel.PrepayReply{}, err
		}
		return saved, nil
	}

	generated, chErr := provider.Prepay(ctx, req)
	if chErr != nil {
		if saved, ok, err := readSavedPrepay(ctx, db, paymentID); err == nil && ok {
			if err := validatePrepayParams(saved, provider); err != nil {
				return paychannel.PrepayReply{}, err
			}
			return saved, nil
		}
		return paychannel.PrepayReply{}, chErr
	}
	if err := validatePrepayParams(generated, provider); err != nil {
		return paychannel.PrepayReply{}, err
	}
	rawParams, err := json.Marshal(generated)
	if err != nil {
		return paychannel.PrepayReply{}, err
	}
	if _, err := db.ExecContext(
		ctx,
		"INSERT INTO charge_prepay (payment_order_id, params_json, prepay_id) VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE payment_order_id = payment_order_id",
		paymentID, string(rawParams), generated.PrepayID,
	); err != nil {
		return paychannel.PrepayReply{}, err
	}

	saved, ok, err := readSavedPrepay(ctx, db, paymentID)
	if err != nil {
		return paychannel.PrepayReply{}, err
	}
	if !ok {
		return paychannel.PrepayReply{}, ErrPrepayConflict
	}
	if err := validatePrepayParams(saved, provider); err != nil {
		return paychannel.PrepayReply{}, err
	}
	return saved, nil
}

func readSavedPrepay(ctx context.Context, db *sql.DB, paymentID uint64) (paychannel.PrepayReply, bool, error) {
	var raw string
	err := db.QueryRowContext(ctx, "SELECT params_json FROM charge_prepay WHERE payment_order_id = ?", paymentID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return paychannel.PrepayReply{}, false, nil
	}
	if err != nil {
		return paychannel.PrepayReply{}, false, err
	}
	var params paychannel.PrepayReply
	if err := json.Unmarshal([]byte(raw), &params); err != nil {
		return paychannel.PrepayReply{}, false, err
	}
	return params, true, nil
}

func validatePrepayParams(params paychannel.PrepayReply, provider *paychannel.Provider) error {
	if params.PrepayID == "" || len(params.PrepayID) > 128 ||
		(params.Provider != "simulation" && params.Provider != "wechat_direct") ||
		provider.Name() != params.Provider {
		return ErrPrepayConflict
	}
	return nil
}
