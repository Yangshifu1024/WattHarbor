//! 按订单身份及时间窗读取原始或分桶后的充电曲线。

use std::{collections::BTreeMap, sync::Arc};

use axum::{
    Extension,
    extract::{Path, RawQuery, State, rejection::PathRejection},
    http::StatusCode,
    response::Response,
};
use serde::Serialize;
use serde_json::Value;
use sqlx::{MySql, MySqlPool, QueryBuilder};
use time::{Duration, OffsetDateTime, PrimitiveDateTime, format_description::well_known::Rfc3339};

use crate::repo::LatestSamples;

use super::{Parameters, RequestId, respond, sql_time, unsigned};

const MAX_POINTS: i64 = 2000;
const MAX_WINDOW: Duration = Duration::days(3 * 366);

/// 必须同时满足订单、设备、端口及闭区间，才可读取采样。
struct Scope<'a> {
    order_no: &'a str,
    order_id: u64,
    device_id: &'a str,
    port: u8,
    from: OffsetDateTime,
    to: OffsetDateTime,
    requested_seconds: i64,
    view: View,
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum View {
    Series,
    Latest,
    History,
}

#[derive(Serialize)]
struct Curve {
    series: Vec<Point>,
    summary: BTreeMap<&'static str, String>,
    sampling_interval_seconds: i64,
}

/// 保留没有上报的指标。功率为 W，累计电量为 kWh。
#[derive(Serialize)]
struct Point {
    #[serde(with = "time::serde::rfc3339")]
    ts: OffsetDateTime,
    power_w: Option<f64>,
    current_a: Option<f64>,
    voltage_v: Option<f64>,
    temperature_c: Option<f64>,
    battery_soc: Option<f64>,
    meter_kwh: Option<f64>,
}

type StoredPoint = (
    PrimitiveDateTime,
    Option<f64>,
    Option<f64>,
    Option<f64>,
    Option<f64>,
);

pub(super) async fn get(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    Extension(cache): Extension<Arc<LatestSamples>>,
    path: Result<Path<String>, PathRejection>,
    RawQuery(raw): RawQuery,
) -> Response {
    let params = Parameters::new(raw.as_deref());
    let scope = path
        .as_ref()
        .ok()
        .and_then(|Path(order_no)| scope(order_no, &params));
    let Some(scope) = scope else {
        return respond(
            &id,
            StatusCode::BAD_REQUEST,
            1005,
            "订单采样查询参数无效",
            Value::Null,
        );
    };
    let result = load(&pool, &scope).await;
    if scope.view == View::Latest
        && !matches!(&result, Ok(curve) if !curve.series.is_empty())
        && let Some(sample) = cache.find(scope.device_id, scope.port, OffsetDateTime::now_utc())
        && sample.order_id == scope.order_id
        && sample.order_no == scope.order_no
        && (scope.from..=scope.to).contains(&sample.at)
    {
        return respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            Curve {
                series: vec![Point {
                    ts: sample.at,
                    power_w: Some(f64::from(sample.power_deciwatts) / 10.0),
                    current_a: None,
                    voltage_v: Some(f64::from(sample.voltage_v)),
                    temperature_c: Some(f64::from(sample.temperature_c)),
                    battery_soc: None,
                    meter_kwh: Some(f64::from(sample.charged_mwh) / 1_000_000.0),
                }],
                summary: BTreeMap::new(),
                sampling_interval_seconds: 0,
            },
        );
    }
    match result {
        Ok(curve) => respond(&id, StatusCode::OK, 0, "ok", curve),
        Err(error) => {
            tracing::warn!(%error, "读取订单曲线失败");
            respond(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "订单曲线暂不可读取",
                Value::Null,
            )
        }
    }
}

fn scope<'a>(order_no: &'a str, params: &'a Parameters<'_>) -> Option<Scope<'a>> {
    let order_no = order_no.trim();
    let device_id = params.first("device_id")?.trim();
    if order_no.is_empty() || order_no.len() > 64 || device_id.is_empty() || device_id.len() > 64 {
        return None;
    }
    let order_id = unsigned(params.first("charge_order_id")?).filter(|id| *id > 0)?;
    let port = u8::try_from(unsigned(params.first("port_no")?)?)
        .ok()
        .filter(|port| *port > 0)?;
    let from = OffsetDateTime::parse(params.first("from")?, &Rfc3339).ok()?;
    let to = OffsetDateTime::parse(params.first("to")?, &Rfc3339).ok()?;
    if from >= to || to - from > MAX_WINDOW {
        return None;
    }
    let requested_seconds = match params.first("granularity")? {
        "auto" => 0,
        "15min" => 900,
        "hourly" => 3600,
        _ => return None,
    };
    let view = match params.first("view") {
        Some("latest") => View::Latest,
        Some("history") => View::History,
        _ => View::Series,
    };
    Some(Scope {
        order_no,
        order_id,
        device_id,
        port,
        from,
        to,
        requested_seconds,
        view,
    })
}

