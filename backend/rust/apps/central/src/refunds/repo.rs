//! 渠道退款领取、费用闸门及回执入账。

pub(crate) mod management;

use serde_json::json;
use sha2::{Digest, Sha256};
use sqlx::{MySql, MySqlPool, QueryBuilder, Row, Transaction};
use time::{OffsetDateTime, PrimitiveDateTime, UtcOffset};

use backend_infra::mysql::begin_read_committed;

use crate::{
    outbox,
    payment_channel::{Receipt, Request},
    wallet,
};

#[derive(Debug, thiserror::Error)]
pub(crate) enum Error {
    #[error("退款、渠道回执或支付不一致")]
    Conflict,
    #[error("充电费用尚未结算")]
    Unsettled,
    #[error("退款数据库操作失败")]
    Storage(#[from] sqlx::Error),
    #[error("钱包退款资金操作失败")]
    Wallet(#[from] wallet::Error),
}

#[derive(PartialEq, Eq)]
struct Identity {
    number: String,
    payment: u64,
    user: u64,
    biz_type: String,
    biz_id: u64,
    cents: i64,
}

pub(super) struct Refund {
    id: u64,
    identity: Identity,
    policy: String,
    status: String,
    ready: bool,
    attempts: u32,
}

struct Payment {
    number: String,
    user: u64,
    biz: u64,
    kind: String,
    method: String,
    transaction: Option<String>,
    status: String,
    total: i64,
    paid: i64,
    refunded: i64,
}

pub(super) struct Claim {
    pub refund: Refund,
    pub request: Request,
}

pub(super) async fn due(pool: &MySqlPool) -> Result<Vec<u64>, sqlx::Error> {
    sqlx::query_scalar(
        "SELECT id FROM refund_record WHERE execution_policy = 'automatic' AND biz_type IN ('charge','wallet_recharge') \
         AND status IN ('pending','processing') AND next_attempt_at <= UTC_TIMESTAMP(3) AND deleted_at IS NULL \
         ORDER BY next_attempt_at, id LIMIT 20",
    ).fetch_all(pool).await
}

/// 仅推迟仍待领取的自动退款，不改资金预占、渠道单号或其他实例已领取的记录。
pub(super) async fn defer_conflict(pool: &MySqlPool, id: u64) -> Result<(), sqlx::Error> {
    sqlx::query(
        "UPDATE refund_record SET next_attempt_at = UTC_TIMESTAMP(3) + INTERVAL 1 MINUTE,
         failure_reason = '退款领取条件冲突，等待重新核对'
         WHERE id = ? AND execution_policy = 'automatic' AND status IN ('pending','processing')
         AND deleted_at IS NULL AND next_attempt_at <= UTC_TIMESTAMP(3)",
    )
    .bind(id)
    .execute(pool)
    .await?;
    Ok(())
}

pub(super) async fn missing_reference(pool: &MySqlPool, id: u64) -> Result<(), sqlx::Error> {
    sqlx::query(
        "UPDATE refund_record SET status = 'failed', failure_reason = '退款依赖的支付单或钱包记录已不存在' \
         WHERE id = ? AND status IN ('pending','processing') AND deleted_at IS NULL",
    ).bind(id).execute(pool).await?;
    Ok(())
}

pub(super) async fn unknown(pool: &MySqlPool, id: u64) -> Result<(), sqlx::Error> {
    sqlx::query(
        "UPDATE refund_record SET failure_reason = 'provider result unknown; query scheduled' \
         WHERE id = ? AND status = 'processing'",
    )
    .bind(id)
    .execute(pool)
    .await?;
    Ok(())
}

async fn refund_row(
    tx: &mut Transaction<'_, MySql>,
    id: u64,
    locked: bool,
) -> Result<Refund, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT refund_no, payment_order_id, user_id, CAST(biz_type AS CHAR) AS biz_type, biz_id, refund_cents, \
         CAST(execution_policy AS CHAR) AS policy, CAST(status AS CHAR) AS status, retry_count, \
         next_attempt_at <= UTC_TIMESTAMP(3) AS ready FROM refund_record WHERE id = ",
    );
    query.push_bind(id);
    if locked {
        query.push(" LIMIT 1 FOR UPDATE");
    } else {
        query.push(" AND deleted_at IS NULL LIMIT 1");
    }
    query
        .build()
        .try_map(|row: sqlx::mysql::MySqlRow| {
            Ok(Refund {
                id,
                identity: Identity {
                    number: row.try_get("refund_no")?,
                    payment: row.try_get("payment_order_id")?,
                    user: row.try_get("user_id")?,
                    biz_type: row.try_get("biz_type")?,
                    biz_id: row.try_get("biz_id")?,
                    cents: row.try_get("refund_cents")?,
                },
                policy: row.try_get("policy")?,
                status: row.try_get("status")?,
                ready: row.try_get("ready")?,
                attempts: row.try_get("retry_count")?,
            })
        })
        .fetch_one(&mut **tx)
        .await
}

