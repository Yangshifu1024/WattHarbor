//! 单连接临时表隔离扫描夹具，验证异常心跳不能阻断后续停机。
use super::*;
use axum::{Json as HttpJson, response::IntoResponse};
use backend_infra::mysql::{self, Isolation, PoolLimits};
use std::path::Path;
use tokio::net::TcpListener;

#[tokio::test]
#[ignore = "需要隔离 Central MySQL 及其 CA"]
async fn evidence_failure_does_not_block_deadlines_or_later_pages() -> Result<()> {
    let pool = mysql::connect(
        &std::env::var("TEST_MYSQL_URL")?,
        Path::new(&std::env::var("MYSQL_CA_PATH")?),
        PoolLimits {
            max_connections: 1,
            ..Default::default()
        },
        Isolation::ReadCommitted,
    )
    .await?;
    for ddl in [
        "CREATE TEMPORARY TABLE charge_order (id BIGINT UNSIGNED PRIMARY KEY, order_no VARCHAR(20), user_id BIGINT UNSIGNED, device_id VARCHAR(20), port_no TINYINT UNSIGNED, started_at DATETIME(3), business_status VARCHAR(20), deleted_at DATETIME)",
        "CREATE TEMPORARY TABLE charge_order_pricing (charge_order_id BIGINT UNSIGNED PRIMARY KEY, pricing_snapshot JSON)",
        "CREATE TEMPORARY TABLE card_charge (charge_order_id BIGINT UNSIGNED PRIMARY KEY, purchased_minutes SMALLINT UNSIGNED)",
        "CREATE TEMPORARY TABLE charge_billing_cutoff (charge_order_id BIGINT UNSIGNED PRIMARY KEY, cutoff_at DATETIME(3), reason VARCHAR(32), electric_cents BIGINT, service_cents BIGINT)",
    ] {
        sqlx::query(ddl).execute(&pool).await?;
    }
    for (id, device, mode, minutes) in [
        (1u64, "stale", "amount", 0),
        (2, "expired", "duration", 1),
        (3, "meter", "amount", 0),
    ] {
        sqlx::query("INSERT INTO charge_order VALUES (?,?,1,?,1, UTC_TIMESTAMP(3) - INTERVAL 2 HOUR,'charging',NULL)")
            .bind(id).bind(device).bind(device).execute(&pool).await?;
        let offer = json!({"id":1,"station_id":1,"name":"fixture","mode":mode,"price_cents":1,"duration_minutes":minutes});
        sqlx::query("INSERT INTO charge_order_pricing VALUES (?,?)")
            .bind(id)
            .bind(Json(json!({"offer":offer})))
            .execute(&pool)
            .await?;
    }

    let (gateway, server) = fixture_gateway().await?;
    let mut cursor = 0;
    let (accepted, result) = AutoStop::new(pool.clone(), Some(gateway), OffsetDateTime::now_utc)
        .sweep(&mut cursor)
        .await;
    server.abort();
    assert!(result.unwrap_err().to_string().contains("订单 1"));
    assert_eq!((accepted, cursor), (2, 0));
    let cutoffs: Vec<(u64, String)> = sqlx::query_as(
        "SELECT charge_order_id, reason FROM charge_billing_cutoff ORDER BY charge_order_id",
    )
    .fetch_all(&pool)
    .await?;
    assert_eq!(
        cutoffs,
        [
            (2, "duration_exhausted".into()),
            (3, "automatic_stop".into())
        ]
    );
    Ok(())
}

/// 在真实 HTTP 请求上核对目标隔离、分页游标和单页大小。
#[tokio::test]
async fn reads_complete_evidence_one_order_at_a_time() -> Result<()> {
    let (gateway, server) = fixture_gateway().await?;
    let mut order = Order {
        id: 1,
        number: "fixture".into(),
        user: 1,
        device: "stale".into(),
        port: 1,
        start: OffsetDateTime::now_utc() - Duration::hours(2),
        snapshot: None,
        has_cutoff: false,
    };
    assert!(complete_evidence(&gateway, &order).await.is_err());
    order.device = "meter".into();
    let samples = complete_evidence(&gateway, &order).await?;
    assert_eq!(samples.len(), 3);
    assert!(no_power(&samples, "meter", 1, OffsetDateTime::now_utc()));
    server.abort();
    Ok(())
}

async fn fixture_gateway() -> Result<(Client, tokio::task::JoinHandle<std::io::Result<()>>)> {
    let start = OffsetDateTime::now_utc() - Duration::seconds(64);
    let evidence = move |HttpJson(body): HttpJson<Value>| async move {
        let targets = body["requests"].as_array().unwrap();
        assert_eq!(targets.len(), 1);
        assert_eq!(body["page_size"], PAGE_SIZE);
        if targets[0]["device_id"] == "stale" {
            return StatusCode::BAD_REQUEST.into_response();
        }
        assert_eq!(targets[0]["device_id"], "meter");
        let (offsets, complete, next): (&[i64], _, _) = match targets[0]["after_id"].as_u64() {
            Some(0) => (&[0, 30], false, 7),
            Some(7) => (&[60], true, 0),
            _ => panic!("证据游标未前进"),
        };
        let samples: Vec<_> = offsets.iter().map(|&seconds| {
            let at = start + Duration::seconds(seconds);
            json!({"Type":"heartbeat","DeviceID":"meter","ReceivedAt":at.format(&time::format_description::well_known::Rfc3339).unwrap(),"ChargingPorts":[{"Port":1,"PowerDeciWatts":0}]})
        }).collect();
        HttpJson(json!({"code":0,"data":{"evidence":[{"device_id":"meter","port_no":1,"samples":samples,"complete":complete,"next_after_id":next}]}})).into_response()
    };
    let app = Router::new()
        .route("/api/v1/internal/charging-evidence", post(evidence))
        .route("/api/v1/internal/charge-orders/stop", post(|| async {
            (StatusCode::ACCEPTED, HttpJson(json!({"code":0,"data":{"accepted":true,"command_id":"fixture","status":"accepted"}})))
        }));
    let listener = TcpListener::bind("127.0.0.1:0").await?;
    let gateway = Client::new(&format!("http://{}", listener.local_addr()?), "fixture")?;
    let server = tokio::spawn(async move { axum::serve(listener, app).await });
    Ok((gateway, server))
}
