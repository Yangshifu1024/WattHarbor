//! 连续 15 秒心跳跨页时，原始功率档位和累计电量一直保留到冻结、预算停机和最终计费。
use super::*;
use crate::charging::{
    end::segments::budget_meter,
    pricing::{self, budget},
};
use axum::{
    Json, Router,
    extract::RawQuery,
    routing::{get, post},
};
use time::Duration;

#[tokio::test]
async fn multi_day_power_evidence_survives_paging_freezing_and_pricing() -> Result<()> {
    const LAST: u32 = 2601 * 4;
    let start = OffsetDateTime::parse("2026-10-01T00:00:00Z", &Rfc3339)?;
    let at = move |i: u32| start + Duration::seconds(i64::from(i) * 15);
    let sample = move |i: u32| {
        json!({
            "Type":"heartbeat","DeviceID":"long","ReceivedAt":at(i).format(&Rfc3339).unwrap(),
            "ChargingPorts":[{"Port":1,"ChargedSeconds": i*15,"ChargedMWh":i*1000,"PowerDeciWatts":if i.is_multiple_of(2) {1000} else {2000}}]
        })
    };
    let page = move |RawQuery(query): RawQuery| async move {
        let url = reqwest::Url::parse(&format!("http://localhost/?{}", query.unwrap())).unwrap();
        let after: u32 = url
            .query_pairs()
            .find(|(key, _)| key == "after_id")
            .unwrap()
            .1
            .parse()
            .unwrap();
        let last = (after + 256).min(LAST + 1);
        let items: Vec<_> = (after + 1..=last)
            .map(|id| {
                // 第 256、257 个事件跨页倒序入库，设备时间与累计电量仍一致。
                let tick = match id {
                    256 => 256,
                    257 => 255,
                    _ => id - 1,
                };
                json!({"id":id,"payload":sample(tick).to_string()})
            })
            .collect();
        let next = if last == LAST + 1 { 0 } else { last };
        Json(json!({"code":0,"data":{"items":items, "next_after_id":next}}))
    };
    let freeze_reply = |Json(body): Json<Value>| async move {
        let payload = body["payload"].as_str().unwrap();
        assert!(payload.len() > 65_535);
        Json(json!({"code":0,"data":{"payload":payload}}))
    };
    let app = Router::new()
        .route("/api/v1/internal/devices/long/meter-samples", get(page))
        .route(
            "/api/v1/internal/charge-end-deliveries/freeze",
            post(freeze_reply),
        );
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await?;
    let gateway = Client::new(&format!("http://{}", listener.local_addr()?), "fixture")?;
    let server = tokio::spawn(async move { axum::serve(listener, app).await });
    let end: Event = serde_json::from_value(
        json!({"DeviceID":"long","Port":1,"StartedAt":start.format(&Rfc3339)?,
        "EndedAt":at(LAST).format(&Rfc3339)?,"ReceivedAt":at(LAST).format(&Rfc3339)?,"EnergyMilliKWh":LAST,"ChargedSeconds":LAST*15}),
    )?;
    let (segments, paged) = read_segments(&gateway, Some(start), u64::from(LAST) + 2, &end).await?;
    assert!(paged);
    let mut candidate: EndResult =
        serde_json::from_value(json!({"order_no":"A","charge_order_id":1}))?;
    candidate.meter = EndMeter {
        segments,
        charged_wh: LAST,
        charged_seconds: LAST * 15,
        ended_at: at(LAST),
        ..EndMeter::default()
    };
    let frozen = freeze(&gateway, 1, candidate, paged).await?;
    let mut samples = Vec::new();
    for i in 0..=LAST {
        samples.push(serde_json::from_value(sample(i))?);
    }
    let mut meter =
        budget_meter(start, at(LAST), "long", 1, &samples, Duration::seconds(30)).unwrap();
    assert_eq!(meter.segments.len(), LAST as usize);
    assert!(meter.segments == frozen.meter.segments);
    meter.segments = frozen.meter.segments;
    let mut scheme: pricing::Scheme = serde_json::from_value(json!({
        "name":"两天功率套餐","policy":{"max_minutes":2880,"free_minutes":2600},
        "amount":{"algorithm":"server_realtime_power", "periods":[{"end_minute":1440,
            "tiers":[{"max_watts":100,"electric_cents":60},{"max_watts":9990,"electric_cents":180}]}]},
        "packages":[{"id":1,"name":"预付","mode":"amount","price_cents":5000}]
    }))?;
    scheme.normalize();
    scheme.validate_input().unwrap();
    let rule = pricing::Rule {
        rule_id: 1,
        station_id: 1,
        version: 1,
        spec: serde_json::from_str(&pricing::first_package_spec(&scheme).unwrap())?,
    };
    let offer = scheme.offers(1, 1, "long").unwrap().remove(0);
    let plan = budget::reached(&rule, &offer, &meter).unwrap().unwrap();
    assert_eq!(plan.accrued_cents, 5202);
    assert_eq!(plan.exact_fee.unwrap().total_cents, 5000);
    assert_eq!(
        pricing::price(&scheme, &offer, &meter).unwrap().total_cents,
        5000
    );
    server.abort();
    Ok(())
}
