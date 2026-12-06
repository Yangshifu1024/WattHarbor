//! 订单的持久费用、冻结套餐以及独立的业务和支付状态。

use std::{borrow::Cow, collections::HashMap};

use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::{MySql, MySqlPool, QueryBuilder, Row, mysql::MySqlRow, types::Json};
use time::{OffsetDateTime, PrimitiveDateTime, UtcDateTime};

use crate::{
    charging::{
        live::Live,
        pricing::{Offer, Scheme},
    },
    database_time::mysql_date,
    paging::Page,
};

const BASE: &str = " FROM charge_order c
 LEFT JOIN payment_order p ON p.id=c.payment_order_id AND p.user_id=c.user_id AND p.deleted_at IS NULL
 LEFT JOIN charge_payment_intent i ON i.charge_order_id=c.id";

const START_SOURCE: &str = "(CASE
 WHEN EXISTS (SELECT 1 FROM card_charge cc WHERE cc.charge_order_id=c.id) THEN 'card'
 WHEN p.pay_method='balance' THEN 'balance' WHEN p.pay_method='wechat' THEN 'payment' ELSE NULL END)";

const STATION: &str = " LEFT JOIN station s ON s.id=i.station_id AND s.deleted_at IS NULL";

pub(super) struct Filters<'a> {
    pub status: Cow<'a, str>,
    pub business: Cow<'a, str>,
    pub payment: Cow<'a, str>,
    pub source: Cow<'a, str>,
    pub order: Cow<'a, str>,
    pub device: Cow<'a, str>,
    pub station: Option<u64>,
    pub from: Option<UtcDateTime>,
    pub to: Option<UtcDateTime>,
}

#[derive(Serialize)]
pub(super) struct Order {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub live: Option<Live>,
    #[serde(skip_serializing_if = "str::is_empty")]
    pub live_unavailable: &'static str,
    pub order_id: u64,
    order_no: String,
    user_id: String,
    pub device_id: String,
    pub port_no: u8,
    station_id: Option<u64>,
    station_name: Option<String>,
    pub status: String,
    business_status: String,
    payment_status: String,
    start_source: Option<String>,
    selected_scheme_name: Option<String>,
    selected_package_name: Option<String>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339::option")]
    pub started_at: Option<OffsetDateTime>,
    #[serde(with = "time::serde::rfc3339::option")]
    ended_at: Option<OffsetDateTime>,
    duration_seconds: Option<u32>,
    meter_kwh: Option<String>,
    electric_fee_cents: Option<i64>,
    service_fee_cents: Option<i64>,
    total_fee_cents: Option<i64>,
    refund_status: String,
    payment_order_id: Option<u64>,
    payment_order_no: Option<String>,
    payment_order_status: Option<String>,
    paid_cents: Option<i64>,
    refunded_cents: Option<i64>,
    failure_reason: Option<String>,
    refund_applicant_id: Option<String>,
    /// 计费回执摘要，来源于 `charge_fee_receipt`；尚未生成回执或列表查询时为 `None`。
    billing: Option<Billing>,
    selected_package: Option<Selected>,
}

/// 订单详情中的计费回执摘要，来源于 `charge_fee_receipt`。
#[derive(Debug, PartialEq, Eq, Serialize)]
struct Billing {
    /// 计费单号；新 `C` 充电订单对应 `B` 前缀编号，历史 `FEE` 编号原样保留。
    calculation_no: String,
}

#[derive(Serialize)]
struct Selected {
    offer: Offer,
    #[serde(skip_serializing_if = "Option::is_none")]
    scheme: Option<Value>,
    billing_mode: String,
    rule_version: u32,
    #[serde(skip_serializing_if = "Option::is_none")]
    card: Option<CardPurchase>,
}

