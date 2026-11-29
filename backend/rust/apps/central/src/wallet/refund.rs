//! 固定原充值来源、退款编号及钱包预占。申请事务不访问外部支付渠道。

use backend_infra::mysql::begin_read_committed;
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use sqlx::{MySql, MySqlPool, QueryBuilder, Row, Transaction, mysql::MySqlRow, types::Json};

use super::{LockedWallet, lock};

#[derive(Default, Deserialize)]
#[serde(default)]
pub(crate) struct Request {
    pub request_id: String,
    pub amount_cents: i64,
    pub reason: String,
}

#[derive(Deserialize, Serialize)]
pub(crate) struct Reply {
    request_id: String,
    status: Status,
    refund_cents: i64,
}

#[derive(Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
enum Status {
    Accepted,
    ManualReview,
}

#[derive(Debug, thiserror::Error)]
pub(crate) enum Error {
    #[error("退款申请或来源额度冲突")]
    Conflict,
    #[error("钱包可用余额不足")]
    Insufficient,
    #[error("钱包已冻结")]
    Frozen,
    #[error("钱包扣额无法预占")]
    Wallet(#[from] super::Error),
    #[error("钱包退款存储失败")]
    Storage(#[from] sqlx::Error),
}

struct Recharge {
    id: u64,
    business: u64,
    paid: i64,
    total: i64,
    refunded: i64,
    transaction: Option<String>,
}

/// 钱包先于支付、渠道退款加锁，同一申请重试继续返回已持久化回执。
pub(crate) async fn request(pool: &MySqlPool, user: u64, input: &Request) -> Result<Reply, Error> {
    let mut tx = begin_read_committed(pool).await?;
    let mut wallet = lock(&mut tx, user).await?;
    let reason = input.reason.trim();
    let prior = sqlx::query_as::<_, (u64, i64, Option<String>, Option<Json<Reply>>)>(
        "SELECT user_id, amount_cents, reason, response_json FROM wallet_refund_request WHERE request_id = ?",
    )
    .bind(&input.request_id)
    .fetch_optional(&mut *tx)
    .await?;
    if let Some((owner, cents, saved_reason, saved)) = prior {
        if owner != user
            || cents != input.amount_cents
            || saved_reason.as_deref().unwrap_or_default() != reason
        {
            return Err(Error::Conflict);
        }
        let Json(reply) = saved.ok_or(Error::Conflict)?;
        if reply.request_id != input.request_id || reply.refund_cents != cents {
            return Err(Error::Conflict);
        }
        tx.commit().await?;
        return Ok(reply);
    }
    if !wallet.active() {
        return Err(Error::Frozen);
    }
    if wallet.available() < input.amount_cents {
        return Err(Error::Insufficient);
    }
    let insertion = sqlx::query(
        "INSERT INTO wallet_refund_request (request_id, user_id, amount_cents, reason)
         VALUES (?, ?, ?, ?)",
    )
    .bind(&input.request_id)
    .bind(user)
    .bind(input.amount_cents)
    .bind((!reason.is_empty()).then_some(reason))
    .execute(&mut *tx)
    .await;
    match insertion {
        Err(sqlx::Error::Database(error)) if error.is_unique_violation() => {
            return Err(Error::Conflict);
        }
        Err(error) => return Err(error.into()),
        Ok(_) => {}
    }
    let recent: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM wallet_refund_request WHERE user_id = ?
         AND created_at >= UTC_TIMESTAMP(3) - INTERVAL 5 MINUTE",
    )
    .bind(user)
    .fetch_one(&mut *tx)
    .await?;
    let status = if recent >= 3 {
        freeze_for_review(&mut tx, &wallet, &input.request_id).await?;
        Status::ManualReview
    } else {
        reserve(
            &mut tx,
            &mut wallet,
            &input.request_id,
            input.amount_cents,
            reason,
        )
        .await?;
        Status::Accepted
    };
    let reply = Reply {
        request_id: input.request_id.clone(),
        status,
        refund_cents: input.amount_cents,
    };
    sqlx::query("UPDATE wallet_refund_request SET response_json = ? WHERE request_id = ?")
        .bind(Json(&reply))
        .bind(&input.request_id)
        .execute(&mut *tx)
        .await?;
    tx.commit().await?;
    Ok(reply)
}

async fn freeze_for_review(
    tx: &mut Transaction<'_, MySql>,
    wallet: &LockedWallet,
    request: &str,
) -> Result<(), sqlx::Error> {
    let freeze = sqlx::query(
        "INSERT INTO risk_freeze_log (user_id, trigger_rule, frozen_action, reason)
         VALUES (?, 'wallet_refund_frequency', 'wallet', 'wallet refund frequency')",
    )
    .bind(wallet.user)
    .execute(&mut **tx)
    .await?
    .last_insert_id();
    sqlx::query("INSERT INTO wallet_risk_freeze_link (request_id, freeze_id) VALUES (?, ?)")
        .bind(request)
        .bind(freeze)
        .execute(&mut **tx)
        .await?;
    sqlx::query("UPDATE wallet_account SET status = 'frozen', version = version + 1 WHERE id = ?")
        .bind(wallet.id())
        .execute(&mut **tx)
        .await?;
    Ok(())
}

/// 已持钱包锁时才锁定来源。原单有在途退款时扣除对应占用，分摊失败回滚整笔申请。
pub(crate) async fn reserve(
    tx: &mut Transaction<'_, MySql>,
    wallet: &mut LockedWallet,
    request: &str,
    cents: i64,
    reason: &str,
) -> Result<(), Error> {
    if cents <= 0 || cents > wallet.available() {
        return Err(Error::Conflict);
    }
    let exists: bool =
        sqlx::query_scalar("SELECT EXISTS (SELECT 1 FROM wallet_refund_part WHERE request_id = ?)")
            .bind(request)
            .fetch_one(&mut **tx)
            .await?;
    if exists {
        return Err(Error::Conflict);
    }
    let mut left = cents;
    for pay in sources(tx, wallet.user).await? {
        if pay.paid != pay.total
            || pay.paid <= 0
            || !(0..=pay.paid).contains(&pay.refunded)
            || !pay
                .transaction
                .as_deref()
                .is_some_and(|number| !number.is_empty())
        {
            continue;
        }
        let pending = reserved(tx, pay.id).await?;
        let amount = left.min(pay.paid - pay.refunded - pending);
        if amount <= 0 {
            continue;
        }
        let digest = Sha256::digest(format!("{request}:{}", pay.id));
        let number = format!("WR{}", hex::encode(&digest[..16]));
        let refund = sqlx::query(
            "INSERT INTO refund_record (refund_no, payment_order_id, user_id, biz_type, biz_id, refund_cents,
             reason, status, execution_policy, created_month)
             VALUES (?, ?, ?, 'wallet_recharge', ?, ?, ?, 'pending', 'automatic',
             UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)",
        )
        .bind(&number)
        .bind(pay.id)
        .bind(wallet.user)
        .bind(pay.business)
        .bind(amount)
        .bind(reason)
        .execute(&mut **tx)
        .await?
        .last_insert_id();
        sqlx::query(
            "INSERT INTO wallet_refund_part (refund_record_id, request_id, wallet_account_id, amount_cents)
             VALUES (?, ?, ?, ?)",
        )
        .bind(refund)
        .bind(request)
        .bind(wallet.id())
        .bind(amount)
        .execute(&mut **tx)
        .await?;
        left -= amount;
        if left == 0 {
            break;
        }
    }
    if left != 0 {
        return Err(Error::Conflict);
    }
    wallet.reserve_refund(tx, cents).await?;
    Ok(())
}

