//! 查询调用方已授权的设备，缺失摘要继续作为未知状态处理。

use std::collections::{HashMap, HashSet};

use backend_infra::service_client::Client;
use reqwest::{Method, StatusCode};
use serde::{Deserialize, Serialize};
use time::OffsetDateTime;
use tokio::time::{Instant, timeout_at};

#[derive(Deserialize)]
struct Reply {
    items: Option<Vec<Summary>>,
}

#[derive(Deserialize)]
pub(crate) struct Summary {
    device_id: String,
    pub vendor_name: Option<String>,
    #[serde(default, with = "time::serde::rfc3339::option")]
    pub last_heartbeat_at: Option<OffsetDateTime>,
    pub signal_strength: Option<u8>,
    #[serde(default, with = "time::serde::rfc3339::option")]
    pub signal_at: Option<OffsetDateTime>,
    pub available_port_count: Option<u32>,
    pub ports: Option<Vec<Port>>,
}

#[derive(Deserialize, Serialize)]
pub(crate) struct Port {
    port_no: u8,
    status_code: Option<u8>,
    #[serde(default, with = "time::serde::rfc3339::option")]
    status_at: Option<OffsetDateTime>,
}

pub(crate) async fn read(gateway: Option<&Client>, ids: &[&str]) -> HashMap<String, Summary> {
    let mut known = HashMap::new();
    if let Some(gateway) = gateway {
        let until = Instant::now() + std::time::Duration::from_secs(5);
        for chunk in ids.chunks(100) {
            match timeout_at(until, batch(gateway, chunk)).await {
                Ok(Ok(items)) => {
                    known.extend(items.into_iter().map(|row| (row.device_id.clone(), row)))
                }
                Ok(Err(cause)) => tracing::debug!(%cause, "设备摘要批次不可读"),
                Err(_) => break,
            }
        }
    }
    known
}

async fn batch(gateway: &Client, ids: &[&str]) -> anyhow::Result<Vec<Summary>> {
    let mut expected: HashSet<_> = ids.iter().copied().collect();
    let query: Vec<_> = ids.iter().map(|id| ("device_id", *id)).collect();
    let request = gateway
        .request(Method::GET, &["api", "v1", "internal", "device-summaries"])
        .query(&query);
    let response = Client::send(request).await?;
    let reply: Reply = Client::bounded_json(response, StatusCode::OK, 2 << 20).await?;
    let items = reply.items.unwrap_or_default();
    anyhow::ensure!(
        items
            .iter()
            .all(|item| expected.remove(item.device_id.as_str())),
        "Gateway 摘要包含重复或未请求的设备",
    );
    Ok(items)
}