async fn payment_row(
    tx: &mut Transaction<'_, MySql>,
    id: u64,
    include_deleted: bool,
) -> Result<Payment, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT order_no, user_id, biz_id, CAST(biz_type AS CHAR) AS biz_type, CAST(pay_method AS CHAR) AS pay_method, \
         wechat_transaction_id, CAST(status AS CHAR) AS status, total_cents, paid_cents, refunded_cents FROM payment_order WHERE id = ",
    );
    query.push_bind(id);
    if !include_deleted {
        query.push(" AND deleted_at IS NULL");
    }
    query.push(" LIMIT 1 FOR UPDATE");
    query
        .build()
        .try_map(|row: sqlx::mysql::MySqlRow| {
            Ok(Payment {
                number: row.try_get("order_no")?,
                user: row.try_get("user_id")?,
                biz: row.try_get("biz_id")?,
                kind: row.try_get("biz_type")?,
                method: row.try_get("pay_method")?,
                transaction: row.try_get("wechat_transaction_id")?,
                status: row.try_get("status")?,
                total: row.try_get("total_cents")?,
                paid: row.try_get("paid_cents")?,
                refunded: row.try_get("refunded_cents")?,
            })
        })
        .fetch_one(&mut **tx)
        .await
}

async fn lock_wallet(
    tx: &mut Transaction<'_, MySql>,
    refund: &Refund,
) -> Result<Option<wallet::LockedWallet>, Error> {
    let reference = &refund.identity;
    if reference.biz_type != "wallet_recharge" {
        return Ok(None);
    }
    let (id, amount): (u64, i64) = sqlx::query_as(
        "SELECT wallet_account_id, amount_cents FROM wallet_refund_part WHERE refund_record_id = ?",
    )
    .bind(refund.id)
    .fetch_one(&mut **tx)
    .await?;
    let locked = wallet::lock(tx, reference.user).await?;
    if amount != reference.cents || id != locked.id() {
        return Err(Error::Conflict);
    }
    Ok(Some(locked))
}

