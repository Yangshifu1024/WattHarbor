//! 在线卡状态、用户归属及设备可用余额。

pub(crate) mod management;
mod swipe;
pub(crate) use swipe::run;

use axum::{
    Extension, Router,
    extract::{RawQuery, State},
    http::StatusCode,
    middleware,
    response::Response,
    routing::get,
};
use backend_infra::{
    http::{RequestId, authenticate, bad_request, respond, token_digest},
    mysql::begin_read_committed,
};
use serde::Serialize;
use serde_json::Value;
use sqlx::{MySql, MySqlPool, Row, Transaction, mysql::MySqlRow};

use crate::{charging::pricing::Catalogue, discovery::Discovery, paging};

#[derive(Serialize)]
pub(crate) struct Card {
    id: u64,
    card_no: String,
    user_id: String,
    status: String,
}

#[derive(Serialize)]
pub(crate) struct Balance {
    pub valid: bool,
    pub balance_cents: i64,
}

pub(crate) fn internal_router(
    db: MySqlPool,
    discovery: Discovery,
    catalogue: Catalogue,
    token: &str,
) -> Router {
    Router::new()
        .route("/api/v1/internal/cards/balance", get(balance_handler))
        .route_layer(middleware::from_fn_with_state(
            token_digest(token),
            authenticate,
        ))
        .with_state(db.clone())
        .merge(swipe::router(db, discovery, catalogue, token))
}

pub(crate) async fn list(db: &MySqlPool, user: u64) -> Result<Vec<Card>, sqlx::Error> {
    sqlx::query(
        "SELECT id, card_no, user_id, CAST(status AS CHAR) AS status FROM online_card
         WHERE user_id = ? AND status <> 'unbound'",
    )
    .bind(user)
    .try_map(read_card)
    .fetch_all(db)
    .await
}

fn read_card(row: MySqlRow) -> Result<Card, sqlx::Error> {
    let user: u64 = row.try_get("user_id")?;
    Ok(Card {
        id: row.try_get("id")?,
        card_no: row.try_get("card_no")?,
        user_id: user.to_string(),
        status: row.try_get("status")?,
    })
}

#[derive(Clone, Copy, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub(crate) enum UserStatus {
    Lost,
    Unbound,
}

impl UserStatus {
    pub(crate) fn as_str(self) -> &'static str {
        match self {
            Self::Lost => "lost",
            Self::Unbound => "unbound",
        }
    }
}

/// 锁定卡的当前归属，状态和用户审计在同一事务提交。
pub(crate) async fn change(
    db: &MySqlPool,
    card: &str,
    user: u64,
    status: UserStatus,
) -> Result<(), sqlx::Error> {
    if card.is_empty() || card.len() > 64 || !card.is_ascii() {
        return Err(sqlx::Error::RowNotFound);
    }
    let mut tx = begin_read_committed(db).await?;
    let id: u64 = sqlx::query_scalar(
        "SELECT id FROM online_card WHERE card_no = ? AND user_id = ? AND status <> 'unbound' FOR UPDATE",
    )
    .bind(card)
    .bind(user)
    .fetch_one(&mut *tx)
    .await?;
    let status = status.as_str();
    set_status(&mut tx, id, status).await?;
    audit(
        &mut tx,
        id,
        user,
        &format!("user_{status}"),
        &format!("用户主动{status}"),
    )
    .await?;
    tx.commit().await
}

async fn set_status(
    tx: &mut Transaction<'_, MySql>,
    card: u64,
    status: &str,
) -> Result<(), sqlx::Error> {
    sqlx::query("UPDATE online_card SET status = ? WHERE id = ?")
        .bind(status)
        .bind(card)
        .execute(&mut **tx)
        .await?;
    Ok(())
}

async fn audit(
    tx: &mut Transaction<'_, MySql>,
    card: u64,
    actor: u64,
    action: &str,
    reason: &str,
) -> Result<(), sqlx::Error> {
    sqlx::query(
        "INSERT INTO online_card_audit (card_id, actor_id, action, detail) VALUES (?, ?, ?, ?)",
    )
    .bind(card)
    .bind(actor)
    .bind(action)
    .bind(reason)
    .execute(&mut **tx)
    .await?;
    Ok(())
}

pub(crate) fn valid_number(card: &str) -> bool {
    (1..=19).contains(&card.len())
        && !card.starts_with('0')
        && card.bytes().all(|byte| byte.is_ascii_digit())
}

/// 设备余额同时要求卡、用户和钱包有效，金额以分为单位。
pub(crate) async fn balance(db: &MySqlPool, card: &str) -> Result<Balance, sqlx::Error> {
    let available: Option<i64> = sqlx::query_scalar(
        "SELECT w.balance_cents - w.frozen_cents FROM online_card c
         JOIN user u ON u.id = c.user_id AND u.status = 'active' AND u.deleted_at IS NULL
         JOIN wallet_account w ON w.user_id = c.user_id AND w.status = 'active' AND w.deleted_at IS NULL
         WHERE c.card_no = ? AND c.status = 'active' LIMIT 1",
    )
    .bind(card)
    .fetch_optional(db)
    .await?;
    Ok(Balance {
        valid: available.is_some(),
        balance_cents: available.unwrap_or_default().max(0),
    })
}

async fn balance_handler(
    State(db): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    RawQuery(query): RawQuery,
) -> Response {
    let raw = query.as_deref().unwrap_or_default();
    let number = paging::query(raw, "card_no");
    let Some(card) = number.as_deref().filter(|number| valid_number(number)) else {
        return bad_request(&id, "卡号须为非零32位十进制整数", &[]);
    };
    match balance(&db, card).await {
        Ok(result) => respond(&id, StatusCode::OK, 0, "ok", result),
        Err(cause) => {
            tracing::warn!(%cause, "读取设备在线卡余额失败");
            respond(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5001,
                "卡状态及余额暂不可读取",
                Value::Null,
            )
        }
    }
}
