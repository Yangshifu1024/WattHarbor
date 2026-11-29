//! 批量开通设备及端口，保留首次请求的幂等身份。

use std::collections::HashSet;

use axum::{
    Extension,
    body::Bytes,
    extract::{State, rejection::BytesRejection},
    http::StatusCode,
    response::Response,
};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::{MySql, MySqlPool, QueryBuilder, Transaction, types::Json};

use super::{RequestId, decode_json, respond};

#[derive(Deserialize)]
struct Batch {
    devices: Vec<Device>,
}

/// 首次开通快照与 Go 使用相同的字段名及空型号语义。
#[derive(Default, Deserialize, Serialize, Eq, PartialEq)]
#[serde(default)]
struct Device {
    device_id: String,
    vendor_id: u64,
    station_id: u64,
    port_count: u8,
    model: Option<String>,
}

enum ProvisionError {
    Conflict,
    Storage(sqlx::Error),
}

impl From<sqlx::Error> for ProvisionError {
    fn from(error: sqlx::Error) -> Self {
        Self::Storage(error)
    }
}

/// 在同一事务中开通整批设备，任一设备失败时整批回滚。
pub(super) async fn request(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let Some(batch) =
        decode_json::<Batch>(body).filter(|batch| (1..=100).contains(&batch.devices.len()))
    else {
        return respond(
            &id,
            StatusCode::BAD_REQUEST,
            1005,
            "invalid device batch",
            Value::Null,
        );
    };
    let mut identities = HashSet::with_capacity(batch.devices.len());
    for device in &batch.devices {
        if !device.valid() || !identities.insert(device.device_id.to_ascii_lowercase()) {
            return respond(
                &id,
                StatusCode::BAD_REQUEST,
                1005,
                "invalid device parameters",
                Value::Null,
            );
        }
    }
    match provision_batch(&pool, &batch.devices).await {
        Ok(()) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"provisioned":batch.devices.len()}),
        ),
        Err(ProvisionError::Conflict | ProvisionError::Storage(sqlx::Error::RowNotFound)) => {
            respond(
                &id,
                StatusCode::CONFLICT,
                2009,
                "设备已存在且参数不同，或厂商无效（dc589 最多 20 路）",
                Value::Null,
            )
        }
        Err(ProvisionError::Storage(error)) => {
            tracing::warn!(%error, "设备批量开通失败");
            respond(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "设备配置暂时不可用",
                Value::Null,
            )
        }
    }
}

impl Device {
    fn valid(&self) -> bool {
        (8..=32).contains(&self.device_id.len())
            && self
                .device_id
                .bytes()
                .all(|byte| byte.is_ascii_alphanumeric() || matches!(byte, b'_' | b'-'))
            && self.vendor_id > 0
            && self.station_id > 0
            && self.port_count > 0
            && self
                .model
                .as_ref()
                .is_none_or(|model| model.chars().count() <= 128)
    }
}

async fn provision_batch(pool: &MySqlPool, devices: &[Device]) -> Result<(), ProvisionError> {
    let mut tx = pool.begin().await?;
    for device in devices {
        provision_one(&mut tx, device).await?;
    }
    tx.commit().await?;
    Ok(())
}

/// 先锁厂商，再锁首次请求身份，阻止并行更换适配器及覆盖首次配置。
async fn provision_one(
    tx: &mut Transaction<'_, MySql>,
    device: &Device,
) -> Result<(), ProvisionError> {
    let vendor = sqlx::query_as::<_, (String,String)>(
        "SELECT CAST(status AS CHAR), adapter_class FROM vendor WHERE id = ? AND deleted_at IS NULL FOR SHARE",
    ).bind(device.vendor_id).fetch_one(&mut **tx).await?;
    if vendor.0 != "enabled"
        || (vendor.1 == "dc589" && device.port_count > protocol_dc589::MAX_PORT_COUNT)
    {
        return Err(ProvisionError::Conflict);
    }
    sqlx::query("INSERT INTO device_provision (device_id, request_json) VALUES (?, ?) ON DUPLICATE KEY UPDATE device_id = device_id")
        .bind(&device.device_id).bind(Json(device)).execute(&mut **tx).await?;
    let registered: Json<Value> = sqlx::query_scalar(
        "SELECT request_json FROM device_provision WHERE device_id = ? FOR UPDATE",
    )
    .bind(&device.device_id)
    .fetch_one(&mut **tx)
    .await?;
    let Ok(original) = serde_json::from_value::<Device>(registered.0) else {
        return Err(ProvisionError::Conflict);
    };
    if original != *device {
        return Err(ProvisionError::Conflict);
    }
    let existing = sqlx::query_as::<_, (u64, Option<u64>, u8)>(
        "SELECT vendor_id, station_id, port_count FROM device WHERE device_id = ? LIMIT 1",
    )
    .bind(&device.device_id)
    .fetch_optional(&mut **tx)
    .await?;
    if let Some((vendor, station, ports)) = existing {
        if (vendor, station, ports)
            != (device.vendor_id, Some(device.station_id), device.port_count)
        {
            return Err(ProvisionError::Conflict);
        }
        return Ok(());
    }
    sqlx::query("INSERT INTO device (device_id, vendor_id, station_id, port_count, model, status) VALUES (?, ?, ?, ?, ?, 'enabled')")
        .bind(&device.device_id).bind(device.vendor_id).bind(device.station_id).bind(device.port_count)
        .bind(&device.model).execute(&mut **tx).await?;
    let mut ports = QueryBuilder::<MySql>::new(
        "INSERT INTO device_port (device_id, port_no, port_code, status) ",
    );
    ports.push_values(1..=device.port_count, |mut row, port| {
        row.push_bind(&device.device_id)
            .push_bind(port)
            .push_bind(format!("{}-{port}", device.device_id))
            .push_bind("idle");
    });
    ports.build().execute(&mut **tx).await?;
    Ok(())
}
