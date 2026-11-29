//! 导入任务、首次身份和中央设备归属在既有表上按锁序交接。

use std::collections::BTreeSet;

use serde::Deserialize;
use serde_json::{Value, json};
use sqlx::{MySql, MySqlPool, Row, Transaction, mysql::MySqlRow, types::Json};

use super::{Device, Error, GATEWAY_FAILURE, Input, Job};
use crate::{
    audit::{self, Actor, Change},
    charging::pricing::{Mode, Scheme},
};

fn job(row: &MySqlRow) -> Result<Job, sqlx::Error> {
    Ok(Job {
        import_id: row.try_get("import_id")?,
        status: row.try_get("status")?,
        last_error: row.try_get("last_error")?,
        actor_id: row.try_get("actor_id")?,
        attempts: row.try_get("attempts")?,
    })
}

pub(super) async fn list(pool: &MySqlPool) -> Result<Vec<Job>, sqlx::Error> {
    sqlx::query(
        "SELECT import_id,CAST(status AS CHAR) AS status,last_error,actor_id,attempts
        FROM device_import ORDER BY created_at DESC LIMIT 100",
    )
    .try_map(|row| job(&row))
    .fetch_all(pool)
    .await
}

struct JobRecord {
    job: Job,
    request_json: Json<Value>,
}

async fn record(tx: &mut Transaction<'_, MySql>, id: &str) -> Result<JobRecord, sqlx::Error> {
    sqlx::query(
        "SELECT import_id,CAST(status AS CHAR) AS status,last_error,actor_id,attempts,request_json
        FROM device_import WHERE import_id=? FOR UPDATE",
    )
    .bind(id)
    .try_map(|row| {
        Ok(JobRecord {
            job: job(&row)?,
            request_json: row.try_get("request_json")?,
        })
    })
    .fetch_one(&mut **tx)
    .await
}

pub(super) async fn lock(
    tx: &mut Transaction<'_, MySql>,
    id: &str,
) -> Result<(Job, Vec<Device>), sqlx::Error> {
    let entry = record(tx, id).await?;
    let devices = serde_json::from_value(entry.request_json.0)
        .map_err(|cause| sqlx::Error::Decode(Box::new(cause)))?;
    Ok((entry.job, devices))
}

/// 重复提交只锁定原任务。连接关闭 FOUND_ROWS，无变化时影响行数为零。
pub(super) async fn claim(
    tx: &mut Transaction<'_, MySql>,
    actor: u64,
    input: &Input,
) -> Result<bool, sqlx::Error> {
    let count = sqlx::query(
        "INSERT INTO device_import(import_id,actor_id,request_json,status) VALUES (?,?,?,'pending')
         ON DUPLICATE KEY UPDATE import_id=import_id",
    )
    .bind(&input.import_id)
    .bind(actor)
    .bind(Json(&input.devices))
    .execute(&mut **tx)
    .await?
    .rows_affected();
    Ok(count == 1)
}

pub(super) async fn accept(
    tx: &mut Transaction<'_, MySql>,
    actor: &Actor<'_>,
    input: &Input,
    created: bool,
) -> Result<(), Error> {
    if !created {
        let prior = record(tx, &input.import_id).await?;
        let original = serde_json::from_value::<Vec<Device>>(prior.request_json.0)
            .map_err(|_| Error::Conflict)?;
        if prior.job.actor_id != actor.id || original != input.devices {
            return Err(Error::Conflict);
        }
        return Ok(());
    }
    // 先按站点编号确认仍可运营，再按设备号锁定首次配置。
    let stations: BTreeSet<_> = input.devices.iter().map(|row| row.station_id).collect();
    for station in stations {
        sqlx::query_scalar::<_, u64>(
            "SELECT id FROM station WHERE id=? AND deleted_at IS NULL AND status='active' FOR SHARE",
        )
        .bind(station).fetch_one(&mut **tx).await?;
    }
    let mut ordered: Vec<_> = input.devices.iter().collect();
    ordered.sort_by_cached_key(|device| device.device_id.to_ascii_lowercase());
    for device in &ordered {
        identity(tx, device).await?;
    }
    check_pricing(tx, &input.devices).await?;
    audit::append(
        tx,
        actor,
        Change {
            module: "device_import",
            action: "create",
            target_id: 0,
            request_id: &input.import_id,
            before: Value::Null,
            after: json!(input),
        },
    )
    .await?;
    Ok(())
}

