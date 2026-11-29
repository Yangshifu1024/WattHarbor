//! 设备接入使用现有 Gateway MySQL 表与事件信封。

mod process;
mod receipts;
mod snapshots;
pub mod sync_history;

pub use snapshots::{LatestSamples, Snapshot};

use std::net::SocketAddr;

use anyhow::{Context, Result, ensure};
use base64::{Engine, engine::general_purpose::STANDARD};
use protocol_dc589::{
    Frame, PortMeter,
    platform::{EndReport, Heartbeat, Registration},
};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use sqlx::{AssertSqlSafe, MySql, MySqlPool, QueryBuilder, Transaction, types::Json};
use time::{Date, OffsetDateTime, PrimitiveDateTime, format_description::well_known::Rfc3339};
use uuid::Uuid;

use crate::outbox;

/// 验证板号归属、设备启用状态和厂商适配器，并提交注册信息。
/// 返回 `None` 表示设备不可接入，返回布尔值表示是否已有占用中的充电端口。
pub async fn register(pool: &MySqlPool, device: &Registration) -> Result<Option<bool>> {
    let mut tx = pool.begin().await?;
    let id: Option<u64> = sqlx::query_scalar(
        "SELECT d.id FROM device AS d JOIN vendor AS v ON v.id = d.vendor_id \
         WHERE d.live_device_id = ? AND d.status = 'enabled' AND v.adapter_class = 'dc589' \
         AND v.status = 'enabled' AND v.deleted_at IS NULL FOR UPDATE",
    )
    .bind(&device.board_id)
    .fetch_optional(&mut *tx)
    .await
    .context("核验设备开通状态")?;
    let Some(id) = id else {
        tx.rollback().await?;
        return Ok(None);
    };
    let at = mysql_time(OffsetDateTime::now_utc());
    // 版本原始字节留在协议层，数据库的 UTF-8 文本用替换字符表示不可解码字节。
    let version = format!(
        "{}:{}",
        String::from_utf8_lossy(&device.software_id),
        device.software_version
    );
    sqlx::query(
        "UPDATE device SET firmware_version = ?, registered_at = COALESCE(registered_at, ?), \
         last_seen_at = GREATEST(COALESCE(last_seen_at, ?), ?) WHERE id = ?",
    )
    .bind(version)
    .bind(at)
    .bind(at)
    .bind(at)
    .bind(id)
    .execute(&mut *tx)
    .await
    .context("保存设备注册")?;
    let charging: i64 = sqlx::query_scalar(
        "SELECT CAST(EXISTS(SELECT 1 FROM device_port WHERE device_id = ? \
         AND status = 'charging' AND deleted_at IS NULL) AS SIGNED)",
    )
    .bind(&device.board_id)
    .fetch_one(&mut *tx)
    .await
    .context("查询在充端口")?;
    tx.commit().await?;
    Ok(Some(charging != 0))
}