/// 领取时按钱包、支付、退款顺序加锁。领取与冷却期提交后才调用渠道。
pub(super) async fn claim(
    pool: &MySqlPool,
    id: u64,
    provider: &str,
) -> Result<Option<Claim>, Error> {
    let mut tx = begin_read_committed(pool).await?;
    let initial = refund_row(&mut tx, id, false).await?;
    lock_wallet(&mut tx, &initial).await?;
    let payment = payment_row(&mut tx, initial.identity.payment, false).await?;
    let refund = refund_row(&mut tx, id, true).await?;
    let reference = &refund.identity;
    if refund.status == "success" || !refund.ready {
        return Ok(None);
    }
    if initial.identity != refund.identity
        || refund.policy != "automatic"
        || !matches!(refund.status.as_str(), "pending" | "processing")
        || !matches!(reference.biz_type.as_str(), "charge" | "wallet_recharge")
        || !matches!(payment.status.as_str(), "paid" | "partial_refunded")
        || !valid_payment(&payment, reference)
    {
        return Err(Error::Conflict);
    }
    let transaction = payment.transaction.ok_or(Error::Conflict)?;
    if transaction.is_empty() || transaction.starts_with("SIM") != (provider == "simulation") {
        return Err(Error::Conflict);
    }
    if reference.biz_type == "charge" {
        let saved: Option<String> = sqlx::query_scalar(
            "SELECT JSON_UNQUOTE(JSON_EXTRACT(params_json, '$.provider')) FROM charge_prepay WHERE payment_order_id = ?",
        ).bind(reference.payment).fetch_one(&mut *tx).await?;
        if saved.as_deref() != Some(provider) {
            return Err(Error::Conflict);
        }
    }
    let reserved = reserved_refunds(&mut tx, reference.payment, Some(id)).await?;
    if reserved > payment.paid - payment.refunded - reference.cents {
        return Err(Error::Conflict);
    }
    let request = Request {
        refund_no: reference.number.clone(),
        merchant_order_no: payment.number,
        transaction_id: transaction,
        total_cents: payment.total,
        refund_cents: reference.cents,
    };
    let backoff = 30_u32 << refund.attempts.min(7);
    sqlx::query(
        "UPDATE refund_record SET status = 'processing', retry_count = retry_count + 1, \
         next_attempt_at = UTC_TIMESTAMP(3) + INTERVAL ? SECOND WHERE id = ?",
    )
    .bind(backoff)
    .bind(id)
    .execute(&mut *tx)
    .await?;
    tx.commit().await?;
    Ok(Some(Claim { refund, request }))
}

fn valid_payment(payment: &Payment, reference: &Identity) -> bool {
    payment.user == reference.user
        && payment.biz == reference.biz_id
        && payment.kind == reference.biz_type
        && payment.method == "wechat"
        && payment.paid == payment.total
        && payment.paid > 0
        && (0..=payment.paid).contains(&payment.refunded)
        && reference.cents > 0
        && reference.cents <= payment.paid - payment.refunded
}

/// 在支付锁内读取其他在途退款的预占，不依赖旧事务快照。
async fn reserved_refunds(
    tx: &mut Transaction<'_, MySql>,
    payment: u64,
    excluding: Option<u64>,
) -> Result<i64, Error> {
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT refund_cents FROM refund_record WHERE status IN ('pending','processing')
         AND deleted_at IS NULL AND payment_order_id=",
    );
    query.push_bind(payment);
    if let Some(excluding) = excluding {
        query.push(" AND id<>").push_bind(excluding);
    }
    let pending: Vec<i64> = query
        .push(" FOR UPDATE")
        .build_query_scalar()
        .fetch_all(&mut **tx)
        .await?;
    pending
        .into_iter()
        .try_fold(0_i64, |sum, cents| {
            if cents > 0 {
                sum.checked_add(cents)
            } else {
                None
            }
        })
        .ok_or(Error::Conflict)
}

async fn locked_order_settlement(
    tx: &mut Transaction<'_, MySql>,
    order: u64,
    status: &str,
    started: bool,
) -> Result<(), Error> {
    if started && matches!(status, "completed" | "refunding" | "refunded") {
        let fee: Option<u64> = sqlx::query_scalar(
            "SELECT charge_order_id FROM charge_fee_receipt WHERE charge_order_id=? FOR SHARE",
        )
        .bind(order)
        .fetch_optional(&mut **tx)
        .await?;
        if fee.is_none() {
            return Err(Error::Unsettled);
        }
    }
    Ok(())
}

/// 新发起实际充电的渠道退款前须见到入账回执。历史渠道单仍可按原号对账。
pub(super) async fn require_settlement(pool: &MySqlPool, refund: &Refund) -> Result<(), Error> {
    let reference = &refund.identity;
    if reference.biz_type != "charge" || reference.biz_id == 0 {
        return Ok(());
    }
    let mut tx = begin_read_committed(pool).await?;
    let _payment = payment_row(&mut tx, reference.payment, false).await?;
    let (status, started): (String, Option<PrimitiveDateTime>) = sqlx::query_as(
        "SELECT CAST(status AS CHAR), started_at FROM charge_order WHERE id = ? AND deleted_at IS NULL LIMIT 1 FOR SHARE",
    ).bind(reference.biz_id).fetch_one(&mut *tx).await?;
    let settled =
        locked_order_settlement(&mut tx, reference.biz_id, &status, started.is_some()).await;
    tx.commit().await?;
    if matches!(settled, Err(Error::Unsettled)) {
        sqlx::query(
            "UPDATE refund_record SET failure_reason = '充电费用尚未结算，保留原退款号等待费用回执' \
             WHERE id = ? AND status = 'processing'",
        ).bind(refund.id).execute(pool).await?;
    }
    settled
}

