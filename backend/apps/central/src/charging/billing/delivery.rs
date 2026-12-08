//! 核对冻结费用，原子入账、记差额退款、发活动券并确认投递。

use anyhow::{Context, Result};
use backend_infra::mysql::begin_read_committed;
use serde::Deserialize;
use serde_json::{Value, json};
use sqlx::{MySql, MySqlPool, Row, Transaction, types::Json};
use time::PrimitiveDateTime;

use super::{Error, calculation_number, event_id_for, source, utc_now};
use crate::{
    charging::{
        funding::{self, Refund},
        lifecycle,
        pricing::Fee,
    },
    marketing, outbox, wallet,
};

#[derive(Deserialize)]
struct Frozen {
    calculation_no: String,
    source: Value,
    #[serde(flatten)]
    fee: Fee,
}

struct Payment {
    id: u64,
    balance: bool,
    paid: i64,
    refunded: i64,
}

/// 投递失败保留原载荷和编号，其他到期订单仍可入账。
pub(super) async fn run(pool: &MySqlPool) -> (usize, Result<()>) {
    let rows: Result<Vec<u64>, _> = sqlx::query_scalar(
        "SELECT charge_order_id FROM fee_delivery WHERE delivered = FALSE AND scheduled_at <= UTC_TIMESTAMP(3) \
         ORDER BY scheduled_at, charge_order_id LIMIT 50",
    ).fetch_all(pool).await;
    let ids = match rows {
        Ok(ids) => ids,
        Err(error) => return (0, Err(error).context("读取待入账费用")),
    };
    let mut completed = 0;
    let mut first = None;
    for id in ids {
        match apply(pool, id).await {
            Ok(written) => completed += usize::from(written),
            Err(error) => {
                first.get_or_insert_with(|| anyhow::Error::new(error).context("费用入账等待重试"));
                let deferred = sqlx::query(
                    "UPDATE fee_delivery SET attempts = attempts + 1, scheduled_at = UTC_TIMESTAMP(3) + INTERVAL 1 MINUTE \
                     WHERE charge_order_id = ? AND delivered = FALSE AND scheduled_at <= UTC_TIMESTAMP(3)",
                ).bind(id).execute(pool).await;
                if let Err(error) = deferred {
                    tracing::warn!(charge_order_id = id, %error, "费用投递退避未保存");
                }
            }
        }
    }
    (completed, first.map_or(Ok(()), Err))
}

