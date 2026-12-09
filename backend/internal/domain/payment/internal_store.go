package payment

import (
	"context"
	"database/sql"
)

// SimulationIntentEntity 是内网模拟到账所需的充电支付意图字段；Cents 为应付金额（总额减优惠，单位分），
// Provider 为预支付参数记录的渠道名，无预支付记录或字段缺失时无效。
type SimulationIntentEntity struct {
	IntentID string
	OpenID   []byte
	Cents    int64
	Provider sql.NullString
}

// FindSimulationIntent 按商户单号读取充电支付意图及其预支付渠道；不存在时返回 sql.ErrNoRows。
func FindSimulationIntent(ctx context.Context, db *sql.DB, merchantOrderNo string) (SimulationIntentEntity, error) {
	var it SimulationIntentEntity
	err := db.QueryRowContext(
		ctx,
		`SELECT i.intent_id, i.openid, i.total_cents - i.discount_cents,
		 JSON_UNQUOTE(JSON_EXTRACT(p.params_json, '$.provider'))
		 FROM charge_payment_intent i LEFT JOIN charge_prepay p ON p.payment_order_id = i.payment_order_id
		 WHERE i.merchant_order_no = ?`,
		merchantOrderNo,
	).Scan(&it.IntentID, &it.OpenID, &it.Cents, &it.Provider)
	return it, err
}
