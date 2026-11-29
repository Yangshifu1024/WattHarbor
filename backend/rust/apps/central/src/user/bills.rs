//! 用户账单列表、详情与已读标记均限制账单归属。

use std::collections::HashSet;

use axum::{
    Extension,
    extract::{Path, RawQuery, State, rejection::PathRejection},
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::{
    http::{RequestId, bad_request, respond},
    mysql::begin_read_committed,
};
use serde::Serialize;
use serde_json::json;
use sqlx::{MySql, MySqlPool, QueryBuilder, Row, mysql::MySqlRow};
use time::{Date, OffsetDateTime, PrimitiveDateTime};

use super::{Service, error, require};
use crate::paging;

const FIELDS: &str = "SELECT id, bill_no,
    (SELECT c.order_no FROM charge_order c WHERE c.id=charge_bill.charge_order_id LIMIT 1) AS order_no,
    charge_order_id, payment_order_id, user_id, device_id, port_no, electric_cents, service_cents,
    total_cents, prepaid_cents, refund_cents, shortfall_cents, CAST(charged_kwh AS CHAR) AS charged_kwh,
    charged_seconds, CAST(status AS CHAR) AS status, issued_at, settled_at FROM charge_bill";

#[derive(Serialize)]
struct Bill {
    id: String,
    bill_no: String,
    order_no: String,
    charge_order_id: u64,
    payment_order_id: Option<u64>,
    user_id: String,
    device_id: String,
    port_no: u8,
    electric_cents: i64,
    service_cents: i64,
    total_cents: i64,
    prepaid_cents: i64,
    refund_cents: i64,
    shortfall_cents: i64,
    charged_kwh: Option<String>,
    charged_seconds: Option<u32>,
    status: String,
    #[serde(with = "time::serde::rfc3339")]
    issued_at: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339::option")]
    settled_at: Option<OffsetDateTime>,
    read: bool,
}

pub(super) async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    let user = match require(&service.db, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(cause) => return cause.authenticated_response(&id),
    };
    let page = match paging::read(raw.as_deref().unwrap_or_default(), 20) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message, &[]),
    };
    match load_page(&service.db, user, &page).await {
        Ok((items, total)) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"items": items, "total": total, "page": page.number, "page_size": page.size}),
        ),
        Err(cause) => {
            tracing::warn!(%cause, "用户账单暂不可读");
            error(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "账单暂时无法读取",
            )
        }
    }
}

async fn load_page(
    db: &MySqlPool,
    user: u64,
    page: &paging::Page,
) -> Result<(Vec<Bill>, i64), sqlx::Error> {
    let total: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM charge_bill WHERE user_id = ?")
        .bind(user)
        .fetch_one(db)
        .await?;
    let mut query = QueryBuilder::<MySql>::new(FIELDS);
    query
        .push(" WHERE user_id = ")
        .push_bind(user)
        .push(" ORDER BY issued_at DESC, id DESC LIMIT ")
        .push_bind(page.size)
        .push(" OFFSET ")
        .push_bind(page.offset());
    let mut rows = query.build().try_map(read_row).fetch_all(db).await?;
    load_marks(db, user, &mut rows).await;
    Ok((rows.into_iter().map(|(_, bill)| bill).collect(), total))
}

async fn load_marks(db: &MySqlPool, user: u64, rows: &mut [(u64, Bill)]) {
    if rows.is_empty() {
        return;
    }
    let mut marks =
        QueryBuilder::<MySql>::new("SELECT bill_id FROM charge_bill_read WHERE user_id = ");
    marks.push_bind(user).push(" AND bill_id IN (");
    let mut ids = marks.separated(", ");
    for (number, _) in rows.iter() {
        ids.push_bind(*number);
    }
    ids.push_unseparated(")");
    // 已读查询失败仍展示账单，保留原接口的默认未读语义。
    match marks.build_query_scalar::<u64>().fetch_all(db).await {
        Ok(read) => {
            let read: HashSet<_> = read.into_iter().collect();
            for (number, bill) in rows {
                bill.read = read.contains(number);
            }
        }
        Err(cause) => tracing::warn!(%cause, "用户账单已读标记暂不可读"),
    }
}

pub(super) async fn detail(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    let user = match require(&service.db, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(cause) => return cause.authenticated_response(&id),
    };
    let Some(number) = bill_id(path) else {
        return bad_request(&id, "账单编号无效", &[]);
    };
    match load_detail(&service.db, user, number).await {
        Ok(bill) => respond(&id, StatusCode::OK, 0, "ok", bill),
        Err(_) => missing(&id),
    }
}

async fn load_detail(db: &MySqlPool, user: u64, number: u64) -> Result<Bill, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new(FIELDS);
    query
        .push(" WHERE id = ")
        .push_bind(number)
        .push(" AND user_id = ")
        .push_bind(user)
        .push(" LIMIT 1");
    let mut row = query.build().try_map(read_row).fetch_one(db).await?;
    load_marks(db, user, std::slice::from_mut(&mut row)).await;
    Ok(row.1)
}