async fn apply(pool: &MySqlPool, id: u64) -> Result<bool, Error> {
    let (order_no, user, payment_id, method): (String, u64, u64, String) = sqlx::query_as(
        "SELECT c.order_no, c.user_id, p.id, CAST(p.pay_method AS CHAR) \
         FROM charge_order c JOIN payment_order p ON c.payment_order_id = p.id \
         WHERE c.id = ? AND c.deleted_at IS NULL AND p.deleted_at IS NULL LIMIT 1",
    )
    .bind(id)
    .fetch_one(pool)
    .await?;
    let mut tx = begin_read_committed(pool).await?;
    // 余额始终先锁钱包，再锁支付和订单。渠道退款只持有资金表及订单锁。
    let mut wallet = if method == "balance" {
        Some(wallet::lock(&mut tx, user).await?)
    } else {
        None
    };
    let payment = lock_payment(&mut tx, payment_id, id, user, &method).await?;
    let order = lifecycle::lock_order(&mut tx, id, &order_no)
        .await?
        .ok_or(Error::Conflict)?;
    if order.payment != Some(payment.id) || order.user != user {
        return Err(Error::Conflict);
    }
    let existing: Option<Json<Value>> = sqlx::query_scalar(
        "SELECT result_json FROM charge_fee_receipt WHERE charge_order_id = ? FOR UPDATE",
    )
    .bind(id)
    .fetch_optional(&mut *tx)
    .await?;
    let job: Option<String> = sqlx::query_scalar(
        "SELECT CAST(status AS CHAR) FROM charge_billing_job WHERE charge_order_id = ? FOR UPDATE",
    )
    .bind(id)
    .fetch_optional(&mut *tx)
    .await?;
    let (Json(payload), delivered): (Json<Value>, bool) = sqlx::query_as(
        "SELECT payload_json, delivered FROM fee_delivery WHERE charge_order_id = ? FOR UPDATE",
    )
    .bind(id)
    .fetch_one(&mut *tx)
    .await?;
    if delivered {
        return Ok(false);
    }
    let frozen: Frozen = serde_json::from_value(payload.clone())?;
    let source = source::read(&mut tx, id).await?;
    if frozen.calculation_no != calculation_number(&source.order_no, id)
        || frozen.source != serde_json::to_value(&source)?
        || frozen.fee != source.fee()?
    {
        return Err(Error::Conflict);
    }
    if let Some(Json(previous)) = existing {
        if previous != payload {
            return Err(Error::Conflict);
        }
    } else {
        // 订单优惠在支付时冻结。用户应付现金是标价费用减去折扣，且不为负。
        let discount: i64 =
            sqlx::query_scalar("SELECT discount_cents FROM charge_order WHERE id = ?")
                .bind(id)
                .fetch_one(&mut *tx)
                .await?;
        let surplus = cash_refund(
            payment.paid,
            payment.refunded,
            frozen.fee.total_cents,
            discount,
        )?;
        if job.as_deref() == Some("manual_review") {
            return Err(Error::Conflict);
        }
        let now = utc_now();
        sqlx::query(
            "INSERT INTO charge_fee_receipt (charge_order_id, calculation_no, result_json, shortfall_cents) \
             VALUES (?, ?, ?, 0)",
        ).bind(id).bind(&frozen.calculation_no).bind(Json(&payload)).execute(&mut *tx).await?;
        sqlx::query("UPDATE charge_order SET electric_cents = ?, service_cents = ?, total_cents = ? WHERE id = ?")
            .bind(frozen.fee.electric_cents).bind(frozen.fee.service_cents).bind(frozen.fee.total_cents)
            .bind(id).execute(&mut *tx).await?;
        let event_key = format!("order:{order_no}");
        for trigger in ["threshold_redeem", "holiday"] {
            marketing::grant_for(
                &mut tx,
                trigger,
                user,
                &event_key,
                frozen.fee.total_cents,
                now,
            )
            .await?;
        }
        refund_surplus(
            &mut tx,
            &source,
            &frozen,
            &payment,
            surplus,
            wallet.as_mut(),
        )
        .await?;
        settled(&mut tx, &source, &frozen, surplus, now).await?;
    }
    sqlx::query("UPDATE charge_billing_job SET status = 'done', last_error = NULL WHERE charge_order_id = ?")
        .bind(id).execute(&mut *tx).await?;
    sqlx::query("UPDATE fee_delivery SET delivered = TRUE, delivered_at = UTC_TIMESTAMP(3) WHERE charge_order_id = ?")
        .bind(id).execute(&mut *tx).await?;
    sqlx::query("UPDATE manual_fee_review SET status = 'resolved', resolved_at = UTC_TIMESTAMP(3) WHERE charge_order_id = ? AND status = 'pending'")
        .bind(id).execute(&mut *tx).await?;
    tx.commit().await?;
    Ok(true)
}

async fn lock_payment(
    tx: &mut Transaction<'_, MySql>,
    payment: u64,
    order: u64,
    user: u64,
    method: &str,
) -> Result<Payment, Error> {
    let row = sqlx::query(
        "SELECT total_cents, paid_cents, refunded_cents, CAST(status AS CHAR) AS status \
         FROM payment_order WHERE id = ? AND biz_type = 'charge' AND biz_id = ? AND user_id = ? \
         AND pay_method = ? AND deleted_at IS NULL FOR UPDATE",
    )
    .bind(payment)
    .bind(order)
    .bind(user)
    .bind(method)
    .fetch_optional(&mut **tx)
    .await?
    .ok_or(Error::Conflict)?;
    let total: i64 = row.try_get("total_cents")?;
    let paid: i64 = row.try_get("paid_cents")?;
    let refunded: i64 = row.try_get("refunded_cents")?;
    let status: &str = row.try_get("status")?;
    if !matches!(method, "wechat" | "balance")
        || !matches!(status, "paid" | "partial_refunded" | "refunded")
        || paid != total
        || paid <= 0
        || !(0..=paid).contains(&refunded)
    {
        return Err(Error::Conflict);
    }
    Ok(Payment {
        id: payment,
        balance: method == "balance",
        paid,
        refunded,
    })
}

