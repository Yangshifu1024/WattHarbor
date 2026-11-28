//! 后台支付单按用途、支付方式、金额状态及时间范围分页。

use axum::{
    Extension,
    extract::{RawQuery, State},
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::http::{RequestId, respond};
use serde_json::{Value, json};
use time::{OffsetDateTime, UtcDateTime, format_description::well_known::Rfc3339};

use super::{Service, bad_request, failure, require_permission};
use crate::{paging, payments::view};

pub(super) async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "order.read").await {
        return failure(&id, cause);
    }
    let raw = raw.as_deref().unwrap_or_default();
    let page = match paging::read_limit(raw, 20, 1_000_000) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message),
    };
    let query = |key| paging::query(raw, key).unwrap_or_default();
    if query("keyword").trim().chars().count() > 128 || !query("status").is_empty() {
        return bad_request(&id, "关键词过长或状态无效");
    }
    let order_no = query("order_no");
    let biz_type = query("biz_type");
    let pay_method = query("pay_method");
    let payment_status = query("payment_status");
    if order_no.chars().count() > 64
        || !matches!(biz_type.as_ref(), "" | "charge" | "wallet_recharge")
        || !matches!(pay_method.as_ref(), "" | "wechat" | "balance")
        || !matches!(
            payment_status.as_ref(),
            "" | "pending" | "paid" | "refunded" | "partial_refunded"
        )
    {
        return bad_request(&id, "支付单号、用途、支付方式或支付状态无效");
    }
    let bounds = (
        parse_date(&query("created_from")),
        parse_date(&query("created_to")),
    );
    let (Ok(from), Ok(to)) = bounds else {
        return bad_request(&id, "时间格式须为 ISO 8601，且在有效日期范围内");
    };
    if let (Some(from), Some(to)) = (from, to)
        && from > to
    {
        return bad_request(&id, "开始时间不能晚于结束时间");
    }
    let filter = view::Filter {
        owner: None,
        order_no: &order_no,
        biz_type: &biz_type,
        pay_method: &pay_method,
        payment_status: &payment_status,
        from,
        to,
    };
    match view::list(&service.db, &page, filter).await {
        Ok((items, total)) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({
                "items": items, "total": total, "page": page.number, "page_size": page.size,
            }),
        ),
        Err(cause) => {
            tracing::warn!(%cause, "后台支付单查询未完成");
            respond(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法读取或保存，请稍后重试",
                Value::Null,
            )
        }
    }
}

fn parse_date(value: &str) -> Result<Option<UtcDateTime>, ()> {
    if value.is_empty() {
        return Ok(None);
    }
    let utc = OffsetDateTime::parse(value, &Rfc3339)
        .map_err(|_| ())?
        .checked_to_utc()
        .ok_or(())?;
    (1000..=9999)
        .contains(&utc.year())
        .then_some(Some(utc))
        .ok_or(())
}