pub(super) async fn identity(
    tx: &mut Transaction<'_, MySql>,
    device: &Device,
) -> Result<(), Error> {
    device.validate_ports()?;
    sqlx::query(
        "INSERT INTO device_import_identity(device_id,request_json) VALUES (?,?)
         ON DUPLICATE KEY UPDATE device_id=device_id",
    )
    .bind(&device.device_id)
    .bind(Json(device))
    .execute(&mut **tx)
    .await?;
    let stored: Json<Value> = sqlx::query_scalar(
        "SELECT request_json FROM device_import_identity WHERE device_id=? FOR UPDATE",
    )
    .bind(&device.device_id)
    .fetch_one(&mut **tx)
    .await?;
    let mut original = serde_json::from_value::<Device>(stored.0).map_err(|_| Error::Conflict)?;
    // 旧版本可能冻结网关必然拒绝的端口数。持锁时只允许纠正此字段。
    if original.validate_ports().is_err() {
        original.port_count = device.port_count;
        if *device == original {
            sqlx::query("UPDATE device_import_identity SET request_json=? WHERE device_id=?")
                .bind(Json(device))
                .bind(&device.device_id)
                .execute(&mut **tx)
                .await?;
        }
    }
    if *device != original {
        return Err(Error::Conflict);
    }
    Ok(())
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct StationRule {
    mode: Option<String>,
    scheme: Option<Scheme>,
}

async fn check_pricing(tx: &mut Transaction<'_, MySql>, devices: &[Device]) -> Result<(), Error> {
    let mut checked = BTreeSet::new();
    for device in devices {
        if checked.contains(&device.station_id) {
            continue;
        }
        let existing =
            sqlx::query_scalar::<_, u64>("SELECT id FROM device_meta WHERE live_device_id=?")
                .bind(&device.device_id)
                .fetch_optional(&mut **tx)
                .await?;
        if existing.is_some() {
            continue;
        }
        checked.insert(device.station_id);
        let raw = sqlx::query_scalar::<_, Json<Value>>(
            "SELECT spec_json FROM pricing_rule WHERE station_id=? AND device_id IS NULL
             AND status='active' AND deleted_at IS NULL ORDER BY version DESC LIMIT 1",
        )
        .bind(device.station_id)
        .fetch_optional(&mut **tx)
        .await?;
        let Some(rule) = raw
            .and_then(|raw| serde_json::from_value::<Option<StationRule>>(raw.0).ok())
            .map(Option::unwrap_or_default)
        else {
            continue;
        };
        // 当前受理的 DC589 协议支持合法方案中的全部计量方式。
        let result = if let Some(scheme) = rule.scheme {
            scheme.validate_input().map_err(str::to_owned)
        } else {
            let mode = rule.mode.unwrap_or_default();
            if Mode::known(&mode) {
                Ok(())
            } else {
                Err(format!("无法识别的计费方式：{mode}"))
            }
        };
        if let Err(reason) = result {
            return Err(Error::Metering(format!(
                "设备 {} 无法执行该站点的计费方式：{reason}，请检查所选通信协议或站点计费方式",
                device.device_id
            )));
        }
    }
    Ok(())
}

pub(super) async fn failed(tx: &mut Transaction<'_, MySql>, id: &str) -> Result<(), sqlx::Error> {
    sqlx::query(
        "UPDATE device_import SET status='failed',last_error=?,attempts=attempts+1 WHERE import_id=?",
    )
    .bind(GATEWAY_FAILURE).bind(id).execute(&mut **tx).await?;
    Ok(())
}

pub(super) async fn complete(
    tx: &mut Transaction<'_, MySql>,
    actor: &Actor<'_>,
    job: &Job,
    devices: &[&Device],
) -> Result<(), Error> {
    for device in devices {
        let existing = sqlx::query_as::<_, (Option<u64>, Option<u64>)>(
            "SELECT vendor_id,station_id FROM device_meta WHERE device_id=?
             ORDER BY deleted_at IS NOT NULL,id LIMIT 1 FOR UPDATE",
        )
        .bind(&device.device_id)
        .fetch_optional(&mut **tx)
        .await?;
        if let Some((vendor, station)) = existing {
            if vendor != Some(device.vendor_id) || station != Some(device.station_id) {
                return Err(Error::Conflict);
            }
            continue;
        }
        sqlx::query(
            "INSERT INTO device_meta(device_id,vendor_id,station_id,model,protocol_adapter,charge_mode)
             VALUES (?,?,?,?,?,COALESCE(NULLIF(?,''),DEFAULT(charge_mode)))",
        )
        .bind(&device.device_id).bind(device.vendor_id).bind(device.station_id)
        .bind(&device.model).bind(&device.protocol_adapter).bind(&device.charge_mode)
        .execute(&mut **tx).await?;
    }
    sqlx::query(
        "UPDATE device_import SET status='completed',last_error=NULL,attempts=attempts+1,retryable=0 WHERE import_id=?",
    )
    .bind(&job.import_id).execute(&mut **tx).await?;
    audit::append(
        tx,
        actor,
        Change {
            module: "device_import",
            action: "complete",
            target_id: 0,
            request_id: &job.import_id,
            before: Value::Null,
            after: json!({"import_id":job.import_id, "count":devices.len()}),
        },
    )
    .await?;
    Ok(())
}