/// cash_due 是用户本单应承担的现金，单位分。折扣大于标价费用时为 0，不把优惠倒算成应付。
fn cash_due(fee: i64, discount: i64) -> Result<i64, Error> {
    if fee < 0 || discount < 0 {
        return Err(Error::Conflict);
    }
    Ok(fee.saturating_sub(discount).max(0))
}

/// cash_refund 是相对剩余实付还应退回的现金，单位分。
/// 应付现金高于剩余实付时返回冲突，调用方不得把差额做成退款。
fn cash_refund(paid: i64, refunded: i64, fee: i64, discount: i64) -> Result<i64, Error> {
    if paid < 0 || refunded < 0 || refunded > paid {
        return Err(Error::Conflict);
    }
    let due = cash_due(fee, discount)?;
    let remaining = paid - refunded;
    if due > remaining {
        return Err(Error::Conflict);
    }
    Ok(remaining - due)
}

async fn refund_surplus(
    tx: &mut Transaction<'_, MySql>,
    source: &source::Source,
    frozen: &Frozen,
    payment: &Payment,
    surplus: i64,
    wallet: Option<&mut wallet::LockedWallet>,
) -> Result<(), Error> {
    let reserved: Vec<i64> = sqlx::query_scalar(
        "SELECT refund_cents FROM refund_record WHERE payment_order_id = ? \
         AND status IN ('pending','processing') AND deleted_at IS NULL FOR UPDATE",
    )
    .bind(payment.id)
    .fetch_all(&mut **tx)
    .await?;
    let reserved = reserved
        .into_iter()
        .try_fold(0_i64, |sum, amount| {
            (amount > 0)
                .then_some(())
                .and_then(|()| sum.checked_add(amount))
        })
        .ok_or(Error::Conflict)?;
    if surplus < 0 || surplus > payment.paid - payment.refunded {
        return Err(Error::Conflict);
    }
    if surplus <= reserved {
        return Ok(());
    }
    let cents = surplus - reserved;
    let id = source.charge_order_id;
    let user = source.user_id;
    let reason = if payment.balance {
        "刷卡累计付款未使用部分退款"
    } else {
        "实际计费后的预付差额"
    };
    let refund = if payment.balance {
        format!("CARD-R{id:020}")
    } else {
        format!("FEE-R{id:020}")
    };
    if let Some(wallet) = wallet {
        wallet.refund(tx, cents, &refund, reason).await?;
        let refunded = payment.refunded.checked_add(cents).ok_or(Error::Conflict)?;
        // 余额退差额只更新钱包、支付单与订单 payment_status；业务履约状态保持 completed 不变。
        if !funding::confirm_balance_refund(tx, payment.id, user, id, refunded, payment.paid)
            .await?
        {
            return Err(Error::Conflict);
        }
    } else {
        // 微信退差额在途状态由 refund_record 派生，业务履约状态保持 completed，不回写主表。
        let event = event_id_for("billing-refund", &frozen.calculation_no);
        outbox::append(
            tx,
            &event,
            "refund_required_stream",
            json!({
                "event_id":event, "refund_no":refund, "charge_order_id":id, "refund_cents":cents
            }),
        )
        .await?;
    }
    funding::record(
        tx,
        Refund {
            number: &refund,
            payment: payment.id,
            user,
            order: id,
            cents,
            reason,
            status: if payment.balance {
                "success"
            } else {
                "pending"
            },
        },
    )
    .await?;
    Ok(())
}

