//! 钱包频次风险审核、解冻及其首次回执。

use backend_infra::mysql::begin_read_committed;
use serde::Serialize;
use serde_json::{Value, json};
use sqlx::{MySql, MySqlPool, Row, Transaction, mysql::MySqlRow, types::Json};
use time::{OffsetDateTime, PrimitiveDateTime};

use crate::{
    audit::{self, Actor, Change},
    paging::Page,
};

use super::{lock, refund};

const FREQUENCY: &str = "wallet_refund_frequency";

pub(crate) struct Access {
    pub review: bool,
    pub release: bool,
}

#[derive(Serialize)]
pub(crate) struct Listed {
    request_id: String,
    user_id: String,
    amount_cents: i64,
    reason: Option<String>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339::option")]
    review_created_at: Option<OffsetDateTime>,
    #[serde(with = "time::serde::rfc3339::option")]
    release_created_at: Option<OffsetDateTime>,
    freeze_status: Option<String>,
    freeze_linked: bool,
    review: Value,
    release: Value,
    can_review: bool,
    can_release: bool,
}

#[derive(Debug, thiserror::Error)]
pub(crate) enum Error {
    #[error("当前记录状态不允许操作")]
    Conflict,
    #[error("钱包风控数据操作失败")]
    Storage(#[from] sqlx::Error),
    #[error("钱包风控预占申请失败")]
    Reservation(#[from] refund::Error),
}

struct Application {
    user: u64,
    cents: i64,
}

/// 风控列表只读取具有关联冻结的申请。按钮资格来自当前管理员权限及业务状态。
pub(crate) async fn list(
    pool: &MySqlPool,
    page: &Page,
    reviewed: bool,
    access: Access,
) -> Result<(Vec<Listed>, i64), sqlx::Error> {
    let total: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM wallet_refund_request r
         JOIN wallet_risk_freeze_link l ON l.request_id = r.request_id
         LEFT JOIN wallet_risk_review v ON v.request_id = r.request_id
         WHERE (v.request_id IS NOT NULL) = ?",
    )
    .bind(reviewed)
    .fetch_one(pool)
    .await?;
    let items = sqlx::query(
        "SELECT r.request_id, r.user_id, r.amount_cents, r.reason, r.created_at,
                v.response_json AS review_json, v.created_at AS review_created_at,
                x.response_json AS release_json, x.created_at AS release_created_at,
                CAST(f.status AS CHAR) AS freeze_status, f.trigger_rule
         FROM wallet_refund_request r JOIN wallet_risk_freeze_link l ON l.request_id = r.request_id
         LEFT JOIN wallet_risk_review v ON v.request_id = r.request_id
         LEFT JOIN wallet_risk_release x ON x.request_id = r.request_id
         LEFT JOIN risk_freeze_log f ON f.id = l.freeze_id
         WHERE (v.request_id IS NOT NULL) = ? ORDER BY r.created_at DESC, r.request_id LIMIT ? OFFSET ?",
    )
    .bind(reviewed)
    .bind(page.size)
    .bind(page.offset())
    .try_map(|row: MySqlRow| {
        let user: u64 = row.try_get("user_id")?;
        let review = read_receipt(&row, "review_json")?;
        let release = read_receipt(&row, "release_json")?;
        let freeze_status: Option<String> = row.try_get("freeze_status")?;
        let trigger: Option<String> = row.try_get("trigger_rule")?;
        let can_release = access.release
            && !review.is_null()
            && release.is_null()
            && freeze_status.as_deref() == Some("frozen")
            && trigger.as_deref() == Some(FREQUENCY);
        Ok(Listed {
            request_id: row.try_get("request_id")?,
            user_id: user.to_string(),
            amount_cents: row.try_get("amount_cents")?,
            reason: row.try_get("reason")?,
            created_at: row.try_get::<PrimitiveDateTime, _>("created_at")?.assume_utc(),
            review_created_at: optional_time(&row, "review_created_at")?,
            release_created_at: optional_time(&row, "release_created_at")?,
            freeze_status,
            freeze_linked: true,
            review,
            release,
            can_review: access.review,
            can_release,
        })
    })
    .fetch_all(pool)
    .await?;
    Ok((items, total))
}

fn read_receipt(row: &MySqlRow, name: &str) -> Result<Value, sqlx::Error> {
    Ok(row
        .try_get::<Option<Json<Value>>, _>(name)?
        .map(|Json(value)| value)
        .unwrap_or_default())
}

fn optional_time(row: &MySqlRow, name: &str) -> Result<Option<OffsetDateTime>, sqlx::Error> {
    Ok(row
        .try_get::<Option<PrimitiveDateTime>, _>(name)?
        .map(PrimitiveDateTime::assume_utc))
}

/// 申请行串行化审核与解冻。批准时再依次取得钱包、来源支付及退款锁。
pub(crate) async fn review(
    pool: &MySqlPool,
    actor: &Actor<'_>,
    id: &str,
    approved: bool,
    comment: &str,
) -> Result<Value, Error> {
    let mut tx = begin_read_committed(pool).await?;
    let request = application(&mut tx, id).await?;
    let previous = sqlx::query_as::<_, (u64, bool, String, Json<Value>)>(
        "SELECT actor_id, approved, comment, response_json FROM wallet_risk_review WHERE request_id = ?",
    ).bind(id).fetch_optional(&mut *tx).await?;
    if let Some((owner, accepted, note, Json(reply))) = previous {
        if owner != actor.id || accepted != approved || note != comment {
            return Err(Error::Conflict);
        }
        tx.commit().await?;
        return Ok(reply);
    }
    let linked: bool = sqlx::query_scalar(
        "SELECT EXISTS (SELECT 1 FROM wallet_risk_freeze_link l
         JOIN risk_freeze_log f ON f.id = l.freeze_id
         WHERE l.request_id = ? AND f.user_id = ? AND f.trigger_rule = ?)",
    )
    .bind(id)
    .bind(request.user)
    .bind(FREQUENCY)
    .fetch_one(&mut *tx)
    .await?;
    if !linked {
        return Err(Error::Conflict);
    }
    if approved {
        let mut wallet = lock(&mut tx, request.user).await?;
        refund::reserve(
            &mut tx,
            &mut wallet,
            id,
            request.cents,
            "wallet risk approved",
        )
        .await?;
    }
    let reply = json!({"actor_id": actor.id.to_string(),"approved": approved,"comment": comment});
    sqlx::query(
        "INSERT INTO wallet_risk_review (request_id, actor_id, approved, comment, response_json)
         VALUES (?, ?, ?, ?, ?)",
    )
    .bind(id)
    .bind(actor.id)
    .bind(approved)
    .bind(comment)
    .bind(Json(&reply))
    .execute(&mut *tx)
    .await?;
    audit::append(
        &mut tx,
        actor,
        Change {
            module: "wallet_risk",
            action: "review",
            target_id: request.user,
            request_id: id,
            before: serde_json::Value::Null,
            after: json!({"request_id": id, "review": reply}),
        },
    )
    .await?;
    tx.commit().await?;
    Ok(reply)
}