/// 渠道结果须完整对应领取内容。只有可验证终态能改支付及钱包。
pub(super) async fn apply(pool: &MySqlPool, claim: &Claim, receipt: &Receipt) -> Result<(), Error> {
    if receipt.original != claim.request
        || receipt.refund_id.is_empty()
        || receipt.refund_id.len() > 64
    {
        return Err(Error::Conflict);
    }
    match receipt.status.as_str() {
        "PROCESSING" => Ok(()),
        "ABNORMAL" => {
            sqlx::query(
                "UPDATE refund_record SET wechat_refund_id = ?, failure_reason = '渠道退款异常，需在商户平台核实；资金保持预占' \
                 WHERE id = ? AND status = 'processing'",
            ).bind(&receipt.refund_id).bind(claim.refund.id).execute(pool).await?;
            Ok(())
        }
        "CLOSED" => close(pool, &claim.refund, &receipt.refund_id).await,
        "SUCCESS" => {
            let at = receipt.success_at.ok_or(Error::Conflict)?;
            confirm(pool, claim, &receipt.refund_id, at).await
        }
        _ => Err(Error::Conflict),
    }
}

async fn close(pool: &MySqlPool, original: &Refund, provider_refund: &str) -> Result<(), Error> {
    let mut tx = begin_read_committed(pool).await?;
    let mut wallet = lock_wallet(&mut tx, original).await?;
    let refund = refund_row(&mut tx, original.id, true).await?;
    if refund.identity != original.identity {
        return Err(Error::Conflict);
    }
    if refund.status == "failed" {
        return Ok(());
    }
    if refund.status != "processing" {
        return Err(Error::Conflict);
    }
    finish_wallet(&mut tx, &refund, wallet.as_mut(), false).await?;
    sqlx::query(
        "UPDATE refund_record SET status = 'failed', wechat_refund_id = ?, failure_reason = 'provider refund CLOSED' WHERE id = ?",
    ).bind(provider_refund).bind(refund.id).execute(&mut *tx).await?;
    tx.commit().await?;
    Ok(())
}

async fn finish_wallet(
    tx: &mut Transaction<'_, MySql>,
    refund: &Refund,
    wallet: Option<&mut wallet::LockedWallet>,
    succeeded: bool,
) -> Result<(), Error> {
    let Some(wallet) = wallet else {
        return Ok(());
    };
    let (id, cents, settled): (u64, i64, bool) = sqlx::query_as(
        "SELECT wallet_account_id, amount_cents, settled FROM wallet_refund_part WHERE refund_record_id = ? FOR UPDATE",
    ).bind(refund.id).fetch_one(&mut **tx).await?;
    if settled || id != wallet.id() || cents != refund.identity.cents {
        return Err(Error::Conflict);
    }
    wallet
        .finish_channel_refund(
            tx,
            cents,
            succeeded.then_some(refund.identity.number.as_str()),
        )
        .await?;
    sqlx::query("UPDATE wallet_refund_part SET settled = TRUE WHERE refund_record_id = ?")
        .bind(refund.id)
        .execute(&mut **tx)
        .await?;
    Ok(())
}

