//! 旧订单、未来订单和网关时钟边界上的单项拒绝均不能影响同批正常订单的费用。

use super::*;
use axum::{Json as HttpJson, Router, http::StatusCode, response::IntoResponse, routing::post};
use backend_infra::mysql::{self, Isolation, PoolLimits};
use serde_json::{Value, json};
use time::format_description::well_known::Rfc3339;

#[tokio::test]
#[ignore = "需要隔离 Central MySQL"]
async fn invalid_windows_preserve_other_orders_readings_and_fees() -> anyhow::Result<()> {
    let now = OffsetDateTime::now_utc() - Duration::seconds(1);
    let orders: Vec<_> = [(3, 10), (4, 8 * 1440), (5, 7 * 1440 - 1), (6, -10), (1, 10)]
        .into_iter()
        .map(|(port, minutes)| TargetOrder {
            id: u64::from(port),
            device: "board",
            port,
            started_at: now - Duration::minutes(minutes),
        })
        .collect();
    let handler = move |HttpJson(body): HttpJson<Value>| async move {
        let mut pages = Vec::new();
        // Gateway 时钟快两分钟；处于七日边缘的目标仍可能整批收到 HTTP 400。
        let gateway_now = now + Duration::minutes(2);
        for target in body["requests"].as_array().unwrap() {
            let start =
                OffsetDateTime::parse(target["started_at"].as_str().unwrap(), &Rfc3339).unwrap();
            if !(gateway_now - Duration::days(7)..=gateway_now).contains(&start) {
                return StatusCode::BAD_REQUEST.into_response();
            }
            let port = target["port_no"].as_u64().unwrap();
            pages.push(json!({"device_id":"board","port_no":port,"complete":true,"next_after_id":0,
                "samples":[{"Type":"heartbeat","DeviceID":"board","ReceivedAt":now.format(&Rfc3339).unwrap(),
                    "ChargingPorts":[{"Port":port,"ChargedSeconds":600,"ChargedMWh":port*1_000_000}]}]}));
        }
        HttpJson(json!({"code":0,"data":{"evidence":pages}})).into_response()
    };
    let pool = mysql::connect(
        &std::env::var("TEST_MYSQL_URL")?,
        std::path::Path::new(&std::env::var("TEST_MYSQL_CA")?),
        PoolLimits {
            max_connections: 1,
            ..Default::default()
        },
        Isolation::ReadCommitted,
    )
    .await?;
    sqlx::query("CREATE TEMPORARY TABLE charge_order_pricing (charge_order_id BIGINT UNSIGNED, pricing_snapshot JSON)").execute(&pool).await?;
    sqlx::query("CREATE TEMPORARY TABLE card_charge (charge_order_id BIGINT UNSIGNED, paid_cents BIGINT, purchased_minutes SMALLINT UNSIGNED)").execute(&pool).await?;
    let mut scheme: pricing::Scheme = serde_json::from_value(json!({
        "name":"按电量","amount":{"algorithm":"server_energy","periods":[{"end_minute":1440,"electric_cents":100}]},
        "packages":[{"id":1,"name":"预付","mode":"amount","price_cents":1000}]
    }))?;
    scheme.normalize();
    let spec: Value = serde_json::from_str(&pricing::first_package_spec(&scheme).unwrap())?;
    let frozen =
        json!({"rule":{"spec":spec},"offer":scheme.offers(1,1,"board").unwrap().remove(0)});
    for id in [1_u64, 3] {
        sqlx::query("INSERT INTO charge_order_pricing VALUES (?,?)")
            .bind(id)
            .bind(Json(&frozen))
            .execute(&pool)
            .await?;
    }
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await?;
    let gateway = Client::new(&format!("http://{}", listener.local_addr()?), "fixture")?;
    let server = tokio::spawn(async move {
        axum::serve(
            listener,
            Router::new().route("/api/v1/internal/charging-evidence", post(handler)),
        )
        .await
    });
    let views = read_batch(&pool, Some(&gateway), &orders).await;
    server.abort();
    assert_eq!(views.len(), orders.len());
    for ((live, reason), order) in views.into_iter().zip(orders) {
        if matches!(order.port, 1 | 3) {
            let live = live.unwrap();
            assert_eq!(
                (reason, live.seconds, live.kwh),
                ("", 600, f64::from(order.port))
            );
            assert_eq!(live.fee.unwrap().total_cents, i64::from(order.port) * 100);
        } else {
            assert!(live.is_none());
            assert_eq!(reason, UNAVAILABLE);
        }
    }
    Ok(())
}