/// 只解冻本申请的频次冻结。仍有其他冻结或用户停用时保留钱包限制。
pub(crate) async fn release(
    pool: &MySqlPool,
    actor: &Actor<'_>,
    id: &str,
    comment: &str,
) -> Result<Value, Error> {
    let mut tx = begin_read_committed(pool).await?;
    let request = application(&mut tx, id).await?;
    let previous = sqlx::query_as::<_, (u64, String, Json<Value>)>(
        "SELECT actor_id, comment, response_json FROM wallet_risk_release WHERE request_id = ?",
    )
    .bind(id)
    .fetch_optional(&mut *tx)
    .await?;
    if let Some((owner, note, Json(reply))) = previous {
        if owner != actor.id || note != comment {
            return Err(Error::Conflict);
        }
        tx.commit().await?;
        return Ok(reply);
    }
    let reviewed: bool =
        sqlx::query_scalar("SELECT EXISTS (SELECT 1 FROM wallet_risk_review WHERE request_id = ?)")
            .bind(id)
            .fetch_one(&mut *tx)
            .await?;
    if !reviewed {
        return Err(Error::Conflict);
    }
    let wallet = lock(&mut tx, request.user).await?;
    let (freeze, owner, status, trigger): (u64, u64, String, String) = sqlx::query_as(
        "SELECT f.id, f.user_id, CAST(f.status AS CHAR), f.trigger_rule
         FROM risk_freeze_log f JOIN wallet_risk_freeze_link l ON l.freeze_id = f.id
         WHERE l.request_id = ? FOR UPDATE OF f",
    )
    .bind(id)
    .fetch_one(&mut *tx)
    .await?;
    if owner != request.user || status != "frozen" || trigger != FREQUENCY {
        return Err(Error::Conflict);
    }
    sqlx::query("UPDATE risk_freeze_log SET status = 'unfrozen', unfreeze_at = UTC_TIMESTAMP(3) WHERE id = ?")
        .bind(freeze).execute(&mut *tx).await?;
    let remaining: Vec<u64> = sqlx::query_scalar(
        "SELECT id FROM risk_freeze_log WHERE user_id = ? AND status = 'frozen' FOR UPDATE",
    )
    .bind(request.user)
    .fetch_all(&mut *tx)
    .await?;
    let user_status: String = sqlx::query_scalar(
        "SELECT CAST(status AS CHAR) FROM user WHERE id = ? AND deleted_at IS NULL",
    )
    .bind(request.user)
    .fetch_one(&mut *tx)
    .await?;
    let active = remaining.is_empty() && user_status == "active";
    if active {
        sqlx::query(
            "UPDATE wallet_account SET status = 'active', version = version + 1 WHERE id = ?",
        )
        .bind(wallet.id())
        .execute(&mut *tx)
        .await?;
    }
    let reply =
        json!({"actor_id": actor.id.to_string(),"comment": comment, "wallet_active": active});
    sqlx::query(
        "INSERT INTO wallet_risk_release (request_id, actor_id, comment, response_json)
         VALUES (?, ?, ?, ?)",
    )
    .bind(id)
    .bind(actor.id)
    .bind(comment)
    .bind(Json(&reply))
    .execute(&mut *tx)
    .await?;
    audit::append(
        &mut tx,
        actor,
        Change {
            module: "wallet_risk",
            action: "release",
            target_id: request.user,
            request_id: id,
            before: serde_json::Value::Null,
            after: json!({"request_id": id, "release": reply}),
        },
    )
    .await?;
    tx.commit().await?;
    Ok(reply)
}

async fn application(
    tx: &mut Transaction<'_, MySql>,
    id: &str,
) -> Result<Application, sqlx::Error> {
    sqlx::query(
        "SELECT user_id, amount_cents FROM wallet_refund_request WHERE request_id = ? FOR UPDATE",
    )
    .bind(id)
    .try_map(|row: MySqlRow| {
        Ok(Application {
            user: row.try_get("user_id")?,
            cents: row.try_get("amount_cents")?,
        })
    })
    .fetch_one(&mut **tx)
    .await
}
