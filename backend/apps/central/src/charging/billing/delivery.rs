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
        if !funding::confirm_balance_refund(
            tx,
            payment.id,
            user,
            id,
            payment.refunded + cents,
            payment.paid,
        )
        .await?
        {
            return Err(Error::Conflict);
        }
        sqlx::query("UPDATE charge_order SET status = 'refunded' WHERE id = ?")
            .bind(id)
            .execute(&mut **tx)
            .await?;
    } else {
        sqlx::query(
            "UPDATE charge_order SET status = 'refunding' WHERE id = ? AND status = 'completed'",
        )
        .bind(id)
        .execute(&mut **tx)
        .await?;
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
    use super::{cash_due, cash_refund};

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
}
