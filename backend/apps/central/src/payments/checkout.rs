//! 扫码支付先恢复同一请求，再读取设备和套餐。预占和支付必须一同提交。

use axum::{
    Extension,
    body::Bytes,
    extract::{State, rejection::BytesRejection},
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::{
    http::{RequestId, bad_request, respond},
    mysql::begin_read_committed,
};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use sqlx::{MySqlPool, Row, types::Json};
use time::{Duration, OffsetDateTime, PrimitiveDateTime};
use uuid::Uuid;

use super::{Payments, coupon, failure, prepay, repo::utc_millis};
use crate::{
    charging::pricing::{CheckoutError, CheckoutQuote, Estimate},
    discovery::code_valid,
    payment_channel::{PrepayParams, PrepayRequest},
    snowflake, user,
};

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct Request {
    client_request_id: String,
    port_id: String,
    offer_id: u64,
    /// 本次使用的发放记录。0 表示不使用优惠券。折扣由服务端计算，请求不接收金额。
    coupon_grant_id: u64,
}

#[derive(Serialize)]
struct Reply {
    intent_id: String,
    merchant_order_no: String,
    port_id: String,
    device_id: String,
    station_id: u64,
    electric_cents: i64,
    service_cents: i64,
    total_cents: i64,
    discount_cents: i64,
    payable_cents: i64,
    coupon_grant_id: u64,
    payment_params: PrepayParams,
    #[serde(with = "time::serde::rfc3339")]
    expires_at: OffsetDateTime,
}

struct Intent {
    id: String,
    merchant: String,
    payment: u64,
    openid: Vec<u8>,
    port: String,
    device: String,
    station: u64,
    estimate: Estimate,
    /// 服务端计算的折扣，单位分。0 表示未用券。
    discount: i64,
    /// 预占的发放记录。0 表示未用券。
    coupon: u64,
    expires: PrimitiveDateTime,
}

#[derive(Debug, thiserror::Error)]
enum Error {
    #[error("支付申请冲突、已经完成或已经过期")]
    Conflict,
    #[error("优惠券不可用")]
    Coupon(String),
    #[error("支付申请存储失败")]
    Storage(#[from] sqlx::Error),
    #[error("分配支付单号失败")]
    Number(#[from] snowflake::Error),
}

impl From<coupon::HoldError> for Error {
    fn from(cause: coupon::HoldError) -> Self {
        match cause {
            coupon::HoldError::Unavailable(reason) => Self::Coupon(reason),
            coupon::HoldError::Storage(cause) => Self::Storage(cause),
        }
    }
}

pub(super) async fn start(
    State(service): State<Payments>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    input: Result<Bytes, BytesRejection>,
) -> Response {
    let user = match user::require(&service.pool, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(error) => return error.authenticated_response(&id),
    };
    let Some(provider) = service.provider.as_ref() else {
        return failure(
            &id,
            StatusCode::SERVICE_UNAVAILABLE,
            5003,
            "payment provider unavailable",
        );
    };
    let Some(request) = input
        .ok()
        .and_then(|body| serde_json::from_slice::<Request>(&body).ok())
        .filter(|request| {
            request.client_request_id.len() <= 36
                && Uuid::parse_str(&request.client_request_id).is_ok()
                && code_valid(&request.port_id)
        })
    else {
        return bad_request(&id, "invalid payment request", &[]);
    };
    if request.offer_id == 0 {
        return bad_request(&id, "请选择后台发布的充电方案", &[]);
    }
    let intent = match replay(&service.pool, user, &request).await {
        Ok(Some(intent)) => intent,
        Err(error) => return storage_failure(&id, error),
        Ok(None) => {
            let quote = match service
                .catalogue
                .checkout(
                    &request.port_id,
                    request.offer_id,
                    OffsetDateTime::now_utc(),
                )
                .await
            {
                Ok(quote) => quote,
                Err(error) => return quote_failure(&id, error),
            };
            match reserve(&service.pool, user, &request, quote).await {
                Ok(intent) => intent,
                Err(Error::Conflict) => match replay(&service.pool, user, &request).await {
                    Ok(Some(intent)) => intent,
                    Ok(None) => return storage_failure(&id, Error::Conflict),
                    Err(error) => return storage_failure(&id, error),
                },
                Err(error) => return storage_failure(&id, error),
            }
        }
    };
    let Ok(openid) = std::str::from_utf8(&intent.openid) else {
        return storage_failure(&id, Error::Conflict);
    };
    let expires_at = intent.expires.assume_utc();
    let Some(payable) = coupon::payable_cents(intent.estimate.total_cents, intent.discount) else {
        return storage_failure(&id, Error::Conflict);
    };
    let request = PrepayRequest {
        order_no: &intent.merchant,
        openid,
        cents: payable,
        expires_at,
    };
    let params =
        match prepay::prepare(&service.pool, Some(provider), intent.payment, &request).await {
            Ok(params) => params,
            Err(error) => {
                tracing::warn!(%error, "充电预支付暂不可用");
                return failure(
                    &id,
                    StatusCode::SERVICE_UNAVAILABLE,
                    3001,
                    "payment prepay unavailable",
                );
            }
        };
    respond(
        &id,
        StatusCode::OK,
        0,
        "ok",
        Reply {
            intent_id: intent.id,
            merchant_order_no: intent.merchant,
            port_id: intent.port,
            device_id: intent.device,
            station_id: intent.station,
            electric_cents: intent.estimate.electric_cents,
            service_cents: intent.estimate.service_cents,
            total_cents: intent.estimate.total_cents,
            discount_cents: intent.discount,
            payable_cents: payable,
            coupon_grant_id: intent.coupon,
            payment_params: params,
            expires_at,
        },
    )
}

/// 同一请求仅可读取原始端口、套餐、券和期限。金额与折扣从最初的快照恢复。
async fn replay(pool: &MySqlPool, user: u64, request: &Request) -> Result<Option<Intent>, Error> {
    let row = sqlx::query(
        "SELECT i.intent_id, i.merchant_order_no, i.payment_order_id, i.openid, i.port_code, i.device_id, \
         i.station_id, i.pricing_snapshot, i.discount_cents, i.expires_at, CAST(i.status AS CHAR) AS status, \
         i.total_cents, i.coupon_grant_id, i.offer_id, p.total_cents AS payable_cents \
         FROM charge_payment_intent i JOIN payment_order p ON p.id = i.payment_order_id AND p.deleted_at IS NULL \
         WHERE i.user_id = ? AND i.client_request_id = ?",
    )
    .bind(user)
    .bind(&request.client_request_id)
    .fetch_optional(pool)
    .await?;
    let Some(row) = row else { return Ok(None) };
    let total: i64 = row.try_get("total_cents")?;
    let coupon: u64 = row
        .try_get::<Option<u64>, _>("coupon_grant_id")?
        .unwrap_or(0);
    let offer: Option<u64> = row.try_get("offer_id")?;
    let expires: PrimitiveDateTime = row.try_get("expires_at")?;
    let port: String = row.try_get("port_code")?;
    let discount: i64 = row.try_get("discount_cents")?;
    let payable: i64 = row.try_get("payable_cents")?;
    if port != request.port_id
        || coupon != request.coupon_grant_id
        || offer != Some(request.offer_id)
        || row.try_get::<&str, _>("status")? != "initiated"
        || expires <= super::payment_now()
        || coupon::payable_cents(total, discount) != Some(payable)
    {
        return Err(Error::Conflict);
    }
    let Json(mut snapshot): Json<Value> = row.try_get("pricing_snapshot")?;
    let estimate: Estimate =
        serde_json::from_value(snapshot["estimate"].take()).map_err(|_| Error::Conflict)?;
    if estimate.total_cents != total || snapshot["offer"]["id"].as_u64() != offer {
        return Err(Error::Conflict);
    }
    Ok(Some(Intent {
        id: row.try_get("intent_id")?,
        merchant: row.try_get("merchant_order_no")?,
        payment: row.try_get("payment_order_id")?,
        openid: row.try_get("openid")?,
        port,
        device: row.try_get("device_id")?,
        station: row.try_get("station_id")?,
        estimate,
        discount,
        coupon,
        expires,
    }))
}

async fn reserve(
    pool: &MySqlPool,
    user: u64,
    request: &Request,
    quote: CheckoutQuote,
) -> Result<Intent, Error> {
    let mut tx = begin_read_committed(pool).await?;
    let expires =
        utc_millis(OffsetDateTime::now_utc() + Duration::minutes(5)).ok_or(Error::Conflict)?;
    let id = Uuid::new_v4().to_string();
    coupon::release_expired(&mut tx, user, Some(&quote.port.port_id)).await?;
    let discount = if request.coupon_grant_id == 0 {
        0
    } else {
        coupon::prepare_hold(
            &mut tx,
            user,
            request.coupon_grant_id,
            quote.estimate.total_cents,
        )
        .await?
    };
    let Some(payable) = coupon::payable_cents(quote.estimate.total_cents, discount) else {
        return Err(Error::Conflict);
    };
    let openid: Vec<u8> = sqlx::query_scalar(
        "SELECT openid FROM user WHERE id = ? AND status = 'active' AND deleted_at IS NULL",
    )
    .bind(user)
    .fetch_one(&mut *tx)
    .await?;
    if std::str::from_utf8(&openid).map_or(true, str::is_empty) {
        return Err(Error::Conflict);
    }
    let merchant = format!("P{}", snowflake::next(&mut tx).await?);
    // 序列锁让新支付的占用检查与其他创建请求有序，唯一键处理待支付占用冲突。
    let port = quote.port;
    if occupied_port(&mut tx, &port.port_id).await? {
        return Err(Error::Conflict);
    }
    let estimate = quote.estimate;
    let payment = sqlx::query(
        "INSERT INTO payment_order (order_no, biz_type, biz_id, user_id, pay_method, total_cents, status, expired_at, created_month) \
         VALUES (?, 'charge', 0, ?, 'wechat', ?, 'initiated', ?, UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)",
    )
    .bind(&merchant)
    .bind(user)
    .bind(payable)
    .bind(expires)
    .execute(&mut *tx)
    .await?
    .last_insert_id();
    let insertion = sqlx::query(
        "INSERT INTO charge_payment_intent (intent_id, client_request_id, merchant_order_no, payment_order_id, \
         user_id, openid, device_id, port_no, port_code, station_id, pricing_rule_id, pricing_rule_version, \
         pricing_snapshot, estimated_kwh, estimated_minutes, electric_cents, service_cents, total_cents, \
         discount_cents, coupon_grant_id, charge_mode, charge_quantity, status, expires_at, offer_id) \
         VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0.000, ?, ?, ?, ?, ?, ?, ?, ?, 'initiated', ?, ?)",
    )
    .bind(&id)
    .bind(&request.client_request_id)
    .bind(&merchant)
    .bind(payment)
    .bind(user)
    .bind(&openid)
    .bind(&port.device_id)
    .bind(port.port_no)
    .bind(&port.port_id)
    .bind(quote.station)
    .bind(quote.rule_id)
    .bind(quote.version)
    .bind(Json(&quote.snapshot))
    .bind(estimate.estimated_minutes)
    .bind(estimate.electric_cents)
    .bind(estimate.service_cents)
    .bind(estimate.total_cents)
    .bind(discount)
    .bind((request.coupon_grant_id > 0).then_some(request.coupon_grant_id))
    .bind(estimate.charge_mode)
    .bind(estimate.charge_quantity)
    .bind(expires)
    .bind(request.offer_id)
    .execute(&mut *tx)
    .await;
    match insertion {
        Err(sqlx::Error::Database(error)) if error.is_unique_violation() => {
            if error.message().contains("uk_active_coupon") {
                return Err(Error::Coupon("该券已预占在未完成的支付中".into()));
            }
            return Err(Error::Conflict);
        }
        Err(error) => return Err(error.into()),
        Ok(_) => {}
    }
    if request.coupon_grant_id > 0 {
        coupon::mark_reserved(&mut tx, user, request.coupon_grant_id, &id).await?;
    }
    tx.commit().await?;
    Ok(Intent {
        id,
        merchant,
        payment,
        openid,
        port: port.port_id,
        device: port.device_id,
        station: quote.station,
        estimate,
        discount,
        coupon: request.coupon_grant_id,
        expires,
    })
}

#[derive(Serialize)]
struct QuoteReply {
    electric_cents: i64,
    service_cents: i64,
    /// 套餐标价，单位分。
    total_cents: i64,
    /// 选中券的折扣，单位分。未选中或不可用时为 0。
    discount_cents: i64,
    /// 应向支付渠道收取的现金，单位分，至少为 1。
    payable_cents: i64,
    /// 实际采用的发放记录。0 表示本次不使用优惠券。
    coupon_grant_id: u64,
    /// 请求指定了券但未能使用时的原因。空字符串表示没有这个情况。
    selection_reason: String,
    items: Vec<QuoteItem>,
}

#[derive(Serialize)]
struct QuoteItem {
    grant_id: u64,
    name: String,
    discount_type: String,
    discount_cents: i64,
    payable_cents: i64,
    usable: bool,
    reason: String,
}

/// quote 按端口和套餐给出服务端可用券、折扣和实付。请求指定的券不可用时不采用，并返回原因。
pub(super) async fn quote(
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
        .filter(|request| {
            (request.client_request_id.is_empty()
                || (request.client_request_id.len() <= 36
                    && Uuid::parse_str(&request.client_request_id).is_ok()))
                && code_valid(&request.port_id)
        })
    else {
        return bad_request(&id, "invalid coupon quote", &[]);
    };
    if request.offer_id == 0 {
        return bad_request(&id, "请选择后台发布的充电方案", &[]);
    }
    let priced = match service
        .catalogue
        .checkout(
            &request.port_id,
            request.offer_id,
            OffsetDateTime::now_utc(),
        )
        .await
    {
        Ok(quote) => quote,
        Err(error) => return quote_failure(&id, error),
    };
    let reply = match quoted(
        &service.pool,
        user,
        request.coupon_grant_id,
        &priced.estimate,
    )
    .await
    {
        Ok(reply) => reply,
        Err(error) => return storage_failure(&id, error),
    };
    respond(&id, StatusCode::OK, 0, "ok", reply)
}

/// quoted 先释放该用户已过期的预占，再按标价计算每张券。事务在读完后提交。
async fn quoted(
    pool: &MySqlPool,
    user: u64,
    selected: u64,
    estimate: &Estimate,
) -> Result<QuoteReply, Error> {
    let mut tx = begin_read_committed(pool).await?;
    coupon::release_expired(&mut tx, user, None).await?;
    let items = coupon::list_for_checkout(&mut tx, user, estimate.total_cents).await?;
    tx.commit().await?;
    let chosen = items
        .iter()
        .find(|item| item.grant_id == selected && item.usable);
    let (discount, coupon_id, selection_reason) = match (selected, chosen) {
        (0, _) => (0, 0, String::new()),
        (_, Some(item)) => (item.discount_cents, item.grant_id, String::new()),
        (_, None) => (
            0,
            0,
            items
                .iter()
                .find(|item| item.grant_id == selected)
                .map(|item| item.reason.clone())
                .unwrap_or_else(|| "优惠券不存在或已失效".into()),
        ),
    };
    let payable = coupon::payable_cents(estimate.total_cents, discount).ok_or(Error::Conflict)?;
    Ok(QuoteReply {
        electric_cents: estimate.electric_cents,
        service_cents: estimate.service_cents,
        total_cents: estimate.total_cents,
        discount_cents: discount,
        payable_cents: payable,
        coupon_grant_id: coupon_id,
        selection_reason,
        items: items
            .into_iter()
            .map(|item| QuoteItem {
                grant_id: item.grant_id,
                name: item.name,
                discount_type: item.discount_type,
                discount_cents: item.discount_cents,
                payable_cents: item.payable_cents,
                usable: item.usable,
                reason: item.reason,
            })
            .collect(),
    })
}

/// 扫码预付和刷卡创建在取得序列锁后使用同一占用口径。
pub(crate) async fn occupied_port(
    tx: &mut sqlx::Transaction<'_, sqlx::MySql>,
    port: &str,
) -> Result<bool, sqlx::Error> {
    sqlx::query_scalar(
        "SELECT EXISTS (SELECT 1 FROM charge_payment_intent i LEFT JOIN charge_order c ON c.id = i.charge_order_id
         WHERE i.port_code = ? AND ((i.status = 'initiated' AND i.expires_at > UTC_TIMESTAMP(3))
           OR (i.status = 'paid' AND c.business_status IN ('pending_start','charging'))))",
    )
    .bind(port)
    .fetch_one(&mut **tx)
    .await
}

fn quote_failure(id: &RequestId, error: CheckoutError) -> Response {
    let (status, code, message) = match &error {
        CheckoutError::NotFound => (StatusCode::NOT_FOUND, 1004, "port not found"),
        CheckoutError::Gateway(cause) => {
            tracing::warn!(error = %cause, "扫码下单读取设备失败");
            (StatusCode::SERVICE_UNAVAILABLE, 5003, "gateway unavailable")
        }
        CheckoutError::Paused => (StatusCode::CONFLICT, 2001, "设备已暂停服务，请选择其他设备"),
        CheckoutError::Port => (StatusCode::CONFLICT, 2001, "port unavailable"),
        CheckoutError::Pricing => (StatusCode::CONFLICT, 2004, "pricing unavailable"),
        CheckoutError::Storage(cause) => {
            tracing::warn!(error = %cause, "扫码下单读取计价配置失败");
            (
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "pricing storage unavailable",
            )
        }
        CheckoutError::Offer => (StatusCode::CONFLICT, 2004, "充电方案已下架"),
        CheckoutError::Protocol(message) => (StatusCode::CONFLICT, 2009, message.as_str()),
        CheckoutError::Estimate => return bad_request(id, "invalid charging estimate", &[]),
    };
    failure(id, status, code, message)
}

fn storage_failure(id: &RequestId, error: Error) -> Response {
    match error {
        Error::Conflict => failure(id, StatusCode::CONFLICT, 2001, "payment intent unavailable"),
        Error::Coupon(message) => failure(id, StatusCode::CONFLICT, 2001, &message),
        error => {
            tracing::warn!(%error, "保存扫码支付申请失败");
            failure(
                id,
                StatusCode::SERVICE_UNAVAILABLE,
                5001,
                "payment storage unavailable",
            )
        }
    }
}