async fn sources(tx: &mut Transaction<'_, MySql>, user: u64) -> Result<Vec<Recharge>, sqlx::Error> {
    // 先按归属找主键，再用主键顺序锁支付，避免扫描并锁定无关用户充值。
    const REFUNDABLE: &str = " AND biz_type = 'wallet_recharge' AND pay_method = 'wechat'
        AND status IN ('paid', 'partial_refunded') AND deleted_at IS NULL";
    let ids = QueryBuilder::<MySql>::new("SELECT id FROM payment_order WHERE user_id = ")
        .push_bind(user)
        .push(REFUNDABLE)
        .push(" ORDER BY id")
        .build_query_scalar::<u64>()
        .fetch_all(&mut **tx)
        .await?;
    if ids.is_empty() {
        return Ok(Vec::new());
    }
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT id, biz_id, paid_cents, total_cents, refunded_cents, wechat_transaction_id
         FROM payment_order FORCE INDEX (PRIMARY) WHERE id IN (",
    );
    let mut list = query.separated(", ");
    for id in ids {
        list.push_bind(id);
    }
    list.push_unseparated(")");
    query
        .push(" AND user_id = ")
        .push_bind(user)
        .push(REFUNDABLE)
        .push(" ORDER BY id FOR UPDATE")
        .build()
        .try_map(|row: MySqlRow| {
            Ok(Recharge {
                id: row.try_get("id")?,
                business: row.try_get("biz_id")?,
                paid: row.try_get("paid_cents")?,
                total: row.try_get("total_cents")?,
                refunded: row.try_get("refunded_cents")?,
                transaction: row.try_get("wechat_transaction_id")?,
            })
        })
        .fetch_all(&mut **tx)
        .await
}

async fn reserved(tx: &mut Transaction<'_, MySql>, payment: u64) -> Result<i64, Error> {
    let parts: Vec<i64> = sqlx::query_scalar(
        "SELECT refund_cents FROM refund_record WHERE payment_order_id = ?
         AND status IN ('pending', 'processing') AND deleted_at IS NULL FOR UPDATE",
    )
    .bind(payment)
    .fetch_all(&mut **tx)
    .await?;
    parts.into_iter().try_fold(0_i64, |sum, cents| {
        if cents <= 0 {
            return Err(Error::Conflict);
        }
        sum.checked_add(cents).ok_or(Error::Conflict)
    })
}
