//! 支付单金额状态及关联充电单的后台查询。

use serde::Serialize;
use sqlx::{MySql, MySqlPool, QueryBuilder, Row};
use time::{OffsetDateTime, PrimitiveDateTime, UtcDateTime};

use crate::paging::Page;

// 内部流程状态保留关闭与失败，展示状态以实际到账、退款金额优先派生。
const STATUS: &str = "CASE WHEN p.paid_cents>0 AND p.refunded_cents>=p.paid_cents THEN 'refunded'
    WHEN p.refunded_cents>0 THEN 'partial_refunded'
    WHEN p.paid_cents>0 OR p.status IN ('paid','partial_refunded','refunded') THEN 'paid'
    ELSE 'pending' END";

const LINK: &str = " FROM charge_order c
 WHERE p.biz_type='charge' AND c.payment_order_id=p.id AND c.user_id=p.user_id AND c.deleted_at IS NULL
 ORDER BY c.created_at DESC,c.id DESC LIMIT 1)";

#[derive(Default)]
pub(crate) struct Filter<'a> {
    pub owner: Option<u64>,
    pub order_no: &'a str,
    pub biz_type: &'a str,
    pub pay_method: &'a str,
    pub payment_status: &'a str,
    pub from: Option<UtcDateTime>,
    pub to: Option<UtcDateTime>,
}

#[derive(Serialize)]
pub(crate) struct Order {
    payment_order_id: u64,
    order_no: String,
    user_id: String,
    biz_type: String,
    pay_method: String,
    status: String,
    payment_status: String,
    total_cents: i64,
    paid_cents: i64,
    refunded_cents: i64,
    #[serde(with = "time::serde::rfc3339::option")]
    paid_at: Option<OffsetDateTime>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
    charge_order_id: Option<u64>,
    charge_order_no: Option<String>,
}

pub(crate) async fn list(
    db: &MySqlPool,
    page: &Page,
    filter: Filter<'_>,
) -> Result<(Vec<Order>, i64), sqlx::Error> {
    let mut count = QueryBuilder::<MySql>::new("SELECT COUNT(*)");
    let mut rows = QueryBuilder::<MySql>::new(
        "SELECT p.id,p.order_no,p.user_id,CAST(p.biz_type AS CHAR) AS biz_type,
         CAST(p.pay_method AS CHAR) AS pay_method,CAST(p.status AS CHAR) AS status,",
    );
    rows.push(STATUS)
        .push(
            " AS payment_status,p.total_cents,p.paid_cents,p.refunded_cents,p.paid_at,p.created_at,
         (SELECT c.id",
        )
        .push(LINK)
        .push(" AS charge_order_id,(SELECT c.order_no")
        .push(LINK)
        .push(" AS charge_order_no");
    for query in [&mut count, &mut rows] {
        query.push(" FROM payment_order p WHERE p.deleted_at IS NULL");
        if let Some(owner) = filter.owner {
            query.push(" AND p.user_id=").push_bind(owner);
        }
        for (column, value) in [
            (" AND p.order_no=", filter.order_no),
            (" AND p.biz_type=", filter.biz_type),
            (" AND p.pay_method=", filter.pay_method),
        ] {
            if !value.is_empty() {
                query.push(column).push_bind(value);
            }
        }
        if !filter.payment_status.is_empty() {
            query
                .push(" AND (")
                .push(STATUS)
                .push(")=")
                .push_bind(filter.payment_status);
        }
        if let Some(from) = filter.from {
            query
                .push(" AND p.created_at>=")
                .push_bind(mysql_date(from));
        }
        if let Some(to) = filter.to {
            query.push(" AND p.created_at<=").push_bind(mysql_date(to));
        }
    }
    let total = count.build_query_scalar().fetch_one(db).await?;
    let items = rows
        .push(" ORDER BY p.created_at DESC,p.id DESC LIMIT ")
        .push_bind(page.size)
        .push(" OFFSET ")
        .push_bind(page.offset())
        .build()
        .try_map(|row| {
            Ok(Order {
                payment_order_id: row.try_get("id")?,
                order_no: row.try_get("order_no")?,
                user_id: row.try_get::<u64, _>("user_id")?.to_string(),
                biz_type: row.try_get("biz_type")?,
                pay_method: row.try_get("pay_method")?,
                status: row.try_get("status")?,
                payment_status: row.try_get("payment_status")?,
                total_cents: row.try_get("total_cents")?,
                paid_cents: row.try_get("paid_cents")?,
                refunded_cents: row.try_get("refunded_cents")?,
                paid_at: row
                    .try_get::<Option<PrimitiveDateTime>, _>("paid_at")?
                    .map(PrimitiveDateTime::assume_utc),
                created_at: row
                    .try_get::<PrimitiveDateTime, _>("created_at")?
                    .assume_utc(),
                charge_order_id: row.try_get("charge_order_id")?,
                charge_order_no: row.try_get("charge_order_no")?,
            })
        })
        .fetch_all(db)
        .await?;
    Ok((items, total))
}

// 与 Go 驱动相同，向 MySQL 绑定含完整小数位的 UTC 时间字符串。
fn mysql_date(value: UtcDateTime) -> String {
    let (hour, minute, second, nanos) = value.as_hms_nano();
    format!(
        "{} {hour:02}:{minute:02}:{second:02}.{nanos:09}",
        value.date()
    )
}
