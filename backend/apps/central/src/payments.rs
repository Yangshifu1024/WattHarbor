//! 付款成功入口。已验证的渠道身份和已保存的意图是唯一到账依据。
//! 微信通知中金额、openid 或请求摘要与意向永久不一致时返回 204 且不入账。
//! 支付单缺失、状态竞争和存储失败返回 503，以便微信重试。

mod checkout;
mod coupon;
mod prepay;
mod recharge;
mod repo;
pub(crate) mod view;

pub(crate) use checkout::occupied_port;
pub(crate) use coupon::{RestoreError, restore_full_refund};
pub(crate) use repo::charge_number;

use std::sync::Arc;

use axum::{
    Extension, Router,
    body::Bytes,
    extract::{DefaultBodyLimit, State, rejection::BytesRejection},
    http::{HeaderMap, StatusCode},
    middleware,
    response::{IntoResponse, Response},
    routing::post,
};
use backend_infra::http::{RequestId, authenticate, respond, token_digest};
use redis::aio::ConnectionManager;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use sqlx::MySqlPool;
use time::{OffsetDateTime, PrimitiveDateTime};

use crate::{
    charging::pricing::Catalogue,
    jwt::Jwt,
    payment_channel::{Provider, VerifiedPayment},
    user,
};

/// 已验签通知与已保存支付意向的永久差异。同一报文重试结果不变，且不得入账。
/// 不包含支付单缺失、唯一键竞争和锁内状态变化；那些情况仍是 [`Error::Conflict`] 或 [`Error::Storage`]。
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum MismatchKind {
    /// 通知金额与支付单、充值申请或意向应付金额不一致，单位为人民币分。
    Amount,
    /// 通知付款人与充电意向或充值用户保存的 openid 不一致。日志只记录类别名，不记录 openid。
    Openid,
    /// 同一渠道交易号已保存的请求摘要与本次通知摘要不一致。
    Digest,
}

impl MismatchKind {
    /// 日志使用的稳定类别名。取值只有 `amount`、`openid`、`digest`，不是 openid 或金额本身。
    fn as_str(self) -> &'static str {
        match self {
            Self::Amount => "amount",
            Self::Openid => "openid",
            Self::Digest => "digest",
        }
    }
}