/// 沿用 Go 曲线按段读取规则，聚合桶中的累计电量取最后一笔读数。
async fn load(pool: &MySqlPool, scope: &Scope<'_>) -> Result<Curve, sqlx::Error> {
    let mut interval = 0;
    if scope.view != View::Latest {
        let mut count = QueryBuilder::new("SELECT COUNT(*)");
        scope.attach(&mut count);
        let rows: i64 = count.build_query_scalar().fetch_one(pool).await?;
        interval = interval_seconds(scope, rows);
    }
    let mut query = if interval > 0 {
        let mut query = QueryBuilder::new(
            "SELECT MIN(ts), CAST(AVG(power_deciwatts) / 10 AS DOUBLE), CAST(AVG(voltage_v) AS DOUBLE), \
             CAST(AVG(temperature_c) AS DOUBLE), CAST(MAX(CASE WHEN sample_rank = 1 THEN charged_mwh END) / 1000000 AS DOUBLE) \
             FROM (SELECT ts, power_deciwatts, voltage_v, temperature_c, charged_mwh, FLOOR(TIMESTAMPDIFF(SECOND, ",
        );
        query
            .push_bind(sql_time(scope.from))
            .push(", ts) / ")
            .push_bind(interval)
            .push(") AS bucket_no, ROW_NUMBER() OVER (PARTITION BY FLOOR(TIMESTAMPDIFF(SECOND, ")
            .push_bind(sql_time(scope.from))
            .push(", ts) / ")
            .push_bind(interval)
            .push(") ORDER BY ts DESC, id DESC) AS sample_rank");
        scope.attach(&mut query);
        query.push(") AS samples GROUP BY bucket_no ORDER BY bucket_no LIMIT 2000");
        query
    } else {
        let mut query = QueryBuilder::new(
            "SELECT ts, CAST(power_deciwatts / 10 AS DOUBLE), CAST(voltage_v AS DOUBLE), \
             CAST(temperature_c AS DOUBLE), CAST(charged_mwh / 1000000 AS DOUBLE)",
        );
        scope.attach(&mut query);
        if scope.view == View::Latest {
            query.push(" ORDER BY ts DESC, id DESC LIMIT 1");
        } else {
            query.push(" ORDER BY ts, id LIMIT 2000");
        }
        query
    };
    let rows = query
        .build_query_as::<StoredPoint>()
        .fetch_all(pool)
        .await?;
    let series = rows
        .into_iter()
        .map(|(ts, power_w, voltage_v, temperature_c, meter_kwh)| Point {
            ts: ts.assume_utc(),
            power_w,
            voltage_v,
            temperature_c,
            meter_kwh,
            current_a: None,
            battery_soc: None,
        })
        .collect();
    let mut summary = BTreeMap::new();
    if scope.view == View::History {
        let mut query = QueryBuilder::new(
            "SELECT CAST(CAST(MAX(power_deciwatts) / 10 AS DECIMAL(18,6)) AS CHAR), \
            CAST(CAST(AVG(power_deciwatts) / 10 AS DECIMAL(18,6)) AS CHAR), \
            CAST(CAST(MAX(temperature_c) AS DECIMAL(18,6)) AS CHAR)",
        );
        scope.attach(&mut query);
        let (max_power, avg_power, max_temp) = query
            .build_query_as::<(Option<String>, Option<String>, Option<String>)>()
            .fetch_one(pool)
            .await?;
        summary.extend(
            [
                ("max_power_w", max_power),
                ("avg_power_w", avg_power),
                ("max_temperature_c", max_temp),
            ]
            .into_iter()
            .filter_map(|(key, value)| value.map(|value| (key, value))),
        );
    }
    Ok(Curve {
        series,
        summary,
        sampling_interval_seconds: interval,
    })
}

impl Scope<'_> {
    /// 原始、聚合和摘要都使用同一个订单限定条件。
    fn attach(&self, query: &mut QueryBuilder<MySql>) {
        query
            .push(" FROM charge_process WHERE order_no = ")
            .push_bind(self.order_no)
            .push(" AND charge_order_id = ")
            .push_bind(self.order_id)
            .push(" AND device_id = ")
            .push_bind(self.device_id)
            .push(" AND port_no = ")
            .push_bind(self.port)
            .push(" AND ts >= ")
            .push_bind(sql_time(self.from))
            .push(" AND ts <= ")
            .push_bind(sql_time(self.to));
    }
}

fn interval_seconds(scope: &Scope<'_>, points: i64) -> i64 {
    if scope.requested_seconds == 0 && points <= MAX_POINTS {
        0
    } else {
        let span = scope.to.unix_timestamp() - scope.from.unix_timestamp();
        scope.requested_seconds.max(span / MAX_POINTS + 1)
    }
}