pub(super) async fn mark(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    let user = match require(&service.db, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(cause) => return cause.authenticated_response(&id),
    };
    let Some(number) = bill_id(path) else {
        return bad_request(&id, "账单编号无效", &[]);
    };
    let Ok(mut tx) = begin_read_committed(&service.db).await else {
        return missing(&id);
    };
    let month = sqlx::query_scalar::<_, Date>(
        "SELECT created_month FROM charge_bill WHERE id = ? AND user_id = ? LIMIT 1 FOR SHARE",
    )
    .bind(number)
    .bind(user)
    .fetch_one(&mut *tx)
    .await;
    let Ok(month) = month else {
        return missing(&id);
    };
    match sqlx::query(
        "INSERT INTO charge_bill_read (bill_id, created_month, user_id) VALUES (?, ?, ?)
         ON DUPLICATE KEY UPDATE bill_id = bill_id",
    )
    .bind(number)
    .bind(month)
    .bind(user)
    .execute(&mut *tx)
    .await
    {
        Ok(_) if tx.commit().await.is_ok() => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"id": number.to_string(), "read": true}),
        ),
        _ => error(
            &id,
            StatusCode::SERVICE_UNAVAILABLE,
            5003,
            "账单状态暂时无法保存",
        ),
    }
}

fn bill_id(path: Result<Path<String>, PathRejection>) -> Option<u64> {
    let Path(value) = path.ok()?;
    if value.bytes().all(|byte| byte.is_ascii_digit()) {
        return value.parse().ok().filter(|id| *id != 0);
    }
    None
}

fn missing(id: &RequestId) -> Response {
    error(id, StatusCode::NOT_FOUND, 1004, "账单不存在")
}

fn read_row(row: MySqlRow) -> Result<(u64, Bill), sqlx::Error> {
    let id = row.try_get::<u64, _>("id")?;
    Ok((
        id,
        Bill {
            id: id.to_string(),
            bill_no: row.try_get("bill_no")?,
            order_no: row
                .try_get::<Option<String>, _>("order_no")?
                .unwrap_or_default(),
            charge_order_id: row.try_get("charge_order_id")?,
            payment_order_id: row.try_get("payment_order_id")?,
            user_id: row.try_get::<u64, _>("user_id")?.to_string(),
            device_id: row.try_get("device_id")?,
            port_no: row.try_get("port_no")?,
            electric_cents: row.try_get("electric_cents")?,
            service_cents: row.try_get("service_cents")?,
            total_cents: row.try_get("total_cents")?,
            prepaid_cents: row.try_get("prepaid_cents")?,
            refund_cents: row.try_get("refund_cents")?,
            shortfall_cents: row.try_get("shortfall_cents")?,
            charged_kwh: row.try_get("charged_kwh")?,
            charged_seconds: row.try_get("charged_seconds")?,
            status: row.try_get("status")?,
            issued_at: row
                .try_get::<PrimitiveDateTime, _>("issued_at")?
                .assume_utc(),
            settled_at: row
                .try_get::<Option<PrimitiveDateTime>, _>("settled_at")?
                .map(PrimitiveDateTime::assume_utc),
            read: false,
        },
    ))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    #[ignore = "需要隔离 Central MySQL"]
    async fn bill_detail_and_list_share_the_owners_read_mark() -> anyhow::Result<()> {
        let db = crate::test_db::single_connection().await?;
        sqlx::query(
            "CREATE TEMPORARY TABLE charge_bill AS SELECT * FROM central_db.charge_bill LIMIT 0",
        )
        .execute(&db)
        .await?;
        sqlx::query("CREATE TEMPORARY TABLE charge_bill_read AS SELECT * FROM central_db.charge_bill_read LIMIT 0")
            .execute(&db)
            .await?;
        sqlx::query(
            "INSERT INTO charge_bill (id,bill_no,charge_order_id,user_id,device_id,created_month)
            VALUES (1,'fixture',1,41,'fixture','2026-11-01')",
        )
        .execute(&db)
        .await?;
        assert!(!load_detail(&db, 41, 1).await?.read);
        sqlx::query("INSERT INTO charge_bill_read (bill_id,user_id,created_month) VALUES (1,41,'2026-11-01')").execute(&db).await?;
        assert!(load_detail(&db, 41, 1).await?.read);
        assert!(
            load_page(
                &db,
                41,
                &paging::Page {
                    number: 1,
                    size: 10
                }
            )
            .await?
            .0[0]
                .read
        );
        assert!(matches!(
            load_detail(&db, 42, 1).await,
            Err(sqlx::Error::RowNotFound)
        ));
        Ok(())
    }
}