async fn settled(
    tx: &mut Transaction<'_, MySql>,
    source: &source::Source,
    frozen: &Frozen,
    refund_cents: i64,
    now: PrimitiveDateTime,
) -> Result<(), Error> {
    let fee = &frozen.fee;
    let event = event_id_for("billing-complete", &frozen.calculation_no);
    let detail = format!(
        "electric={} service={} total={} shortfall=0",
        fee.electric_cents, fee.service_cents, fee.total_cents
    );
    sqlx::query(
        "INSERT INTO charge_event_log (charge_order_id, event_id, event, actor, detail, occurred_at) \
         VALUES (?, ?, 'fee_calculated', 'billing', ?, ?)",
    ).bind(source.charge_order_id).bind(&event).bind(detail).bind(now).execute(&mut **tx).await?;
    let display = source.display()?;
    let mut data = json!({
        "event_id": event, "charge_order_id": source.charge_order_id, "order_no": source.order_no,
        "user_id": source.user_id, "status": "settled", "display": display,
    });
    if display.show_fee_on_end {
        data["total_cents"] = json!(fee.total_cents);
        data["refund_cents"] = json!(refund_cents);
        if display.show_fee_split {
            data["electric_cents"] = json!(fee.electric_cents);
            data["service_cents"] = json!(fee.service_cents);
        }
    }
    outbox::append(tx, &event, "charge_settled_stream", data).await?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::{Frozen, Payment, cash_due, cash_refund, refund_surplus};
    use crate::{
        charging::{billing::source, pricing::Fee},
        wallet,
    };
    use serde_json::Value;
    use sqlx::{MySql, Transaction};

    #[test]
    fn settlement_refund_stays_within_cash_and_drops_the_discount() {
        assert_eq!(cash_due(1_000, 200).unwrap(), 800);
        assert_eq!(cash_due(100, 200).unwrap(), 0);
        assert_eq!(cash_refund(800, 0, 1_000, 200).unwrap(), 0);
        assert_eq!(cash_refund(800, 0, 600, 200).unwrap(), 400);
        assert_eq!(cash_refund(800, 0, 100, 200).unwrap(), 800);
        assert_eq!(cash_refund(800, 100, 600, 200).unwrap(), 300);
        assert!(cash_refund(800, 0, 1_000, 0).is_err());
        assert!(cash_due(-1, 0).is_err());
    }

    async fn seed_balance_order(
        tx: &mut Transaction<'_, MySql>,
        tag: &str,
        paid: i64,
        already_refunded: i64,
    ) -> anyhow::Result<(u64, u64, u64)> {
        let user = sqlx::query("INSERT INTO user (openid) VALUES (?)")
            .bind(format!("test-balance-refund-{tag}"))
            .execute(&mut **tx)
            .await?
            .last_insert_id();
        sqlx::query("INSERT INTO wallet_account (user_id, balance_cents) VALUES (?, 1000)")
            .bind(user)
            .execute(&mut **tx)
            .await?;
        let payment_status = if already_refunded > 0 {
            "partial_refunded"
        } else {
            "paid"
        };
        let order = sqlx::query(
            "INSERT INTO charge_order (order_no, user_id, device_id, port_no, business_status, payment_status, created_month) \
             VALUES (?, ?, 'DEV-TEST', 1, 'completed', ?, '2026-12-01')",
        )
        .bind(format!("C-TEST-{tag}"))
        .bind(user)
        .bind(payment_status)
        .execute(&mut **tx)
        .await?
        .last_insert_id();
        let payment = sqlx::query(
            "INSERT INTO payment_order (order_no, biz_type, biz_id, user_id, pay_method, total_cents, paid_cents, refunded_cents, status, created_month) \
             VALUES (?, 'charge', ?, ?, 'balance', ?, ?, ?, ?, '2026-12-01')",
        )
        .bind(format!("P-TEST-{tag}"))
        .bind(order)
        .bind(user)
        .bind(paid)
        .bind(paid)
        .bind(already_refunded)
        .bind(payment_status)
        .execute(&mut **tx)
        .await?
        .last_insert_id();
        sqlx::query("UPDATE charge_order SET payment_order_id = ? WHERE id = ?")
            .bind(payment)
            .bind(order)
            .execute(&mut **tx)
            .await?;
        Ok((user, order, payment))
    }

    #[tokio::test]
    #[ignore = "需要隔离 Central MySQL"]
    async fn balance_surplus_refund_keeps_business_completed_and_tracks_payment_status()
    -> anyhow::Result<()> {
        let db = crate::test_db::single_connection().await?;
        let mut tx = db.begin().await?;
        let frozen = Frozen {
            calculation_no: "B-TEST-CALC".into(),
            source: Value::Null,
            fee: Fee::split(150, 0)?,
        };

        // 1. 部分预付差额退款：预付 200 分、退 50 分 -> business_status=completed, payment_status=partial_refunded
        let (user_partial, order_partial, payment_partial) =
            seed_balance_order(&mut tx, "partial", 200, 0).await?;
        let mut wallet_partial = wallet::lock(&mut tx, user_partial).await?;
        refund_surplus(
            &mut tx,
            &source::Source::stub(order_partial, user_partial),
            &frozen,
            &Payment {
                id: payment_partial,
                balance: true,
                paid: 200,
                refunded: 0,
            },
            50,
            Some(&mut wallet_partial),
        )
        .await?;
        let (biz, pay_status): (String, String) = sqlx::query_as(
            "SELECT CAST(business_status AS CHAR), CAST(payment_status AS CHAR) FROM charge_order WHERE id = ?",
        )
        .bind(order_partial)
        .fetch_one(&mut *tx)
        .await?;
        let (p_refunded, p_status): (i64, String) = sqlx::query_as(
            "SELECT refunded_cents, CAST(status AS CHAR) FROM payment_order WHERE id = ?",
        )
        .bind(payment_partial)
        .fetch_one(&mut *tx)
        .await?;
        let balance: i64 =
            sqlx::query_scalar("SELECT balance_cents FROM wallet_account WHERE user_id = ?")
                .bind(user_partial)
                .fetch_one(&mut *tx)
                .await?;
        assert_eq!(biz, "completed");
        assert_eq!(pay_status, "partial_refunded");
        assert_eq!(p_refunded, 50);
        assert_eq!(p_status, "partial_refunded");
        assert_eq!(balance, 1050);

        // 2. 单次全额退款：预付 200 分、退 200 分 -> business_status=completed, payment_status=refunded
        let (user_full, order_full, payment_full) =
            seed_balance_order(&mut tx, "full", 200, 0).await?;
        let mut wallet_full = wallet::lock(&mut tx, user_full).await?;
        refund_surplus(
            &mut tx,
            &source::Source::stub(order_full, user_full),
            &frozen,
            &Payment {
                id: payment_full,
                balance: true,
                paid: 200,
                refunded: 0,
            },
            200,
            Some(&mut wallet_full),
        )
        .await?;
        let (biz, pay_status): (String, String) = sqlx::query_as(
            "SELECT CAST(business_status AS CHAR), CAST(payment_status AS CHAR) FROM charge_order WHERE id = ?",
        )
        .bind(order_full)
        .fetch_one(&mut *tx)
        .await?;
        assert_eq!(biz, "completed");
        assert_eq!(pay_status, "refunded");

        // 3. 累计补齐全额退款：预付 200 分、已退 50 分、本次再退 150 分 -> business_status=completed, payment_status=refunded
        let (user_cum, order_cum, payment_cum) =
            seed_balance_order(&mut tx, "cumulative", 200, 50).await?;
        let mut wallet_cum = wallet::lock(&mut tx, user_cum).await?;
        refund_surplus(
            &mut tx,
            &source::Source::stub(order_cum, user_cum),
            &frozen,
            &Payment {
                id: payment_cum,
                balance: true,
                paid: 200,
                refunded: 50,
            },
            150,
            Some(&mut wallet_cum),
        )
        .await?;
        let (biz, pay_status): (String, String) = sqlx::query_as(
            "SELECT CAST(business_status AS CHAR), CAST(payment_status AS CHAR) FROM charge_order WHERE id = ?",
        )
        .bind(order_cum)
        .fetch_one(&mut *tx)
        .await?;
        let (p_refunded, p_status): (i64, String) = sqlx::query_as(
            "SELECT refunded_cents, CAST(status AS CHAR) FROM payment_order WHERE id = ?",
        )
        .bind(payment_cum)
        .fetch_one(&mut *tx)
        .await?;
        assert_eq!(biz, "completed");
        assert_eq!(pay_status, "refunded");
        assert_eq!(p_refunded, 200);
        assert_eq!(p_status, "refunded");

        tx.rollback().await?;
        Ok(())
    }
}
