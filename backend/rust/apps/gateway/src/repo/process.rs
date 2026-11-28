//! 将设备心跳的真实计量关联到已确认启动的充电订单。

use protocol_dc589::{PortMeter, platform::HeartbeatTelemetry};
use sqlx::{MySql, QueryBuilder, Transaction};
use time::PrimitiveDateTime;

use super::Snapshot;

/// 在设备事件事务内按端口顺序锁定当前占用，再按启动确认时间关联计量。
/// 不锁定启动命令行，避免与启动回执锁定命令后再锁定端口的顺序冲突。
pub(super) async fn insert(
    tx: &mut Transaction<'_, MySql>,
    key: &str,
    board: &str,
    signal: u8,
    at: PrimitiveDateTime,
    telemetry: &HeartbeatTelemetry,
) -> Result<Vec<Snapshot>, sqlx::Error> {
    let mut guard = QueryBuilder::new("SELECT id FROM device_port WHERE device_id = ");
    guard.push_bind(board).push(" AND port_no IN (");
    bind_ports(&mut guard, &telemetry.meters);
    guard.push(") AND deleted_at IS NULL ORDER BY port_no FOR UPDATE");
    guard
        .build_query_scalar::<u64>()
        .fetch_all(&mut **tx)
        .await?;

    let mut ownership = QueryBuilder::new(
        "SELECT c.charge_order_id, c.order_no, p.port_no FROM device_port AS p \
         JOIN charge_command AS c ON c.order_no = p.current_order_id AND c.device_id = p.device_id \
            AND c.port_no = p.port_no AND c.port_id = p.id WHERE p.device_id = ",
    );
    ownership.push_bind(board).push(" AND p.port_no IN (");
    bind_ports(&mut ownership, &telemetry.meters);
    ownership.push(") AND p.deleted_at IS NULL AND p.status = 'charging' AND c.status = 'acked' AND c.ack_at <= ")
        .push_bind(at);
    let sessions = ownership
        .build_query_as::<(u64, String, u8)>()
        .fetch_all(&mut **tx)
        .await?;
    if sessions.is_empty() {
        return Ok(Vec::new());
    }

    let mut samples = QueryBuilder::<MySql>::new(
        "INSERT INTO charge_process (event_key, charge_order_id, order_no, device_id, port_no, ts, \
         power_deciwatts, charged_seconds, remaining_seconds, charged_mwh, remaining_mwh, \
         signal_strength, port_status, voltage_v, temperature_c, device_status) ",
    );
    let mut latest = Vec::with_capacity(sessions.len());
    samples.push_values(sessions, |mut row, (order_id, order_no, port)| {
        let meter = telemetry
            .meters
            .iter()
            .find(|meter| meter.port == port)
            .expect("占用查询只读取实际携带计量的端口");
        let power_deciwatts = u32::from(meter.power_deciwatts);
        let charged_mwh = u32::from(meter.charged_wh) * 1000;
        row.push_bind(key)
            .push_bind(order_id)
            .push_bind(&order_no)
            .push_bind(board)
            .push_bind(port)
            .push_bind(at)
            .push_bind(power_deciwatts)
            .push_bind(meter.charged_seconds)
            .push_bind(meter.remaining_seconds)
            .push_bind(charged_mwh)
            .push_bind(u32::from(meter.remaining_wh) * 1000)
            .push_bind(signal)
            .push_bind(telemetry.port_states[usize::from(port - 1)])
            .push_bind(telemetry.device.voltage_v)
            .push_bind(telemetry.device.temperature_c)
            .push_bind(telemetry.device.status);
        latest.push(Snapshot {
            board: board.to_owned(),
            port,
            order_id,
            order_no,
            at: at.assume_utc(),
            power_deciwatts,
            charged_mwh,
            voltage_v: telemetry.device.voltage_v,
            temperature_c: telemetry.device.temperature_c,
        });
    });
    samples.push(" ON DUPLICATE KEY UPDATE event_key = event_key");
    samples.build().execute(&mut **tx).await?;
    Ok(latest)
}

/// 用绑定参数展开本帧真正携带计量的端口号。
fn bind_ports(builder: &mut QueryBuilder<MySql>, meters: &[PortMeter]) {
    let mut values = builder.separated(", ");
    for meter in meters {
        values.push_bind(meter.port);
    }
}

#[cfg(test)]
mod tests {
    use std::{env, path::Path};

