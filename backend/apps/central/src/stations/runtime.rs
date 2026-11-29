//! 合并 Central 运营状态和 Gateway 的物理状态，保留未知字段。

use crate::device_summaries;
use backend_infra::service_client::Client;
use serde::Serialize;
use sqlx::{MySql, MySqlPool, QueryBuilder};
use time::{Duration, OffsetDateTime};

pub(super) struct Device {
    pub station: u64,
    id: String,
    status: String,
}

#[derive(Serialize)]
pub(super) struct Counts {
    available_port_count: Option<u64>,
    total_port_count: Option<u64>,
}

#[derive(Serialize)]
pub(super) struct Runtime {
    #[serde(flatten)]
    pub ports: Counts,
    device_id: String,
    status: String,
    #[serde(with = "time::serde::rfc3339::option")]
    last_heartbeat_at: Option<OffsetDateTime>,
    online: bool,
    runtime_available: bool,
}

impl Counts {
    pub(super) fn zero() -> Self {
        Self {
            available_port_count: Some(0),
            total_port_count: Some(0),
        }
    }

    pub(super) fn add(&mut self, next: Self) {
        self.available_port_count = self
            .available_port_count
            .zip(next.available_port_count)
            .map(|(a, b)| a + b);
        self.total_port_count = self
            .total_port_count
            .zip(next.total_port_count)
            .map(|(a, b)| a + b);
    }
}

pub(super) async fn devices(db: &MySqlPool, ids: &[u64]) -> Result<Vec<Device>, sqlx::Error> {
    if ids.is_empty() {
        return Ok(Vec::new());
    }
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT station_id, device_id, CAST(status AS CHAR) FROM device_meta
         WHERE deleted_at IS NULL AND status <> 'retired' AND station_id IN (",
    );
    let mut stations = query.separated(", ");
    for station in ids {
        stations.push_bind(*station);
    }
    stations.push_unseparated(") ORDER BY station_id, device_id");
    let rows: Vec<(u64, String, String)> = query.build_query_as().fetch_all(db).await?;
    Ok(rows
        .into_iter()
        .map(|(station, id, status)| Device {
            station,
            id,
            status,
        })
        .collect())
}

pub(super) async fn views(gateway: Option<&Client>, devices: &[Device]) -> Vec<Runtime> {
    let ids: Vec<_> = devices.iter().map(|device| device.id.as_str()).collect();
    let known = device_summaries::read(gateway, &ids).await;
    let now = OffsetDateTime::now_utc();
    devices
        .iter()
        .map(|device| {
            let summary = known.get(&device.id);
            let ports = summary
                .and_then(|row| row.ports.as_ref())
                .map(|rows| rows.len() as u64);
            let available = ports.and_then(|_| {
                if device.status == "enabled" {
                    summary
                        .and_then(|row| row.available_port_count)
                        .map(u64::from)
                } else {
                    Some(0)
                }
            });
            let last_heartbeat_at = summary.and_then(|row| row.last_heartbeat_at);
            Runtime {
                ports: Counts {
                    available_port_count: available,
                    total_port_count: ports,
                },
                device_id: device.id.clone(),
                status: device.status.clone(),
                last_heartbeat_at,
                online: last_heartbeat_at.is_some_and(|last| now - last < Duration::hours(1)),
                runtime_available: summary.is_some(),
            }
        })
        .collect()
}
