//! 创建充值申请，提交后生成或恢复原支付单的渠道参数。

use axum::{
    Extension,
    body::Bytes,
    extract::{State, rejection::BytesRejection},
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::{
    http::{FieldError, RequestId, bad_request, respond},
    mysql::begin_read_committed,
};
use serde::{Deserialize, Serialize};
use sqlx::{MySql, MySqlPool, Row, Transaction, types::Json};
use time::{Duration, OffsetDateTime, PrimitiveDateTime};
use uuid::Uuid;

use super::{Payments, failure, prepay};
use crate::{
    payment_channel::{PrepayParams, PrepayRequest},
    snowflake, user,
};

#[derive(Default, Deserialize, Serialize)]
#[serde(default)]
struct Request {
    request_id: String,
    amount_cents: i64,
}

#[derive(Serialize)]
struct Reply {
    request_id: String,
    payment_order_id: u64,
    merchant_order_no: String,
    amount_cents: i64,
    status: String,
    can_pay: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    payment_params: Option<PrepayParams>,
}

struct Payment {
    id: u64,
    number: String,
    status: String,
    expires: Option<PrimitiveDateTime>,
}

#[derive(Debug, thiserror::Error)]
enum Error {
    #[error("充值请求号或钱包状态冲突")]
    Conflict,
    #[error("充值申请存储失败")]
    Storage(#[from] sqlx::Error),
    #[error("分配充值单号失败")]
    Number(#[from] snowflake::Error),
}

pub(super) async fn create(
    State(service): State<Payments>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    input: Result<Bytes, BytesRejection>,
) -> Response {
    let user = match user::require(&service.pool, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(error) => return error.authenticated_response(&id),
    };
    let Some(request) = input
        .ok()
        .and_then(|body| serde_json::from_slice::<Request>(&body).ok())
    else {
        return bad_request(&id, "请求体无效", &[]);
    };
    let mut invalid = Vec::new();
    if request.request_id.len() > 36 || Uuid::parse_str(&request.request_id).is_err() {
        invalid.push(FieldError {
            field: "request_id",
            rule: "uuid",
        });
    }
    if !(100..=5_000_000).contains(&request.amount_cents) {
        invalid.push(FieldError {
            field: "amount_cents",
            rule: "100..5000000",
        });
    }
    if !invalid.is_empty() {
        return bad_request(&id, "充值参数不合法", &invalid);
    }
    let (payment, openid) = match reserve(&service.pool, user, &request).await {
        Ok(found) => found,
        Err(Error::Conflict) => {
            return failure(&id, StatusCode::CONFLICT, 2009, "请求号冲突或钱包已冻结");
        }
        Err(Error::Storage(sqlx::Error::RowNotFound)) => {
            return failure(&id, StatusCode::NOT_FOUND, 1004, "记录不存在");
        }
        Err(error) => {
            tracing::warn!(%error, "保存充值申请失败");
            return failure(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法保存，请稍后重试",
            );
        }
    };
    let active = payment
        .expires
        .map(PrimitiveDateTime::assume_utc)
        .filter(|expires| payment.status == "initiated" && *expires > OffsetDateTime::now_utc());
    let params = if let Some(expires_at) = active {
        let prepay_request = PrepayRequest {
            order_no: &payment.number,
            openid: &openid,
            cents: request.amount_cents,
            expires_at,
        };
        match prepay::prepare(
            &service.pool,
            service.provider.as_ref(),
            payment.id,
            &prepay_request,
        )
        .await
        {
            Ok(params) => Some(params),
            Err(prepay::Error::Disabled) => {
                return failure(&id, StatusCode::SERVICE_UNAVAILABLE, 5003, "支付渠道未配置");
            }
            Err(error) => {
                tracing::warn!(%error, "充值预支付暂不可用");
                return failure(
                    &id,
                    StatusCode::SERVICE_UNAVAILABLE,
                    5003,
                    "支付渠道暂不可用，请重试同一充值单",
                );
            }
        }
    } else {
        None
    };
    respond(
        &id,
        StatusCode::OK,
        0,
        "ok",
        Reply {
            request_id: request.request_id,
            payment_order_id: payment.id,
            merchant_order_no: payment.number,
            amount_cents: request.amount_cents,
            status: payment.status,
            can_pay: active.is_some(),
            payment_params: params,
        },
    )
}

/// 锁定用户及钱包后再读原申请。跨用户撞同一请求号由唯一键仲裁，支付单跟随回滚。
async fn reserve(
    pool: &MySqlPool,
    user: u64,
    request: &Request,
) -> Result<(Payment, String), Error> {
    let mut tx = begin_read_committed(pool).await?;
    let source: Option<(Vec<u8>, String)> = sqlx::query_as(
        "SELECT openid, CAST(status AS CHAR) FROM user WHERE id = ? AND deleted_at IS NULL FOR UPDATE",
    ).bind(user).fetch_optional(&mut *tx).await?;
    let (openid, status) = source.ok_or(Error::Conflict)?;
    let openid = String::from_utf8(openid).map_err(|_| Error::Conflict)?;
    if status != "active" || openid.is_empty() {
        return Err(Error::Conflict);
    }
    let wallet: Option<String> = sqlx::query_scalar(
        "SELECT CAST(status AS CHAR) FROM wallet_account WHERE user_id = ? AND deleted_at IS NULL FOR UPDATE",
    ).bind(user).fetch_optional(&mut *tx).await?;
    match wallet.as_deref() {
        Some("active") => {}
        Some(_) => return Err(Error::Conflict),
        None => {
            sqlx::query(
                "INSERT INTO wallet_account (user_id,balance_cents,frozen_cents,status) VALUES (?,0,0,'active')",
            ).bind(user).execute(&mut *tx).await?;
        }
    }
    let prior: Option<(u64, i64, Option<u64>)> = sqlx::query_as(
        "SELECT user_id, amount_cents, payment_order_id FROM wallet_recharge_request WHERE request_id = ?",
    ).bind(&request.request_id).fetch_optional(&mut *tx).await?;
    let payment = if let Some((owner, amount, payment)) = prior {
        if owner != user || amount != request.amount_cents {
            return Err(Error::Conflict);
        }
        load(&mut tx, user, amount, payment.ok_or(Error::Conflict)?).await?
    } else {
        let payment = new_payment(&mut tx, user, request.amount_cents).await?;
        let result = sqlx::query(
            "INSERT INTO wallet_recharge_request (request_id, user_id, amount_cents, payment_order_id, request_json) \
             VALUES (?, ?, ?, ?, ?)",
        ).bind(&request.request_id).bind(user).bind(request.amount_cents).bind(payment.id)
            .bind(Json(request)).execute(&mut *tx).await;
        match result {
            Err(sqlx::Error::Database(error)) if error.is_unique_violation() => {
                return Err(Error::Conflict);
            }
            Err(error) => return Err(error.into()),
            Ok(_) => payment,
        }
    };
    tx.commit().await?;
    Ok((payment, openid))
}

async fn load(
    tx: &mut Transaction<'_, MySql>,
    user: u64,
    cents: i64,
    id: u64,
) -> Result<Payment, sqlx::Error> {
    sqlx::query(
        "SELECT id, order_no, CAST(status AS CHAR) AS status, expired_at FROM payment_order \
         WHERE id = ? AND user_id = ? AND total_cents = ? AND biz_type = 'wallet_recharge' \
         AND pay_method = 'wechat' AND deleted_at IS NULL LIMIT 1",
    )
    .bind(id)
    .bind(user)
    .bind(cents)
    .try_map(|row: sqlx::mysql::MySqlRow| {
        Ok(Payment {
            id: row.try_get("id")?,
            number: row.try_get("order_no")?,
            status: row.try_get("status")?,
            expires: row.try_get("expired_at")?,
        })
    })
    .fetch_one(&mut **tx)
    .await
}

async fn new_payment(
    tx: &mut Transaction<'_, MySql>,
    user: u64,
    cents: i64,
) -> Result<Payment, Error> {
    let number = format!("P{}", snowflake::next(tx).await?);
    let at = super::payment_now();
    let expires = at + Duration::minutes(30);
    let payment = sqlx::query(
        "INSERT INTO payment_order (order_no, biz_type, biz_id, user_id, pay_method, total_cents, status, expired_at, created_month) \
         VALUES (?, 'wallet_recharge', 0, ?, 'wechat', ?, 'initiated', ?, UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)",
    ).bind(&number).bind(user).bind(cents).bind(expires).execute(&mut **tx).await?;
    Ok(load(tx, user, cents, payment.last_insert_id()).await?)
}