    use anyhow::{Context, Result, ensure};
    use backend_infra::mysql::{self, Isolation, PoolLimits};
    use protocol_dc589::DeviceTelemetry;
    use sqlx::Row;
    use time::OffsetDateTime;

    use super::*;

    #[tokio::test]
    #[ignore = "需要 TEST_MYSQL_URL 和 TEST_MYSQL_CA 指向已迁移的 Gateway 测试库"]
    async fn process_samples_require_an_acked_exact_port_before_receipt() -> Result<()> {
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
            .map_err(|error| anyhow::anyhow!("生成测试标识失败：{error}"))?;
        let serial = u64::from_le_bytes(nonce) % 10_u64.pow(15) * 10;
        let board = format!("{serial:016}");
        let at = super::super::mysql_time(OffsetDateTime::now_utc());
        let key = format!("{serial:064x}");
        let mut tx = pool.begin().await?;
        for port in 1_u8..=6 {
            let order_no = format!("{board}{port}");
            let owner = if port == 4 {
                "changed-order"
            } else {
                &order_no
            };
            let port_id = sqlx::query("INSERT INTO device_port (device_id, port_no, port_code, current_order_id, status) VALUES (?, ?, ?, ?, 'charging')")
                .bind(&board).bind(port).bind(format!("RUST-PROCESS-{board}-{port}")).bind(owner)
                .execute(&mut *tx).await?.last_insert_id();
            let (status, ack_at) = match port {
                2 => ("sent", None),
                3 => ("acked", Some(at + time::Duration::seconds(1))),
                _ => ("acked", Some(at - time::Duration::seconds(1))),
            };
            let linked_port_id = if port == 5 { port_id + 1 } else { port_id };
            let order_id = serial + u64::from(port);
            sqlx::query("INSERT INTO charge_command (command_id, stop_command_id, charge_order_id, payment_order_id, order_no, user_id, device_id, port_no, port_code, port_id, status, ack_at) VALUES (?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?)")
                .bind(format!("rust-{board}-{port}-start")).bind(format!("rust-{board}-{port}-stop"))
                .bind(order_id).bind(order_id).bind(&order_no).bind(&board).bind(port)
                .bind(format!("RUST-PROCESS-{board}-{port}")).bind(linked_port_id).bind(status).bind(ack_at)
                .execute(&mut *tx).await?;
        }
        // 端口 6 的命令有效，但本帧没有计量，不得为它创建零功率采样。
        let telemetry = HeartbeatTelemetry {
            device: DeviceTelemetry {
                status: 3,
                voltage_v: 219,
                temperature_c: -1,
            },
            port_states: vec![1; 6],
            charging_port_count: 6,
            meters: (1..=5)
                .map(|port| PortMeter {
                    port,
                    remaining_seconds: 53,
                    charged_seconds: 647,
                    remaining_wh: 13,
                    charged_wh: 27,
                    power_deciwatts: 1488,
                })
                .collect(),
        };
        for _ in 0..2 {
            insert(&mut tx, &key, &board, 0, at, &telemetry).await?;
        }
        let samples = sqlx::query("SELECT * FROM charge_process WHERE device_id = ?")
            .bind(&board)
            .fetch_all(&mut *tx)
            .await?;
        ensure!(
            samples.len() == 1,
            "未确认的、晚到的、归属变化的或缺少计量的端口均不得插入采样"
        );
        let sample = &samples[0];
        assert_eq!(sample.get::<u64, _>("charge_order_id"), serial + 1);
        assert_eq!(sample.get::<String, _>("order_no"), format!("{board}1"));
        assert_eq!(sample.get::<u8, _>("port_no"), 1);
        assert_eq!(sample.get::<PrimitiveDateTime, _>("ts"), at);
        assert_eq!(sample.get::<u32, _>("power_deciwatts"), 1488);
        assert_eq!(sample.get::<u32, _>("charged_seconds"), 647);
        assert_eq!(sample.get::<u32, _>("remaining_seconds"), 53);
        assert_eq!(sample.get::<u32, _>("charged_mwh"), 27000);
        assert_eq!(sample.get::<u32, _>("remaining_mwh"), 13000);
        assert_eq!(sample.get::<u8, _>("signal_strength"), 0);
        assert_eq!(sample.get::<Option<i16>, _>("temperature_c"), Some(-1));
        assert_eq!(sample.get::<Option<u16>, _>("voltage_v"), Some(219));
        tx.rollback().await?;
        Ok(())
    }
}