#[derive(Debug, thiserror::Error)]
enum Error {
    /// 本次通知不能按当前持久状态入账，但同一报文稍后可能成功。
    /// 到账事务中包括支付单或意向不存在、唯一键竞争和锁内状态变化。
    /// 扫码下单和充值申请仍用该错误表示各自的业务冲突。
    #[error("已验证付款与原支付申请不一致")]
    Conflict,
    /// 通知与已保存意向永久不一致。微信侧应停止重试，本地不得入账。
    #[error("已验证付款与原支付申请永久不一致")]
    Mismatch(MismatchKind),
    #[error("冻结优惠券无法核销")]
    Coupon,
    #[error("充电订单号冲突或设备编号无效")]
    OrderNumber,
    #[error("保存到账的数据库操作失败")]
    Storage(#[from] sqlx::Error),
    #[error("钱包充值无法入账")]
    Wallet(#[from] crate::wallet::Error),
    #[error("钱包充值活动发券失败")]
    Marketing(#[from] crate::marketing::Error),
}

#[derive(Default, Serialize)]
struct Reply {
    #[serde(skip_serializing_if = "Option::is_none")]
    charge_order_id: Option<u64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    charge_order_no: Option<String>,
    refund_required: bool,
    replayed: bool,
}

#[derive(Clone)]
pub struct Payments {
    pool: MySqlPool,
    cache: ConnectionManager,
    jwt: Arc<Jwt>,
    catalogue: Catalogue,
    provider: Option<Provider>,
    app: Option<String>,
}

impl Payments {
    pub fn new(
        pool: MySqlPool,
        cache: ConnectionManager,
        jwt: Arc<Jwt>,
        catalogue: Catalogue,
        provider: Option<Provider>,
        app: Option<String>,
    ) -> Self {
        Self {
            pool,
            cache,
            jwt,
            catalogue,
            provider,
            app,
        }
    }

    pub fn public_router(&self) -> Router {
        let router = Router::new()
            .route("/api/v1/user/wallet/recharge", post(recharge::create))
            .route("/api/v1/user/scan/start", post(checkout::start))
            .route("/api/v1/user/scan/coupon-quote", post(checkout::quote))
            .layer(DefaultBodyLimit::max(16 << 10));
        let router = match self.provider.as_ref().map(Provider::name) {
            Some("wechat_direct") => router.route(
                "/api/v1/public/payments/wechat/callback",
                post(notified).layer(DefaultBodyLimit::max(1 << 20)),
            ),
            Some("simulation") => router.route(
                "/api/v1/user/development/payments/confirm",
                post(confirm_user).layer(DefaultBodyLimit::max(16 << 10)),
            ),
            _ => router,
        };
        router.with_state(self.clone())
    }

    pub fn internal_router(&self, token: &str) -> Router {
        if !matches!(self.provider, Some(Provider::Simulation)) {
            return Router::new();
        }
        Router::new()
            .route(
                "/api/v1/internal/payments/simulate-success",
                post(confirm_intent).layer(DefaultBodyLimit::max(16 << 10)),
            )
            .route_layer(middleware::from_fn_with_state(
                token_digest(token),
                authenticate,
            ))
            .with_state(self.clone())
    }
}

/// notified 处理微信支付成功通知。先验签和解密，再按到账事务决定应答。
/// 入参正文是渠道原始报文。验签或报文无效时返回 400，不入账。
/// 永久不一致返回 204 空正文，表示通知已接收且不会入账，微信不再重试。
/// 记录缺失、状态竞争和存储失败返回 503，微信按失败应答重试。成功入账同样返回 204。
/// 响应不包含金额、openid 或内部单号。商户、应用、订单、渠道交易号和金额的入账前提不变。
async fn notified(
    State(service): State<Payments>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    input: Result<Bytes, BytesRejection>,
) -> Response {
    let Some(provider) = &service.provider else {
        return failure(
            &id,
            StatusCode::SERVICE_UNAVAILABLE,
            5003,
            "payment callback unavailable",
        );
    };
    let Ok(body) = input else {
        return failure(
            &id,
            StatusCode::BAD_REQUEST,
            3001,
            "invalid payment notification",
        );
    };
    let Ok(verified) = provider.verify_payment(&headers, &body).await else {
        return failure(
            &id,
            StatusCode::BAD_REQUEST,
            3001,
            "invalid payment notification",
        );
    };
    let notification_id = notification_label(&body);
    let order_no = order_label(&verified.order_no);
    match repo::apply(&service.pool, &verified).await {
        Ok(_) => StatusCode::NO_CONTENT.into_response(),
        Err(Error::Mismatch(kind)) => acknowledge_mismatch(&notification_id, &order_no, kind),
        Err(Error::Conflict) => {
            tracing::warn!(
                notification_id,
                order_no,
                category = "retryable",
                "支付通知因记录缺失或状态竞争未入账"
            );
            failure(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5001,
                "payment persistence unavailable",
            )
        }
        Err(error) => {
            tracing::warn!(%error, notification_id, order_no, "支付通知到账失败");
            failure(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5001,
                "payment persistence unavailable",
            )
        }
    }
}

/// acknowledge_mismatch 记录永久不一致并返回 204 空响应。
/// 入参 `notification_id` 是已筛过的微信通知编号，`order_no` 是商户单号，`kind` 是冲突类别。
/// 日志只有这三个字段和固定消息。返回值没有正文，也不包含金额、openid 或内部单号。
fn acknowledge_mismatch(notification_id: &str, order_no: &str, kind: MismatchKind) -> Response {
    let category = kind.as_str();
    tracing::warn!(
        notification_id,
        order_no,
        category,
        "支付通知与已保存意向永久不一致，不入账"
    );
    StatusCode::NO_CONTENT.into_response()
}

/// notification_label 从微信通知外层读取回调编号。
/// 入参是原始 JSON。只接受 1～64 位字母、数字、下划线或连字符。缺失或不合规则时返回 `absent`，不返回原文。
fn notification_label(body: &[u8]) -> String {
    let Some(value) = serde_json::from_slice::<Value>(body).ok() else {
        return "absent".to_owned();
    };
    let Some(id) = value.get("id").and_then(Value::as_str) else {
        return "absent".to_owned();
    };
    let allowed = (1..=64).contains(&id.len())
        && id
            .bytes()
            .all(|byte| byte.is_ascii_alphanumeric() || byte == b'-' || byte == b'_');
    if allowed {
        id.to_owned()
    } else {
        "absent".to_owned()
    }
}

/// order_label 返回可写入日志的商户单号。超过 64 字节或含控制字符时返回 `invalid`，避免把报文原文写入日志。
fn order_label(order_no: &str) -> String {
    let allowed = (1..=64).contains(&order_no.len()) && !order_no.chars().any(char::is_control);
    if allowed {
        order_no.to_owned()
    } else {
        "invalid".to_owned()
    }
}

#[derive(Deserialize)]
struct SimulationRequest {
    merchant_order_no: String,
}

fn simulation(input: Result<Bytes, BytesRejection>) -> Option<String> {
    let input = input.ok()?;
    let request: SimulationRequest = serde_json::from_slice(&input).ok()?;
    (1..=64)
        .contains(&request.merchant_order_no.len())
        .then_some(request.merchant_order_no)
}

async fn confirm_intent(
    State(service): State<Payments>,
    Extension(id): Extension<RequestId>,
    input: Result<Bytes, BytesRejection>,
) -> Response {
    let Some(order) = simulation(input) else {
        return failure(
            &id,
            StatusCode::BAD_REQUEST,
            1005,
            "invalid simulation request",
        );
    };
    let lookup = sqlx::query_as::<_, (String, Vec<u8>, i64, Option<String>)>(
        "SELECT i.intent_id, i.openid, i.total_cents - i.discount_cents, JSON_UNQUOTE(JSON_EXTRACT(p.params_json, '$.provider')) \
         FROM charge_payment_intent i LEFT JOIN charge_prepay p ON p.payment_order_id = i.payment_order_id \
         WHERE i.merchant_order_no = ?",
    ).bind(&order).fetch_optional(&service.pool).await;
    let (intent, openid, cents, provider) = match lookup {
        Ok(Some(row)) => row,
        Ok(None) => return failure(&id, StatusCode::NOT_FOUND, 1004, "payment intent not found"),
        Err(_) => {
            return failure(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5001,
                "payment intent unavailable",
            );
        }
    };
    if provider
        .as_deref()
        .is_some_and(|provider| provider != "simulation")
    {
        return failure(
            &id,
            StatusCode::CONFLICT,
            3001,
            "simulation payment conflict",
        );
    }
    let transaction = format!("SIMTX{intent}");
    confirm(
        &service,
        &id,
        order,
        transaction,
        openid,
        cents,
        OffsetDateTime::now_utc(),
    )
    .await
}

async fn confirm_user(
    State(service): State<Payments>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    input: Result<Bytes, BytesRejection>,
) -> Response {
    let user = match user::require(&service.pool, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(error) => return error.authenticated_response(&id),
    };
    let Some(order) = simulation(input) else {
        return failure(
            &id,
            StatusCode::BAD_REQUEST,
            1005,
            "invalid payment request",
        );
    };
    let lookup = sqlx::query_as::<_, (u64, Vec<u8>, i64, PrimitiveDateTime)>(
        "SELECT p.id, u.openid, p.total_cents, p.created_at FROM payment_order p \
         JOIN user u ON u.id = p.user_id AND u.deleted_at IS NULL \
         WHERE p.order_no = ? AND p.user_id = ? AND p.pay_method = 'wechat' AND p.deleted_at IS NULL LIMIT 1",
    ).bind(&order).bind(user).fetch_optional(&service.pool).await;
    let (payment, openid, cents, at) = match lookup {
        Ok(Some(row)) => row,
        Ok(None) => return failure(&id, StatusCode::NOT_FOUND, 1004, "payment not found"),
        Err(_) => {
            return failure(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5001,
                "payment unavailable",
            );
        }
    };
    let params: Result<Option<Option<String>>, _> = sqlx::query_scalar(
        "SELECT JSON_UNQUOTE(JSON_EXTRACT(params_json, '$.provider')) FROM charge_prepay WHERE payment_order_id = ?",
    ).bind(payment).fetch_optional(&service.pool).await;
    if !matches!(params, Ok(Some(Some(provider))) if provider == "simulation") {
        return failure(
            &id,
            StatusCode::CONFLICT,
            3001,
            "payment is not a simulated checkout",
        );
    }
    let transaction = format!("SIMH5{order}");
    confirm(
        &service,
        &id,
        order,
        transaction,
        openid,
        cents,
        at.assume_utc(),
    )
    .await
}

async fn confirm(
    service: &Payments,
    id: &RequestId,
    order_no: String,
    transaction: String,
    openid: Vec<u8>,
    cents: i64,
    at: OffsetDateTime,
) -> Response {
    let Some(app) = service.app.as_ref().filter(|value| !value.is_empty()) else {
        return failure(
            id,
            StatusCode::SERVICE_UNAVAILABLE,
            5001,
            "simulation persistence unavailable",
        );
    };
    let Ok(openid) = String::from_utf8(openid) else {
        return failure(
            id,
            StatusCode::SERVICE_UNAVAILABLE,
            5001,
            "simulation persistence unavailable",
        );
    };
    let verified = VerifiedPayment {
        provider: "simulation",
        merchant: "local-simulation".into(),
        app: app.clone(),
        order_no,
        transaction,
        openid,
        cents,
        at,
    };
    match repo::apply(&service.pool, &verified).await {
        Ok(reply) => respond(id, StatusCode::OK, 0, "ok", reply),
        // 模拟确认由调用方重试，不按微信通知应答。永久不一致和状态竞争都保持 409，响应不含 openid。
        Err(Error::Conflict | Error::Mismatch(_)) => failure(
            id,
            StatusCode::CONFLICT,
            3001,
            "simulation payment conflict",
        ),
        Err(error) => {
            tracing::warn!(%error, "模拟支付到账失败");
            failure(
                id,
                StatusCode::SERVICE_UNAVAILABLE,
                5001,
                "simulation persistence unavailable",
            )
        }
    }
}

fn failure(id: &RequestId, status: StatusCode, code: u16, message: &str) -> Response {
    respond(id, status, code, message, Value::Null)
}

fn payment_now() -> PrimitiveDateTime {
    let utc = OffsetDateTime::now_utc();
    PrimitiveDateTime::new(utc.date(), utc.time())
}
