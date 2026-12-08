//! 导出唯一允许的数据源、固定列集和范围条件。

use serde_json::{Map, Value};
use sqlx::{MySql, QueryBuilder, Row, Transaction, mysql::MySqlRow};
use time::{Date, OffsetDateTime, format_description};

use super::MAX_ROWS;
use crate::scope::DataScope;

pub(super) struct Resource {
    pub name: &'static str,
    pub permission: &'static str,
    pub table: &'static str,
    pub columns: &'static [(&'static str, &'static str)],
}

pub(super) const RESOURCES: [Resource; 4] = [
    Resource {
        name: "bills",
        permission: "finance.read",
        table: "charge_bill",
        columns: &[
            ("账单号", "bill_no"),
            ("订单ID", "charge_order_id"),
            ("用户ID", "user_id"),
            ("设备号", "device_id"),
            ("电费(分)", "electric_cents"),
            ("服务费(分)", "service_cents"),
            ("合计(分)", "total_cents"),
            ("退款(分)", "refund_cents"),
            ("状态", "status"),
            ("开具时间", "issued_at"),
        ],
    },
    Resource {
        name: "devices",
        permission: "device.read",
        table: "device_meta",
        columns: &[
            ("设备号", "device_id"),
            ("型号", "model"),
            ("站点", "station_id"),
            ("厂商", "vendor_id"),
            ("状态", "status"),
        ],
    },
    Resource {
        name: "orders",
        permission: "order.read",
        table: "charge_order",
        columns: &[
            ("订单号", "order_no"),
            ("用户", "user_id"),
            ("设备", "device_id"),
            ("端口", "port_no"),
            ("业务状态", "business_status"),
            ("支付状态", "payment_status"),
            ("开始时间", "started_at"),
            ("结束时间", "ended_at"),
            ("电费(分)", "electric_cents"),
            ("服务费(分)", "service_cents"),
            ("合计(分)", "total_cents"),
        ],
    },
    Resource {
        name: "stations",
        permission: "station.read",
        table: "station",
        columns: &[("名称", "name"), ("地址", "address"), ("状态", "status")],
    },
];

pub(super) fn resource(name: &str) -> Option<&'static Resource> {
    RESOURCES.iter().find(|resource| resource.name == name)
}

pub(super) fn period(filter: Option<&Map<String, Value>>) -> Option<(Date, Date)> {
    let filter = filter.filter(|values| values.len() == 2)?;
    let format = format_description::parse_borrowed::<2>("[year]-[month]-[day]").ok()?;
    let date = |name| Date::parse(filter.get(name)?.as_str()?, &format).ok();
    let from = date("from")?;
    let to = date("to")?;
    if (0..=30).contains(&(to - from).whole_days()) {
        Some((from, to.next_day()?))
    } else {
        None
    }
}

pub(super) async fn records(
    tx: &mut Transaction<'_, MySql>,
    resource: &Resource,
    scope: &DataScope,
    dates: Option<(Date, Date)>,
    mask: &[String],
) -> Result<Vec<Vec<String>>, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new("SELECT ");
    for (index, (_, column)) in resource.columns.iter().enumerate() {
        if index > 0 {
            query.push(",");
        }
        if is_time(column) {
            query.push("r.").push(*column);
        } else {
            query.push("CAST(r.").push(*column).push(" AS CHAR)");
        }
    }
    query.push(" FROM ").push(resource.table).push(" r");
    if resource.name == "orders" && !scope.station_ids().is_empty() {
        // 现有订单表无站点列，沿用订单查询保存的支付站点。无可靠归属的历史订单仅允许全局导出。
        query.push(
            " JOIN charge_payment_intent i ON i.charge_order_id=r.id
          AND i.user_id=r.user_id AND i.device_id=r.device_id",
        );
    }
    if resource.name != "bills" {
        query.push(" WHERE r.deleted_at IS NULL");
    }
    match resource.name {
        "orders" => scope.stations(&mut query, "i.station_id"),
        "stations" => scope.stations(&mut query, "r.id"),
        "devices" => {
            scope.stations(&mut query, "r.station_id");
            scope.vendors(&mut query, "r.vendor_id");
        }
        "bills" => {
            let (from, to) =
                dates.ok_or_else(|| sqlx::Error::Protocol("账单时间范围缺失".into()))?;
            query
                .push(" WHERE r.issued_at>=")
                .push_bind(from.midnight())
                .push(" AND r.issued_at<")
                .push_bind(to.midnight());
        }
        _ => unreachable!("登记的导出资源"),
    }
    query.push(" LIMIT ").push_bind((MAX_ROWS + 1) as u32);
    query
        .build()
        .try_map(|row: MySqlRow| {
            resource
                .columns
                .iter()
                .enumerate()
                .map(|(index, (_, column))| {
                    if mask.iter().any(|field| field == column) {
                        return Ok("***".to_owned());
                    }
                    if is_time(column) {
                        let value: Option<OffsetDateTime> = row.try_get(index)?;
                        Ok(value.map_or_else(String::new, go_time))
                    } else {
                        Ok(row.try_get::<Option<String>, _>(index)?.unwrap_or_default())
                    }
                })
                .collect::<Result<Vec<_>, _>>()
        })
        .fetch_all(&mut **tx)
        .await
}

fn is_time(column: &str) -> bool {
    matches!(column, "started_at" | "ended_at" | "issued_at")
}

fn go_time(at: OffsetDateTime) -> String {
    let (hour, minute, second, nanos) = at.to_hms_nano();
    let fraction = if nanos == 0 {
        String::new()
    } else {
        format!(".{nanos:09}").trim_end_matches('0').into()
    };
    format!(
        "{} {hour:02}:{minute:02}:{second:02}{fraction} +0000 UTC",
        at.date()
    )
}
