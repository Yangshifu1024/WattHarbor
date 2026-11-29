//! Central 的有界 Gateway 心跳证据请求及响应校验。

use std::time::Duration as Timeout;

use anyhow::ensure;
use backend_infra::service_client::Client;
use reqwest::{Method, StatusCode};
use serde::{Deserialize, Serialize};
use time::OffsetDateTime;

use super::end::segments::{Event, MAX_PAGE_SAMPLES};

pub(super) const MAX_BATCH: usize = 20;

#[derive(Clone, Copy, Serialize)]
pub(super) struct Target<'a> {
    pub device_id: &'a str,
    pub port_no: u8,
    #[serde(with = "time::serde::rfc3339")]
    pub started_at: OffsetDateTime,
    pub after_id: u64,
}

#[derive(Deserialize)]
struct Reply {
    evidence: Vec<Page>,
}

#[derive(Deserialize)]
pub(super) struct Page {
    device_id: String,
    port_no: u8,
    pub samples: Vec<Event>,
    pub complete: bool,
    #[serde(default)]
    pub latest_only: bool,
    pub next_after_id: u64,
}

pub(super) async fn read(
    gateway: &Client,
    targets: &[Target<'_>],
    until: OffsetDateTime,
) -> anyhow::Result<Vec<Page>> {
    request(gateway, targets, None, Some(until)).await
}

/// 请求较小的心跳页；旧版 Gateway 可忽略 page_size，响应仍须通过字节数和行数校验。
pub(super) async fn read_pages(
    gateway: &Client,
    targets: &[Target<'_>],
    page_size: Option<usize>,
) -> anyhow::Result<Vec<Page>> {
    request(gateway, targets, page_size, None).await
}

async fn request(
    gateway: &Client,
    targets: &[Target<'_>],
    page_size: Option<usize>,
    until: Option<OffsetDateTime>,
) -> anyhow::Result<Vec<Page>> {
    ensure!(
        (1..=MAX_BATCH).contains(&targets.len()),
        "计量证据目标数无效"
    );
    #[derive(Serialize)]
    struct Request<'a> {
        requests: &'a [Target<'a>],
        #[serde(skip_serializing_if = "Option::is_none")]
        page_size: Option<usize>,
        #[serde(
            with = "time::serde::rfc3339::option",
            skip_serializing_if = "Option::is_none"
        )]
        live_until: Option<OffsetDateTime>,
    }
    let request = gateway
        .request(
            Method::POST,
            &["api", "v1", "internal", "charging-evidence"],
        )
        .json(&Request {
            requests: targets,
            page_size,
            live_until: until,
        })
        .timeout(Timeout::from_secs(5));
    let response = Client::send(request).await?;
    response
        .error_for_status_ref()
        .map_err(reqwest::Error::without_url)?;
    let reply: Reply = Client::bounded_json(response, StatusCode::OK, 4 << 20).await?;
    ensure!(
        reply.evidence.len() == targets.len(),
        "计量证据批次长度不符"
    );
    for (page, target) in reply.evidence.iter().zip(targets) {
        ensure!(
            page.device_id == target.device_id
                && page.port_no == target.port_no
                && page.samples.len() <= MAX_PAGE_SAMPLES
                && (page.complete
                    || page.next_after_id > target.after_id
                    || (until.is_some() && page.latest_only && page.samples.len() <= 1)),
            "计量证据端口或分页无效"
        );
    }
    Ok(reply.evidence)
}