#[derive(Serialize)]
struct CardPurchase {
    paid_cents: i64,
    purchased_minutes: u16,
    max_minutes: u16,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Snapshot {
    rule: Rule,
    offer: Option<Offer>,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Rule {
    version: u32,
    spec: Spec,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Spec {
    mode: String,
    scheme: Option<Value>,
}

impl Selected {
    fn decode(raw: Value) -> Option<Self> {
        let snapshot: Snapshot = serde_json::from_value(raw).ok()?;
        let offer = snapshot.offer.filter(Offer::valid)?;
        let scheme = snapshot
            .rule
            .spec
            .scheme
            .map(scheme_view)
            .transpose()
            .ok()?;
        Some(Self {
            offer,
            scheme,
            billing_mode: snapshot.rule.spec.mode,
            rule_version: snapshot.rule.version,
            card: None,
        })
    }
}

fn scheme_view(mut raw: Value) -> Result<Value, serde_json::Error> {
    // 旧快照用 null 表示未配置的切片；保留该展示形态并使用现有方案类型校验字段。
    let no_packages = raw.get("packages").is_none_or(Value::is_null);
    if let Some(scheme) = raw.as_object_mut()
        && no_packages
    {
        scheme.insert("packages".into(), json!([]));
    }
    let mut no_periods = false;
    if let Some(amount) = raw.get_mut("amount").and_then(Value::as_object_mut) {
        no_periods = amount.get("periods").is_none_or(Value::is_null);
        if no_periods {
            amount.insert("periods".into(), json!([]));
        }
        if let Some(periods) = amount.get_mut("periods").and_then(Value::as_array_mut) {
            for period in periods {
                if let Some(fields) = period.as_object_mut()
                    && fields.get("tiers").is_some_and(Value::is_null)
                {
                    fields.remove("tiers");
                }
            }
        }
    }
    let scheme: Scheme = serde_json::from_value(raw)?;
    let mut display = serde_json::to_value(scheme)?;
    if no_packages {
        display["packages"] = Value::Null;
    }
    if no_periods {
        display["amount"]["periods"] = Value::Null;
    }
    Ok(display)
}

fn read(row: MySqlRow) -> Result<Order, sqlx::Error> {
    Ok(Order {
        live: None,
        live_unavailable: "",
        order_id: row.try_get("order_id")?,
        order_no: row.try_get("order_no")?,
        user_id: row.try_get::<u64, _>("user_id")?.to_string(),
        device_id: row.try_get("device_id")?,
        port_no: row.try_get("port_no")?,
        station_id: row.try_get("station_id")?,
        station_name: row.try_get("station_name")?,
        status: row.try_get("status")?,
        business_status: row.try_get("business_status")?,
        payment_status: row.try_get("payment_status")?,
        start_source: row.try_get("start_source")?,
        selected_scheme_name: None,
        selected_package_name: None,
        created_at: row
            .try_get::<PrimitiveDateTime, _>("created_at")?
            .assume_utc(),
        started_at: timestamp(&row, "started_at")?,
        ended_at: timestamp(&row, "ended_at")?,
        duration_seconds: row.try_get("duration_seconds")?,
        meter_kwh: row.try_get("meter_kwh")?,
        electric_fee_cents: row.try_get("electric_fee_cents")?,
        service_fee_cents: row.try_get("service_fee_cents")?,
        total_fee_cents: row.try_get("total_fee_cents")?,
        refund_status: row.try_get("refund_status")?,
        payment_order_id: row.try_get("payment_order_id")?,
        payment_order_no: row.try_get("payment_order_no")?,
        payment_order_status: row.try_get("payment_order_status")?,
        paid_cents: row.try_get("paid_cents")?,
        refunded_cents: row.try_get("refunded_cents")?,
        failure_reason: row.try_get("failure_reason")?,
        refund_applicant_id: None,
        billing: None,
        selected_package: None,
    })
}

fn timestamp(row: &MySqlRow, column: &str) -> Result<Option<OffsetDateTime>, sqlx::Error> {
    Ok(row
        .try_get::<Option<PrimitiveDateTime>, _>(column)?
        .map(PrimitiveDateTime::assume_utc))
}

fn rows_query() -> QueryBuilder<MySql> {
    let mut query = QueryBuilder::new(
        "SELECT c.id AS order_id,c.order_no,c.user_id,c.device_id,c.port_no,i.station_id,s.name AS station_name,
         CAST(c.status AS CHAR) AS status,CAST(c.business_status AS CHAR) AS business_status,
         CAST(c.payment_status AS CHAR) AS payment_status,",
    );
    query.push(START_SOURCE).push(
        " AS start_source,c.created_at,c.started_at,c.ended_at,c.charged_seconds AS duration_seconds,
          CAST(c.charged_kwh AS CHAR) AS meter_kwh,c.electric_cents AS electric_fee_cents,
          c.service_cents AS service_fee_cents,c.total_cents AS total_fee_cents,c.payment_order_id,
          p.order_no AS payment_order_no,CAST(p.status AS CHAR) AS payment_order_status,p.paid_cents,
          p.refunded_cents,c.failure_reason,
          CASE WHEN EXISTS (SELECT 1 FROM refund_record r WHERE r.payment_order_id=p.id
            AND r.status IN ('pending','processing') AND r.deleted_at IS NULL) THEN 'processing'
          WHEN c.payment_status='refunded' THEN 'refunded'
          WHEN c.status='refunding' THEN 'processing'
          WHEN p.refunded_cents>0 THEN 'partial_refunded' ELSE 'none' END AS refund_status",
    ).push(BASE).push(STATION).push(" WHERE c.deleted_at IS NULL");
    query
}

impl Filters<'_> {
    fn apply(&self, query: &mut QueryBuilder<MySql>) {
        for (column, value) in [
            (" AND c.status=", &self.status),
            (" AND c.business_status=", &self.business),
            (" AND c.payment_status=", &self.payment),
            (" AND c.order_no=", &self.order),
            (" AND c.device_id=", &self.device),
        ] {
            if !value.is_empty() {
                query.push(column).push_bind(value.as_ref());
            }
        }
        if !self.source.is_empty() {
            query
                .push(" AND ")
                .push(START_SOURCE)
                .push("=")
                .push_bind(self.source.as_ref());
        }
        if let Some(station) = self.station {
            query.push(" AND i.station_id=").push_bind(station);
        }
        if self.from.is_some() || self.to.is_some() {
            query.push(" AND ((c.started_at IS NOT NULL");
            self.bounds(query, "c.started_at");
            query.push(") OR (c.started_at IS NULL");
            self.bounds(query, "c.created_at");
            query.push("))");
        }
    }

    fn bounds(&self, query: &mut QueryBuilder<MySql>, column: &'static str) {
        if let Some(from) = self.from {
            query
                .push(" AND ")
                .push(column)
                .push(">=")
                .push_bind(mysql_date(from));
        }
        if let Some(to) = self.to {
            query
                .push(" AND ")
                .push(column)
                .push("<=")
                .push_bind(mysql_date(to));
        }
    }
}

pub(super) async fn list(
    db: &MySqlPool,
    page: &Page,
    filters: &Filters<'_>,
) -> Result<(Vec<Order>, i64), sqlx::Error> {
    let mut count = QueryBuilder::<MySql>::new("SELECT COUNT(*)");
    count.push(BASE).push(" WHERE c.deleted_at IS NULL");
    filters.apply(&mut count);
    let total = count.build_query_scalar().fetch_one(db).await?;
    let mut query = rows_query();
    filters.apply(&mut query);
    let mut rows = query
        .push(" ORDER BY c.created_at DESC,c.id DESC LIMIT ")
        .push_bind(page.size)
        .push(" OFFSET ")
        .push_bind(page.offset())
        .build()
        .try_map(read)
        .fetch_all(db)
        .await?;
    let ids: Vec<_> = rows.iter().map(|row| row.order_id).collect();
    let picked = selected(db, &ids).await?;
    for row in &mut rows {
        fill_names(row, picked.get(&row.order_id));
    }
    Ok((rows, total))
}

pub(super) async fn detail(
    db: &MySqlPool,
    order: u64,
    applicant: Option<u64>,
) -> Result<Order, sqlx::Error> {
    let mut query = rows_query();
    let mut row = query
        .push(" AND c.id=")
        .push_bind(order)
        .push(" LIMIT 1")
        .build()
        .try_map(read)
        .fetch_one(db)
        .await?;
    let mut selected = selected(db, &[order]).await?.remove(&order);
    if let Some(package) = &mut selected {
        package.card = sqlx::query(
            "SELECT paid_cents,purchased_minutes,max_minutes FROM card_charge WHERE charge_order_id=?",
        ).bind(order).try_map(|row| Ok(CardPurchase {
            paid_cents: row.try_get("paid_cents")?,
            purchased_minutes: row.try_get("purchased_minutes")?,
            max_minutes: row.try_get("max_minutes")?,
        })).fetch_optional(db).await?;
    }
    fill_names(&mut row, selected.as_ref());
    row.selected_package = selected;
    row.refund_applicant_id = applicant.map(|id| id.to_string());
    row.billing = billing(db, order).await?;
    Ok(row)
}

/// 读取指定充电订单的计费回执摘要；无回执或编号为空白时返回 `None`，数据库错误向上传播。
async fn billing(db: &MySqlPool, order: u64) -> Result<Option<Billing>, sqlx::Error> {
    let calculation_no: Option<String> = sqlx::query_scalar(
        "SELECT calculation_no FROM charge_fee_receipt WHERE charge_order_id=? LIMIT 1",
    )
    .bind(order)
    .fetch_optional(db)
    .await?;
    Ok(calculation_no
        .map(|no| no.trim().to_owned())
        .filter(|no| !no.is_empty())
        .map(|calculation_no| Billing { calculation_no }))
}

async fn selected(db: &MySqlPool, ids: &[u64]) -> Result<HashMap<u64, Selected>, sqlx::Error> {
    if ids.is_empty() {
        return Ok(HashMap::new());
    }
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT charge_order_id,pricing_snapshot FROM charge_order_pricing WHERE charge_order_id IN (",
    );
    let mut arguments = query.separated(",");
    for &id in ids {
        arguments.push_bind(id);
    }
    let rows: Vec<(u64, Json<Value>)> = query.push(")").build_query_as().fetch_all(db).await?;
    Ok(rows
        .into_iter()
        .filter_map(|(id, Json(raw))| Selected::decode(raw).map(|package| (id, package)))
        .collect())
}

fn fill_names(row: &mut Order, selected: Option<&Selected>) {
    row.selected_scheme_name = selected
        .and_then(|selected| selected.scheme.as_ref())
        .and_then(|scheme| scheme.get("name").and_then(Value::as_str))
        .map(str::trim)
        .filter(|name| !name.is_empty())
        .map(str::to_owned);
    row.selected_package_name = selected
        .map(|selected| selected.offer.name.trim())
        .filter(|name| !name.is_empty())
        .map(str::to_owned);
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sample_order(billing: Option<Billing>) -> Order {
        Order {
            live: None,
            live_unavailable: "",
            order_id: 101,
            order_no: "C20261206120000DEV0101".into(),
            user_id: "1001".into(),
            device_id: "DEV01".into(),
            port_no: 1,
            station_id: None,
            station_name: None,
            status: "completed".into(),
            business_status: "completed".into(),
            payment_status: "paid".into(),
            start_source: None,
            selected_scheme_name: None,
            selected_package_name: None,
            created_at: OffsetDateTime::UNIX_EPOCH,
            started_at: None,
            ended_at: None,
            duration_seconds: None,
            meter_kwh: None,
            electric_fee_cents: None,
            service_fee_cents: None,
            total_fee_cents: None,
            refund_status: "none".into(),
            payment_order_id: None,
            payment_order_no: None,
            payment_order_status: None,
            paid_cents: None,
            refunded_cents: None,
            failure_reason: None,
            refund_applicant_id: None,
            billing,
            selected_package: None,
        }
    }

    #[test]
    fn order_billing_serializes_calculation_no_or_null() -> serde_json::Result<()> {
        let with_receipt = serde_json::to_value(sample_order(Some(Billing {
            calculation_no: "B20261206120000DEV0101".into(),
        })))?;
        assert_eq!(
            with_receipt["billing"],
            json!({ "calculation_no": "B20261206120000DEV0101" })
        );

        let without_receipt = serde_json::to_value(sample_order(None))?;
        assert!(without_receipt["billing"].is_null());
        Ok(())
    }

    #[tokio::test]
    #[ignore = "需要隔离 Central MySQL"]
    async fn detail_reads_billing_calculation_no_from_fee_receipt() -> anyhow::Result<()> {
        let db = crate::test_db::single_connection().await?;
        for stmt in [
            "CREATE TEMPORARY TABLE charge_order AS SELECT * FROM central_db.charge_order LIMIT 0",
            "CREATE TEMPORARY TABLE payment_order AS SELECT * FROM central_db.payment_order LIMIT 0",
            "CREATE TEMPORARY TABLE charge_payment_intent AS SELECT * FROM central_db.charge_payment_intent LIMIT 0",
            "CREATE TEMPORARY TABLE station AS SELECT * FROM central_db.station LIMIT 0",
            "CREATE TEMPORARY TABLE card_charge AS SELECT * FROM central_db.card_charge LIMIT 0",
            "CREATE TEMPORARY TABLE refund_record AS SELECT * FROM central_db.refund_record LIMIT 0",
            "CREATE TEMPORARY TABLE charge_order_pricing AS SELECT * FROM central_db.charge_order_pricing LIMIT 0",
            "CREATE TEMPORARY TABLE charge_fee_receipt AS SELECT * FROM central_db.charge_fee_receipt LIMIT 0",
        ] {
            sqlx::query(stmt).execute(&db).await?;
        }
        sqlx::query(
            "INSERT INTO charge_order (id, order_no, user_id, device_id, port_no, status, business_status, payment_status, created_month, created_at, updated_at, discount_cents) \
             VALUES (101, 'C20261206120000DEV0101', 1001, 'DEV01', 1, 'completed', 'completed', 'paid', '2026-12-01', UTC_TIMESTAMP(3), UTC_TIMESTAMP(3), 0)",
        )
        .execute(&db)
        .await?;

        let before = detail(&db, 101, None).await?;
        assert_eq!(before.billing, None);

        sqlx::query(
            "INSERT INTO charge_fee_receipt (charge_order_id, calculation_no, result_json, shortfall_cents, created_at) \
             VALUES (?, ?, JSON_OBJECT(), 0, UTC_TIMESTAMP(3))",
        )
        .bind(101_u64)
        .bind("B20261206120000DEV0101")
        .execute(&db)
        .await?;

        let after = detail(&db, 101, None).await?;
        assert_eq!(
            after.billing,
            Some(Billing {
                calculation_no: "B20261206120000DEV0101".into(),
            })
        );

        let empty_filters = Filters {
            status: Cow::Borrowed(""),
            business: Cow::Borrowed(""),
            payment: Cow::Borrowed(""),
            source: Cow::Borrowed(""),
            order: Cow::Borrowed(""),
            device: Cow::Borrowed(""),
            station: None,
            from: None,
            to: None,
        };
        let (items, total) = list(
            &db,
            &Page {
                number: 1,
                size: 10,
            },
            &empty_filters,
        )
        .await?;
        assert_eq!(total, 1);
        assert_eq!(items.len(), 1);
        assert_eq!(items[0].billing, None);
        Ok(())
    }
}