/// 接入阶段支持的持久化设备事件。
pub enum Event<'a> {
    /// A4 心跳。信号和端口状态将随事件事务更新。
    Heartbeat(&'a Heartbeat),
    /// A8 校时。提交后才能向设备回复。
    Clock,
    /// A7/C4/C6/E1 配置回执，保留固件的拒绝码。
    Configuration { code: u8 },
    /// A3 远程控制应答。
    Remote { code: u8 },
    /// C2 上报每个档位的变化，即使两次采样的报文相同。
    Band { id: Uuid, meter: &'a PortMeter },
    /// C0 故障报告，原始端口号及故障码由告警服务解释。
    Fault { port: u8, code: u8 },
    /// B8 启动执行结果。
    Start { port: u8, code: u8 },
    /// BA 停止执行结果。
    Stop { port: u8, code: u8 },
    /// BB 结束报告，平台结算通过持久设备事件取回。
    End(&'a EndReport),
    /// B6/D0 无设备序号，每次接收分配平台 UUID。只有刷卡携带端口。
    Card {
        id: Uuid,
        number: u32,
        port: Option<u8>,
    },
}

/// 按现有事件键与 JSON 格式写入事件及 Outbox，提交后调用方才能确认帧。
pub async fn record_event(
    pool: &MySqlPool,
    outbox: outbox::Table,
    device: &str,
    frame: &Frame,
    event: Event<'_>,
    now: OffsetDateTime,
) -> Result<Vec<Snapshot>> {
    let event_type = match &event {
        Event::Heartbeat(_) => "heartbeat",
        Event::Clock => "time_sync",
        Event::Configuration { .. } => "config_result",
        Event::Remote { .. } => "remote_result",
        Event::Band { .. } => "telemetry",
        Event::Fault { .. } => "fault",
        Event::Start { .. } => "start_result",
        Event::Stop { .. } => "stop_result",
        Event::End(_) => "charge_end",
        Event::Card { port: Some(_), .. } => "card_swipe",
        Event::Card { port: None, .. } => "card_balance_query",
    };
    let received = now.format(&Rfc3339)?;
    let mut hash = Sha256::new();
    hash.update(b"dc589\0");
    hash.update(device);
    hash.update(b"\0");
    hash.update(event_type);
    hash.update(frame.session);
    hash.update(&frame.data);
    if matches!(event, Event::Heartbeat(_)) {
        // 对同一次接收去重，相同载荷在不同采集时刻保留为新事件。
        hash.update(b"\0");
        hash.update(&received);
    }
    if matches!(event, Event::Fault { .. }) {
        // 相同故障可在恢复后重新出现，使用接收时间保持独立报告。
        hash.update(&received);
    }
    let key = match event {
        Event::Band { id, .. } | Event::Card { id, .. } => id.to_string(),
        _ => hex::encode(hash.finalize()),
    };
    let data = event_json(device, frame, event_type, &received, &event);
    let envelope = json!({"event_id": key, "event_type": event_type, "source": "gateway", "occurred_at": received, "data": data});
    let mut tx = pool.begin().await?;
    let mut snapshots = Vec::new();
    let inserted = sqlx::query(
        "INSERT INTO device_event (event_key, protocol_name, device_id, event_type, port_no, event_json, received_at) \
         VALUES (?, 'dc589', ?, ?, ?, ?, ?) ON DUPLICATE KEY UPDATE event_key = event_key",
    ).bind(&key).bind(device).bind(event_type)
        .bind(match event {
            Event::Fault { port, .. } | Event::Start { port, .. } | Event::Stop { port, .. } => port,
            Event::End(report) => report.port,
            Event::Band { meter, .. } => meter.port,
            Event::Card { port, .. } => port.unwrap_or(0),
            _ => 0,
        })
        .bind(Json(data)).bind(mysql_time(now))
        .execute(&mut *tx).await.context("持久化设备事件")?;
    if matches!(event, Event::Card { .. }) {
        sqlx::query("INSERT INTO card_event_delivery (event_key) VALUES (?) ON DUPLICATE KEY UPDATE event_key = event_key")
            .bind(&key).execute(&mut *tx).await.context("登记刷卡投递")?;
    }
    let table = outbox.name();
    sqlx::query(AssertSqlSafe(format!(
        "INSERT INTO {table} (event_id, stream, envelope_json) \
         VALUES (?, 'device_event_stream', ?) ON DUPLICATE KEY UPDATE event_id = event_id"
    )))
    .bind(&key)
    .bind(Json(envelope))
    .execute(&mut *tx)
    .await
    .context("写入设备 Outbox")?;
    if inserted.rows_affected() == 1 {
        match event {
            Event::Start { port, code } => {
                receipts::start(&mut tx, device, port, &frame.session, code, mysql_time(now))
                    .await
                    .context("应用启动回执")?
            }
            Event::Stop { port, code } => {
                receipts::stop(&mut tx, device, port, &frame.session, code, mysql_time(now))
                    .await
                    .context("应用停止回执")?
            }
            Event::End(_) | Event::Band { .. } => {
                // 与软删除设备串行。收到结束报告或分档上报不改变端口占用。
                sqlx::query_scalar::<_, u64>(
                    "SELECT id FROM device WHERE live_device_id = ? FOR UPDATE",
                )
                .bind(device)
                .fetch_one(&mut *tx)
                .await
                .context("核验充电报告的设备")?;
            }
            _ => {}
        }
    }
    if let Event::Heartbeat(heartbeat) = &event {
        persist_heartbeat(
            &mut tx,
            device,
            heartbeat,
            mysql_time(now),
            inserted.rows_affected() == 1,
        )
        .await?;
        if inserted.rows_affected() == 1
            && let Some(sample) = &heartbeat.telemetry
            && !sample.meters.is_empty()
        {
            snapshots = process::insert(
                &mut tx,
                &key,
                device,
                heartbeat.signal,
                mysql_time(now),
                sample,
            )
            .await
            .context("保存订单充电过程")?;
        }
    }
    tx.commit().await?;
    Ok(snapshots)
}

/// 沿用 Go 的事件 JSON 字段和字节数组编码，确保数据可由旧程序反序列化。
fn event_json(
    device: &str,
    frame: &Frame,
    event_type: &str,
    received: &str,
    event: &Event<'_>,
) -> Value {
    let mut data = json!({
        "Protocol": "dc589", "DeviceID": device, "Type": event_type, "Port": 0,
        "ReceivedAt": received, "SessionID": frame.session, "RawPayload": STANDARD.encode(&frame.data),
    });
    match event {
        Event::Heartbeat(heartbeat) => {
            data["Signal"] = json!(heartbeat.signal);
            if let Some(sample) = &heartbeat.telemetry {
                data["DeviceStatus"] = json!(sample.device.status);
                data["VoltageV"] = json!(sample.device.voltage_v);
                data["TemperatureC"] = json!(sample.device.temperature_c);
                data["PortStates"] = json!(STANDARD.encode(&sample.port_states));
                if !sample.meters.is_empty() {
                    data["ChargingPorts"] =
                        Value::Array(sample.meters.iter().map(meter_json).collect());
                }
            }
        }
        Event::Configuration { code } => {
            data["Signal"] = json!(frame.command);
            data["ResultCode"] = json!(code);
        }
        Event::Remote { code } => {
            data["ResultCode"] = json!(code);
        }
        Event::Band { meter, .. } => {
            data["Port"] = json!(meter.port);
            data["PowerDeciWatts"] = json!(meter.power_deciwatts);
            data["ChargingPorts"] = json!([meter_json(meter)]);
        }
        Event::Fault { port, code } => {
            data["Port"] = json!(port);
            data["FaultCode"] = json!(code);
        }
        Event::Start { port, code } | Event::Stop { port, code } => {
            data["Port"] = json!(port);
            data["ResultCode"] = json!(code);
        }
        Event::End(report) => {
            data["Port"] = json!(report.port);
            data["OrderNumber"] = json!(report.order);
            // 旧字段名实际承载 Wh，供 Go 的结算同步继续读取。
            data["EnergyMilliKWh"] = json!(report.charged_wh);
            data["ChargedSeconds"] = json!(report.charged_seconds);
            data["StartedAt"] = json!(
                report
                    .started_at
                    .format(&Rfc3339)
                    .expect("协议时间可编码为 RFC3339")
            );
            data["EndedAt"] = json!(
                report
                    .ended_at
                    .format(&Rfc3339)
                    .expect("协议时间可编码为 RFC3339")
            );
            data["PowerDeciWatts"] = json!(report.power_deciwatts);
            data["StopReason"] = json!(report.stop_reason);
            data["ConsumerType"] = json!(report.consumer);
        }
        Event::Card { id, number, port } => {
            data["EventID"] = json!(id.to_string());
            data["CardNumber"] = json!(number);
            data["Port"] = json!(port.unwrap_or(0));
        }
        Event::Clock => {}
    }
    data
}

fn meter_json(meter: &PortMeter) -> Value {
    json!({
        "Port": meter.port, "RemainingSecs": meter.remaining_seconds,
        "ChargedSeconds": meter.charged_seconds,
        "RemainingMWh": u32::from(meter.remaining_wh) * 1000,
        "ChargedMWh": u32::from(meter.charged_wh) * 1000,
        "PowerDeciWatts": meter.power_deciwatts,
    })
}

/// 记录接收时间与已提供的信号和端口读数。状态值不修改端口占用。
async fn persist_heartbeat(
    tx: &mut Transaction<'_, MySql>,
    device: &str,
    heartbeat: &Heartbeat,
    at: PrimitiveDateTime,
    new_receipt: bool,
) -> Result<()> {
    let id: Option<u64> =
        sqlx::query_scalar("SELECT id FROM device WHERE live_device_id = ? FOR UPDATE")
            .bind(device)
            .fetch_optional(&mut **tx)
            .await?;
    let Some(id) = id else {
        ensure!(!new_receipt, "心跳设备已软删除");
        return Ok(());
    };
    sqlx::query(
        "UPDATE device SET last_seen_at = GREATEST(COALESCE(last_seen_at, ?), ?), \
         last_heartbeat_at = GREATEST(COALESCE(last_heartbeat_at, ?), ?) WHERE id = ?",
    )
    .bind(at)
    .bind(at)
    .bind(at)
    .bind(at)
    .bind(id)
    .execute(&mut **tx)
    .await?;
    if !new_receipt {
        return Ok(());
    }
    sqlx::query("UPDATE device SET signal_strength = ?, signal_at = ? WHERE id = ? AND (signal_at IS NULL OR signal_at < ?)")
        .bind(heartbeat.signal).bind(at).bind(id).bind(at).execute(&mut **tx).await?;
    if let Some(sample) = &heartbeat.telemetry {
        let mut query =
            QueryBuilder::<MySql>::new("UPDATE device_port SET reported_status = CASE port_no");
        for (index, &state) in sample.port_states.iter().enumerate() {
            query
                .push(" WHEN ")
                .push_bind((index + 1) as u8)
                .push(" THEN ")
                .push_bind(state);
        }
        query
            .push(" END, reported_status_at = ")
            .push_bind(at)
            .push(" WHERE device_id = ")
            .push_bind(device)
            .push(" AND port_no BETWEEN 1 AND ")
            .push_bind(sample.port_states.len() as u8)
            .push(
                " AND deleted_at IS NULL AND (reported_status_at IS NULL OR reported_status_at < ",
            )
            .push_bind(at)
            .push(")");
        query.build().execute(&mut **tx).await?;
    }
    Ok(())
}

/// 从注册应答开始计入会话流量，字节数只统计载荷，与 Go 审计一致。
pub struct SessionAudit {
    pub id: [u8; 6],
    pub remote: SocketAddr,
    pub started: OffsetDateTime,
    pub last_active: OffsetDateTime,
    pub bytes_in: u64,
    pub bytes_out: u64,
    pub frames_in: u64,
    pub frames_out: u64,
}

/// 按会话开始的 UTC 月份写入分区，重复保存只更新结束及流量字段。
pub async fn record_session(
    pool: &MySqlPool,
    device: &str,
    audit: &SessionAudit,
    reason: &str,
) -> Result<()> {
    let started = mysql_time(audit.started);
    let month = Date::from_calendar_date(started.year(), started.month(), 1)?;
    let ended = mysql_time(OffsetDateTime::now_utc());
    sqlx::query(
        "INSERT INTO device_session \
         (session_id, device_id, protocol, remote_addr, started_at, last_active_at, ended_at, \
          close_reason, bytes_in, bytes_out, frames_in, frames_out, created_month) \
         VALUES (?, ?, 'tcp', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) AS closing \
         ON DUPLICATE KEY UPDATE last_active_at = closing.last_active_at, ended_at = closing.ended_at, \
         close_reason = closing.close_reason, bytes_in = closing.bytes_in, bytes_out = closing.bytes_out, \
         frames_in = closing.frames_in, frames_out = closing.frames_out",
    ).bind(hex::encode(audit.id)).bind(device).bind(audit.remote.to_string()).bind(started)
        .bind(mysql_time(audit.last_active)).bind(ended).bind(reason).bind(audit.bytes_in)
        .bind(audit.bytes_out).bind(audit.frames_in).bind(audit.frames_out).bind(month)
        .execute(pool).await.context("写入设备会话审计")?;
    Ok(())
}

/// 将接收时刻转为 MySQL 业务表使用的 UTC 毫秒时间。
fn mysql_time(instant: OffsetDateTime) -> PrimitiveDateTime {
    let utc = instant.to_offset(time::UtcOffset::UTC);
    let time = utc
        .time()
        .replace_nanosecond(u32::from(utc.millisecond()) * 1_000_000)
        .expect("毫秒可转换为纳秒");
    PrimitiveDateTime::new(utc.date(), time)
}

#[cfg(test)]
mod tests {
    use std::{env, path::Path};

    use super::*;
    use backend_infra::mysql::{self, Isolation, PoolLimits};
    use protocol_dc589::{DeviceIdentity, platform, port_heartbeats};

    #[tokio::test]
    #[ignore = "需要 TEST_MYSQL_URL 和 TEST_MYSQL_CA 指向已迁移的 Gateway 测试库"]
    async fn heartbeat_updates_reported_fields_and_outbox_atomically() -> Result<()> {
        let url = env::var("TEST_MYSQL_URL").context("缺少 TEST_MYSQL_URL")?;
        let ca = env::var_os("TEST_MYSQL_CA").context("缺少 TEST_MYSQL_CA")?;
        let pool = mysql::connect(
            &url,
            Path::new(&ca),
            PoolLimits::default(),
            Isolation::ReadCommitted,
        )
        .await?;
        let mut nonce = [0; 8];
        getrandom::fill(&mut nonce)
            .map_err(|error| anyhow::anyhow!("生成测试板号失败：{error}"))?;
        let device = format!("{:016}", u64::from_le_bytes(nonce) % 10_u64.pow(16));
        let vendor = format!("rust_gateway_test_{device}");
        let mut fixture = pool.begin().await?;
        let vendor_id = sqlx::query("INSERT INTO vendor (vendor_code, vendor_name, adapter_class) VALUES (?, 'Rust Gateway 测试', 'dc589')")
            .bind(vendor).execute(&mut *fixture).await?.last_insert_id();
        sqlx::query("INSERT INTO device (device_id, vendor_id) VALUES (?, ?)")
            .bind(&device)
            .bind(vendor_id)
            .execute(&mut *fixture)
            .await?;
        sqlx::query("INSERT INTO device_port (device_id, port_no, port_code, status) VALUES (?, 1, ?, 'charging')")
            .bind(&device).bind(format!("RUST-TEST-{device}-1")).execute(&mut *fixture).await?;
        fixture.commit().await?;

        let assertion = verify_heartbeat(&pool, &device).await;
        let mut cleanup = pool.begin().await?;
        sqlx::query("DELETE o FROM event_outbox AS o JOIN device_event AS e ON e.event_key = o.event_id WHERE e.device_id = ?")
            .bind(&device).execute(&mut *cleanup).await?;
        for query in [
            "DELETE FROM device_event WHERE device_id = ?",
            "DELETE FROM device_port WHERE device_id = ?",
            "DELETE FROM device WHERE device_id = ?",
        ] {
            sqlx::query(query)
                .bind(&device)
                .execute(&mut *cleanup)
                .await?;
        }
        sqlx::query("DELETE FROM vendor WHERE id = ?")
            .bind(vendor_id)
            .execute(&mut *cleanup)
            .await?;
        cleanup.commit().await?;
        assertion
    }

    /// 同一帧重放与先后次序不同的采样都须保留原业务端口占用。
    async fn verify_heartbeat(pool: &MySqlPool, device: &str) -> Result<()> {
        let identity = DeviceIdentity {
            board_id: device,
            hardware_version: "HWTEST01",
            software_id: "SWTEST01",
            software_version: 107,
            module_id: "0000000000000001",
            sim: "00000000000000000001",
            signal: 37,
        };
        let registration = platform::parse_registration(&protocol_dc589::register(&identity)?)?;
        ensure!(
            register(pool, &registration).await? == Some(true),
            "重连时须看到已有充电端口"
        );
        let current = port_heartbeats(&identity, &[255], &[])?.remove(0);
        let old = port_heartbeats(&identity, &[1], &[])?.remove(0);
        let now = OffsetDateTime::now_utc();
        let old_at = now - time::Duration::seconds(1);
        for (frame, received) in [(&current, now), (&current, now), (&old, old_at)] {
            let heartbeat = platform::parse_heartbeat(frame)?;
            record_event(
                pool,
                outbox::Table::Dedicated,
                device,
                frame,
                Event::Heartbeat(&heartbeat),
                received,
            )
            .await?;
        }
        let (stored_state, stored_time, business_state): (u8, PrimitiveDateTime, String) = sqlx::query_as(
            "SELECT reported_status, reported_status_at, CAST(status AS CHAR) FROM device_port WHERE device_id = ? AND port_no = 1",
        ).bind(device).fetch_one(pool).await?;
        ensure!(
            stored_state == 255 && stored_time == mysql_time(now) && business_state == "charging",
            "端口报告值须对应较新的采样且保留订单占用"
        );
        sqlx::query("UPDATE device SET deleted_at = UTC_TIMESTAMP(3) WHERE device_id = ?")
            .bind(device)
            .execute(pool)
            .await?;
        let heartbeat = platform::parse_heartbeat(&current)?;
        let rejected = record_event(
            pool,
            outbox::Table::Dedicated,
            device,
            &current,
            Event::Heartbeat(&heartbeat),
            now + time::Duration::seconds(1),
        )
        .await;
        ensure!(rejected.is_err(), "已软删设备的新心跳必须回滚");
        let count: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM device_event AS e JOIN event_outbox AS o ON o.event_id = e.event_key WHERE e.device_id = ?")
            .bind(device).fetch_one(pool).await?;
        ensure!(count == 2, "重放去重后须有两条事件及对应 Outbox");
        Ok(())
    }
}