async fn confirm(
    pool: &MySqlPool,
    claim: &Claim,
    provider_refund: &str,
    at: OffsetDateTime,
) -> Result<(), Error> {
    let original = &claim.refund;
    let mut tx = begin_read_committed(pool).await?;
    let mut wallet = lock_wallet(&mut tx, original).await?;
    let payment = payment_row(&mut tx, original.identity.payment, true).await?;
    let refund = refund_row(&mut tx, original.id, true).await?;
    let reference = &refund.identity;
    if reference != &original.identity {
        return Err(Error::Conflict);
    }
    let saved: Option<String> = sqlx::query_scalar(
        "SELECT wechat_refund_id FROM refund_success_receipt WHERE refund_record_id = ? FOR UPDATE",
    )
    .bind(refund.id)
    .fetch_optional(&mut *tx)
    .await?;
    if let Some(saved) = saved {
        return if refund.status == "success" && saved == provider_refund {
            Ok(())
        } else {
            Err(Error::Conflict)
        };
    }
    if refund.status != "processing"
        || !valid_payment(&payment, reference)
        || payment.total != claim.request.total_cents
        || payment.number != claim.request.merchant_order_no
        || payment.transaction.as_deref() != Some(&claim.request.transaction_id)
    {
        return Err(Error::Conflict);
    }
    let utc = at
        .checked_to_offset(UtcOffset::UTC)
        .ok_or(Error::Conflict)?;
    let completed = PrimitiveDateTime::new(utc.date(), utc.time());
    sqlx::query(
        "INSERT INTO refund_success_receipt (refund_record_id, wechat_refund_id) VALUES (?, ?)",
    )
    .bind(refund.id)
    .bind(provider_refund)
    .execute(&mut *tx)
    .await?;
    let refunded = payment.refunded + reference.cents;
    let fully = refunded == payment.paid;
    let status = if fully {
        "refunded"
    } else {
        "partial_refunded"
    };
    sqlx::query("UPDATE payment_order SET refunded_cents = ?, status = ? WHERE id = ?")
        .bind(refunded)
        .bind(status)
        .bind(reference.payment)
        .execute(&mut *tx)
        .await?;
    sqlx::query("UPDATE refund_record SET status = 'success', wechat_refund_id = ?, completed_at = ?, failure_reason = NULL WHERE id = ?")
        .bind(provider_refund).bind(completed).bind(refund.id).execute(&mut *tx).await?;
    finish_wallet(&mut tx, &refund, wallet.as_mut(), true).await?;
    if reference.biz_type == "charge" {
        sync_orders(&mut tx, reference, status, fully).await?;
    }
    let digest = Sha256::digest(format!("refund-success:{}", reference.number));
    let event = format!("RS{}", hex::encode(&digest[..16]));
    outbox::append(&mut tx, &event, "refund_succeeded_stream", json!({
        "event_id":event, "refund_no":reference.number, "payment_order_id":reference.payment,
        "charge_order_id":reference.biz_id, "user_id":reference.user, "refund_cents":reference.cents,
        "provider_refund_id":provider_refund
    })).await?;
    tx.commit().await?;
    Ok(())
}

async fn sync_orders(
    tx: &mut Transaction<'_, MySql>,
    reference: &Identity,
    status: &str,
    fully: bool,
) -> Result<(), Error> {
    sqlx::query(
        "UPDATE charge_order SET payment_status = ? WHERE payment_order_id = ? AND user_id = ?",
    )
    .bind(status)
    .bind(reference.payment)
    .bind(reference.user)
    .execute(&mut **tx)
    .await?;
    if reference.biz_id == 0 {
        return Ok(());
    }
    let pending: bool = sqlx::query_scalar(
        "SELECT EXISTS (SELECT 1 FROM refund_record WHERE payment_order_id = ? \
         AND status IN ('pending','processing') AND deleted_at IS NULL)",
    )
    .bind(reference.payment)
    .fetch_one(&mut **tx)
    .await?;
    if fully || !pending {
        sqlx::query(
            "UPDATE charge_order SET status = ? WHERE id = ? AND payment_order_id = ? \
             AND status = 'refunding' AND (? OR ended_at IS NOT NULL)",
        )
        .bind(if fully { "refunded" } else { "completed" })
        .bind(reference.biz_id)
        .bind(reference.payment)
        .bind(fully)
        .execute(&mut **tx)
        .await?;
    }
    Ok(())
}
