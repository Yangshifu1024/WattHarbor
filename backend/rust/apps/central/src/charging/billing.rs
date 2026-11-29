//! 按持久任务计算费用，冻结计费输入和待入账结果。

mod bill;
mod delivery;
pub(crate) mod management;
mod source;

use std::{sync::Arc, time::Duration};

use anyhow::{Context, Result};
use axum::{Extension, extract::State, http::StatusCode, response::Response};
use backend_infra::diagnostics::Scanners;
use backend_infra::http::{RequestId, respond};
use backend_infra::mysql::begin_read_committed;
use serde::Serialize;
use serde_json::json;
use sqlx::{MySql, MySqlPool, Transaction, types::Json};
use time::{Date, Month, OffsetDateTime, PrimitiveDateTime, Time};
use tokio::time::{MissedTickBehavior, interval};
use tokio_util::sync::CancellationToken;
use uuid::Uuid;

use self::source::Source;
use super::pricing::{self, Fee};

const METER_REVIEW: &str = "实际计量或计费快照需核实";
const RETRY: &str = "计费依赖暂不可用，等待重试";

#[derive(Debug, thiserror::Error)]
pub(crate) enum Error {
    #[error("计费来源或已保存的计算凭证冲突")]
    Conflict,
    #[error("首次核实人的账号或权限已失效")]
    Signer,
    #[error("在线卡操作仍在确认")]
    PendingCard,
    #[error(transparent)]
    Pricing(#[from] pricing::Error),
    #[error("读取或写入计费数据失败")]
    Storage(#[from] sqlx::Error),
    #[error("计费数据格式不兼容")]
    Json(#[from] serde_json::Error),
    #[error("结算余额退款失败")]
    Wallet(#[from] crate::wallet::Error),
    #[error("结算活动发券失败")]
    Marketing(#[from] crate::marketing::Error),
}

#[derive(Serialize)]
struct ResultPayload<'a> {
    calculation_no: &'a str,
    source: &'a Source,
    #[serde(flatten)]
    fee: &'a Fee,
}

/// 费用计算独立调度，Gateway 暂不可用时仍处理已经提交的计费任务。
pub(crate) async fn run(
    pool: MySqlPool,
    scanners: Arc<Scanners>,
    stop: CancellationToken,
) -> Result<()> {
    let mut timer = interval(Duration::from_secs(1));
    timer.set_missed_tick_behavior(MissedTickBehavior::Skip);
    loop {
        tokio::select! {
            biased;
            _ = stop.cancelled() => return Ok(()),
            _ = timer.tick() => {}
        }
        tokio::select! {
            biased;
            _ = stop.cancelled() => return Ok(()),
            result = scanners.run("billing dispatch", async { run_batch(&pool).await.1 }) => {
                if let Err(error) = result {
                    tracing::warn!(%error, "计费任务扫描未完成");
                }
            }
        }
    }
}

/// 过渡期保留原内部调度入口，与进程任务使用同一加锁及重放逻辑。
pub(super) async fn dispatch(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
) -> Response {
    let (completed, result) = run_batch(&pool).await;
    let data = json!({"completed":completed});
    match result {
        Ok(()) => respond(&id, StatusCode::OK, 0, "ok", data),
        Err(error) => {
            tracing::warn!(%error, "计费任务扫描未完成");
            respond(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "计费任务稍后重试",
                data,
            )
        }
    }
}

async fn run_batch(pool: &MySqlPool) -> (usize, Result<()>) {
    let (saved, first) = delivery::run(pool).await;
    let calculation = prepare(pool).await;
    let (created, last) = delivery::run(pool).await;
    let bills = bill::recover(pool).await;
    (saved + created, first.and(calculation).and(last).and(bills))
}

/// 每批至多计算 50 笔。已冻结的结果由入账扫描继续消费。
async fn prepare(pool: &MySqlPool) -> Result<()> {
    let jobs: Vec<(u64, u64)> = sqlx::query_as(
        "SELECT j.charge_order_id, j.generation FROM charge_billing_job j \
         LEFT JOIN fee_delivery d ON d.charge_order_id = j.charge_order_id \
         WHERE j.status = 'pending' AND j.next_attempt_at <= UTC_TIMESTAMP(3) AND d.charge_order_id IS NULL \
         ORDER BY j.next_attempt_at, j.charge_order_id LIMIT 50",
    ).fetch_all(pool).await.context("读取待计算的充电计费任务")?;
    let mut first = None;
    for (id, generation) in jobs {
        if let Err(error) = prepare_one(pool, id, generation).await {
            tracing::warn!(charge_order_id = id, %error, "费用计算等待重试");
            let updated = sqlx::query(
                "UPDATE charge_billing_job j LEFT JOIN fee_delivery d ON d.charge_order_id = j.charge_order_id \
                 SET j.generation = j.generation + 1, j.attempts = j.attempts + 1, j.last_error = ?, \
                 j.next_attempt_at = UTC_TIMESTAMP(3) + INTERVAL 1 MINUTE \
                 WHERE j.charge_order_id = ? AND j.status = 'pending' AND j.generation = ? AND d.charge_order_id IS NULL",
            ).bind(RETRY).bind(id).bind(generation).execute(pool).await;
            if let Err(error) = updated {
                first.get_or_insert(error);
            }
        }
    }
    first.map_or(Ok(()), |error| Err(error).context("持久化计费重试"))
}

async fn prepare_one(pool: &MySqlPool, id: u64, generation: u64) -> Result<(), Error> {
    let mut tx = begin_read_committed(pool).await?;
    let job: Option<(String, u64)> = sqlx::query_as(
        "SELECT CAST(status AS CHAR) AS status, generation FROM charge_billing_job WHERE charge_order_id = ? FOR UPDATE",
    ).bind(id).fetch_optional(&mut *tx).await?;
    if !matches!(job, Some((status, actual)) if status == "pending" && actual == generation) {
        return Ok(());
    }
    let has_delivery: bool =
        sqlx::query_scalar("SELECT EXISTS (SELECT 1 FROM fee_delivery WHERE charge_order_id = ?)")
            .bind(id)
            .fetch_one(&mut *tx)
            .await?;
    if has_delivery {
        return Ok(());
    }
    let source = source::read(&mut tx, id).await?;
    let rule = source.rule()?;
    if source.charge_order_id == 0
        || source.user_id == 0
        || source.order_no.is_empty()
        || rule.station_id == 0
    {
        return Err(Error::Conflict);
    }
    match source.fee() {
        Ok(fee) => freeze(&mut tx, &source, &rule, &fee).await?,
        Err(Error::Pricing(pricing::Error::Invalid | pricing::Error::Meter)) => {
            queue_review(&mut tx, &source).await?;
        }
        Err(error) => return Err(error),
    }
    tx.commit().await?;
    Ok(())
}

async fn queue_review(tx: &mut Transaction<'_, MySql>, source: &Source) -> Result<(), Error> {
    sqlx::query(
        "INSERT INTO manual_fee_review (charge_order_id, order_no, reason, energy_wh, created_month, source_json) \
         VALUES (?, ?, ?, ?, DATE_FORMAT(UTC_DATE(), '%Y-%m'), ?) ON DUPLICATE KEY UPDATE id = id",
    ).bind(source.charge_order_id).bind(&source.order_no).bind(METER_REVIEW).bind(source.meter.charged_wh)
        .bind(Json(source)).execute(&mut **tx).await?;
    sqlx::query(
        "UPDATE charge_billing_job SET status = 'manual_review', generation = generation + 1, \
         attempts = attempts + 1, last_error = ?, next_attempt_at = UTC_TIMESTAMP(3) + INTERVAL 1 MINUTE \
         WHERE charge_order_id = ?",
    ).bind(METER_REVIEW).bind(source.charge_order_id).execute(&mut **tx).await?;
    Ok(())
}

/// 用旧表同时保存输入、费用计算和投递载荷。并发 Go 或 Rust 保留同一个计算编号。
async fn freeze(
    tx: &mut Transaction<'_, MySql>,
    source: &Source,
    rule: &pricing::Rule,
    fee: &Fee,
) -> Result<(), Error> {
    let id = source.charge_order_id;
    let source_json = serde_json::to_value(source)?;
    sqlx::query(
        "INSERT INTO fee_receipt (charge_order_id, source_json) VALUES (?, ?) \
         ON DUPLICATE KEY UPDATE charge_order_id = charge_order_id",
    )
    .bind(id)
    .bind(Json(&source_json))
    .execute(&mut **tx)
    .await?;
    let (Json(previous), calculation_id): (Json<serde_json::Value>, Option<u64>) = sqlx::query_as(
        "SELECT source_json, calculation_id FROM fee_receipt WHERE charge_order_id = ? FOR UPDATE",
    )
    .bind(id)
    .fetch_one(&mut **tx)
    .await?;
    if previous != source_json {
        return Err(Error::Conflict);
    }
    if calculation_id.is_some() {
        // 兼容从 Go 切换时，在等待同一凭证锁期间已生成投递的情形。
        let _: u64 = sqlx::query_scalar(
            "SELECT charge_order_id FROM fee_delivery WHERE charge_order_id = ?",
        )
        .bind(id)
        .fetch_one(&mut **tx)
        .await?;
        return Ok(());
    }
    let number = calculation_number(&source.order_no, id);
    let payload = ResultPayload {
        calculation_no: &number,
        source,
        fee,
    };
    let month = source
        .meter
        .ended_at
        .date()
        .replace_day(1)
        .map_err(|_| Error::Conflict)?;
    let energy = source.meter.charged_wh;
    let kwh = format!("{}.{:03}", energy / 1000, energy % 1000);
    let calculated = sqlx::query(
        "INSERT INTO fee_calculation (calculation_no, order_no, charge_order_id, user_id, station_id, pricing_rule_id, \
         pricing_rule_version, charged_kwh, charged_seconds, electric_cents, service_cents, total_cents, breakdown_json, created_month) \
         VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
    ).bind(&number).bind(&source.order_no).bind(id).bind(source.user_id).bind(rule.station_id)
        .bind(rule.rule_id).bind(rule.version).bind(kwh).bind(source.meter.charged_seconds)
        .bind(fee.electric_cents).bind(fee.service_cents).bind(fee.total_cents).bind(Json(&payload)).bind(month)
        .execute(&mut **tx).await?;
    sqlx::query(
        "UPDATE fee_receipt SET calculation_id = ?, calculation_no = ? WHERE charge_order_id = ?",
    )
    .bind(calculated.last_insert_id())
    .bind(&number)
    .bind(id)
    .execute(&mut **tx)
    .await?;
    sqlx::query("INSERT INTO fee_delivery (charge_order_id, payload_json) VALUES (?, ?)")
        .bind(id)
        .bind(Json(&payload))
        .execute(&mut **tx)
        .await?;
    Ok(())
}

pub(crate) fn calculation_number(order: &str, id: u64) -> String {
    if is_charge_number(order) {
        return format!("B{}", &order[1..]);
    }
    format!("FEE{id:020}")
}

fn is_charge_number(order: &str) -> bool {
    if !(18..=64).contains(&order.len()) || !order.starts_with('C') {
        return false;
    }
    let Some(stamp) = order
        .get(1..15)
        .filter(|stamp| stamp.bytes().all(|b| b.is_ascii_digit()))
    else {
        return false;
    };
    let Some((device, port)) = order[15..].split_at_checked(order.len() - 17) else {
        return false;
    };
    if !port.bytes().all(|b| b.is_ascii_digit())
        || port == "00"
        || !device
            .chars()
            .all(|c| c.is_alphabetic() || c.is_numeric() || matches!(c, '_' | '-'))
    {
        return false;
    }
    let field = |from, to| stamp[from..to].parse::<u8>().expect("两位十进制数字");
    let year = stamp[..4].parse().expect("四位十进制数字");
    Month::try_from(field(4, 6))
        .ok()
        .and_then(|month| Date::from_calendar_date(year, month, field(6, 8)).ok())
        .is_some()
        && Time::from_hms(field(8, 10), field(10, 12), field(12, 14)).is_ok()
}

fn event_id_for(kind: &str, identity: &str) -> String {
    Uuid::new_v5(
        &Uuid::NAMESPACE_URL,
        format!("{kind}:{identity}").as_bytes(),
    )
    .to_string()
}

fn utc_now() -> PrimitiveDateTime {
    let utc = OffsetDateTime::now_utc();
    PrimitiveDateTime::new(utc.date(), utc.time())
}

#[cfg(test)]
mod tests {
    use super::calculation_number;

    #[test]
    fn keeps_go_calculation_numbers_for_new_and_legacy_orders() {
        assert_eq!(
            calculation_number("C20240229120100板_1-01", 10),
            "B20240229120100板_1-01"
        );
        for invalid in [
            "C20230229120100板_1-01",
            "C20240229120100板_1-00",
            "CH2026",
            "1234567890",
        ] {
            assert_eq!(
                calculation_number(invalid, 9007199254740995),
                "FEE00009007199254740995"
            );
        }
    }
}
