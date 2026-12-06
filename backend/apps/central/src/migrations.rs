//! 执行仓库中现有 Goose SQL 的 Up 段，保留旧版可读的版本账本。

use std::{collections::BTreeMap, env, path::Path, time::Duration};

use anyhow::{Context, Result, ensure};
use backend_infra::mysql::{self, Isolation, PoolLimits};
use clap::ValueEnum;
use sqlx::{AssertSqlSafe, Connection, MySqlConnection};
use tokio::time::timeout;

const CENTRAL_INIT: &str = include_str!("../../../migrations/central_db/0001_init.sql");
const GATEWAY_INIT: &str = include_str!("../../../migrations/gateway_db/0001_init.sql");
const WORKER_INIT: &str = include_str!("../../../migrations/worker_db/0001_init.sql");
const INVOICE_INDEX: &str =
    include_str!("../../../migrations/central_db/0002_invoice_active_unique.sql");
const COUPON_CHECKOUT: &str =
    include_str!("../../../migrations/central_db/0005_coupon_checkout.sql");
const USER_LIVE_PHONE: &str =
    include_str!("../../../migrations/central_db/0004_live_unique_keys.sql");
const DEVICE_PORT_LIVE_KEY: &str =
    include_str!("../../../migrations/gateway_db/0002_live_unique_keys.sql");
const COUPON_GRANT_RULE: &str =
    include_str!("../../../migrations/central_db/0003_coupon_grant_activity_rule.sql");

#[derive(Clone, Copy, ValueEnum)]
pub enum Selection {
    All,
    #[value(name = "gateway_db")]
    Gateway,
    #[value(name = "central_db")]
    Central,
    #[value(name = "worker_db")]
    Worker,
    Unified,
}

struct Target {
    schema: &'static str,
    variable: &'static str,
    steps: &'static [Step],
}

#[derive(Clone, Copy)]
enum Step {
    Init(&'static str),
    UnifiedGateway,
    InvoiceIndex,
    CouponGrantRule,
    UserLivePhone,
    DevicePortLive,
    CouponCheckout,
}

impl Selection {
    fn targets(self) -> &'static [Target] {
        const GATEWAY: Target = Target {
            schema: "gateway_db",
            variable: "DATABASE_URL_GATEWAY",
            steps: &[Step::Init(GATEWAY_INIT), Step::DevicePortLive],
        };
        const CENTRAL: Target = Target {
            schema: "central_db",
            variable: "DATABASE_URL_CENTRAL",
            steps: &[
                Step::Init(CENTRAL_INIT),
                Step::InvoiceIndex,
                Step::CouponGrantRule,
                Step::UserLivePhone,
                Step::CouponCheckout,
            ],
        };
        const WORKER: Target = Target {
            schema: "worker_db",
            variable: "DATABASE_URL_WORKER",
            steps: &[Step::Init(WORKER_INIT)],
        };
        const UNIFIED: Target = Target {
            schema: "wattharbor",
            variable: "DATABASE_URL",
            steps: &[
                Step::Init(CENTRAL_INIT),
                Step::UnifiedGateway,
                Step::Init(WORKER_INIT),
                Step::InvoiceIndex,
                Step::CouponGrantRule,
                Step::UserLivePhone,
                Step::DevicePortLive,
                Step::CouponCheckout,
            ],
        };
        match self {
            Self::All => &[GATEWAY, CENTRAL, WORKER],
            Self::Gateway => &[GATEWAY],
            Self::Central => &[CENTRAL],
            Self::Worker => &[WORKER],
            Self::Unified => &[UNIFIED],
        }
    }
}

impl Step {
    /// 以源文件的 Up 段为准。单库中只有 Gateway 的 Outbox 重命名。
    fn sql(self) -> Result<String> {
        let source = match self {
            Self::Init(source) => source,
            Self::UnifiedGateway => GATEWAY_INIT,
            Self::InvoiceIndex => INVOICE_INDEX,
            Self::CouponGrantRule => COUPON_GRANT_RULE,
            Self::UserLivePhone => USER_LIVE_PHONE,
            Self::DevicePortLive => DEVICE_PORT_LIVE_KEY,
            Self::CouponCheckout => COUPON_CHECKOUT,
        };
        let (_, body) = source
            .split_once("-- +goose Up\n")
            .context("迁移 SQL 缺少 Up 段")?;
        let (up, _) = body
            .split_once("-- +goose Down\n")
            .context("迁移 SQL 缺少 Down 边界")?;
        ensure!(
            !up.trim().is_empty() && !up.contains("-- +goose"),
            "迁移 Up 段使用了未支持的 Goose 指令"
        );
        if matches!(self, Self::UnifiedGateway) {
            ensure!(
                up.matches("CREATE TABLE `event_outbox`").count() == 1,
                "Gateway Outbox 迁移定义发生变化"
            );
            return Ok(up.replace("`event_outbox`", "`gateway_event_outbox`"));
        }
        Ok(up.to_owned())
    }
}

/// 使用迁移专用账号逐库执行，每库共享旧入口的并发锁。
pub async fn run(selection: Selection, ca: &Path) -> Result<()> {
    let inputs = selection
        .targets()
        .iter()
        .map(|target| {
            let url = env::var(target.variable)
                .ok()
                .filter(|url| !url.is_empty())
                .with_context(|| format!("缺少 {}", target.variable))?;
            Ok((target, url))
        })
        .collect::<Result<Vec<_>>>()?;
    for (target, url) in inputs {
        timeout(Duration::from_secs(600), migrate(target, &url, ca))
            .await
            .with_context(|| format!("{} 迁移超时", target.schema))?
            .with_context(|| format!("{} 迁移失败", target.schema))?;
        println!("{} 迁移已完成", target.schema);
    }
    Ok(())
}

async fn migrate(target: &Target, url: &str, ca: &Path) -> Result<()> {
    let pool = mysql::connect(
        url,
        ca,
        PoolLimits {
            max_connections: 1,
            ..PoolLimits::default()
        },
        Isolation::RepeatableRead,
    )
    .await?;
    let mut connection = pool.acquire().await?;
    // 命名锁绑定物理连接，取消或出错时该连接不归还池。
    connection.close_on_drop();
    let selected: Option<String> = sqlx::query_scalar("SELECT DATABASE()")
        .fetch_one(&mut *connection)
        .await?;
    ensure!(
        selected.as_deref() == Some(target.schema),
        "数据库 URL 指向 {selected:?}，预期 {}",
        target.schema
    );
    let acquired: Option<i64> =
        sqlx::query_scalar("SELECT GET_LOCK(CONCAT('wattharbor:migrate:', DATABASE()), 5)")
            .fetch_one(&mut *connection)
            .await?;
    ensure!(acquired == Some(1), "无法取得数据库迁移锁");
    let result = migrate_locked(&mut connection, target).await;
    // 关闭物理连接释放锁，包含无法执行 RELEASE_LOCK 的连接异常。
    let closed = connection.close().await;
    result?;
    closed.context("关闭迁移连接")
}

async fn migrate_locked(connection: &mut MySqlConnection, target: &Target) -> Result<()> {
    let plans = target
        .steps
        .iter()
        .map(|step| step.sql())
        .collect::<Result<Vec<_>>>()?;
    let tables: Vec<String> = sqlx::query_scalar(
        "SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE()",
    )
    .fetch_all(&mut *connection)
    .await?;
    let ledger_exists = tables.iter().any(|name| name == "goose_db_version");
    ensure!(
        ledger_exists || tables.is_empty(),
        "目标库有业务表但缺少 Goose 迁移记录"
    );
    let history: Vec<(i64, bool)> = if ledger_exists {
        sqlx::query_as("SELECT version_id, is_applied FROM goose_db_version ORDER BY id DESC")
            .fetch_all(&mut *connection)
            .await?
    } else {
        Vec::new()
    };
    let current = if history.is_empty() {
        ensure!(
            tables.iter().all(|name| name == "goose_db_version"),
            "目标库有业务表但 Goose 账本为空"
        );
        0
    } else {
        current_version(&history, plans.len())?
    };
    verify_schema(connection, target, &tables, &plans, current).await?;

    if !ledger_exists {
        // 字段和默认值与 Go Goose MySQL 方言相同。
        sqlx::query("CREATE TABLE goose_db_version (id bigint(20) unsigned NOT NULL AUTO_INCREMENT, version_id bigint NOT NULL, is_applied boolean NOT NULL, tstamp datetime NULL DEFAULT CURRENT_TIMESTAMP, PRIMARY KEY(id))")
            .execute(&mut *connection).await?;
    }
    if history.is_empty() {
        sqlx::query("INSERT INTO goose_db_version (version_id, is_applied) VALUES (0, TRUE)")
            .execute(&mut *connection)
            .await?;
    }
    for (index, sql) in plans.into_iter().enumerate().skip(current) {
        let version = i64::try_from(index + 1)?;
        apply(connection, version, sql)
            .await
            .with_context(|| format!("执行 Goose 版本 {version}，失败时需先核对实际结构"))?;
    }
    Ok(())
}

/// 按 ID 倒序读取每个版本最后一次状态，保留 Goose 回滚记录的语义。
fn current_version(history: &[(i64, bool)], steps: usize) -> Result<usize> {
    let mut versions = BTreeMap::new();
    for &(version, applied) in history {
        ensure!(
            version >= 0,
            "Goose 版本 {} 上次执行未完成，须核对实际结构和备份",
            version.unsigned_abs()
        );
        let version = usize::try_from(version)?;
        ensure!(version <= steps, "未知 Goose 版本 {version}");
        versions.entry(version).or_insert(applied);
    }
    ensure!(versions.get(&0) == Some(&true), "Goose 账本缺少版本 0");
    let current = versions
        .iter()
        .rfind(|(_, applied)| **applied)
        .map_or(0, |(version, _)| *version);
    ensure!(
        (1..=current).all(|version| versions.get(&version) == Some(&true)),
        "Goose 版本历史不完整"
    );
    Ok(current)
}

/// 拦截已改变结构、却还没有版本记录的旧迁移，防止对部分 DDL 结果继续写入。
async fn verify_schema(
    connection: &mut MySqlConnection,
    target: &Target,
    tables: &[String],
    plans: &[String],
    current: usize,
) -> Result<()> {
    for (index, (step, sql)) in target.steps.iter().zip(plans).enumerate() {
        let applied = index < current;
        if matches!(step, Step::InvoiceIndex) {
            let fields: Vec<(Option<String>, i64)> = sqlx::query_as(
                "SELECT column_name, CAST(non_unique AS SIGNED) FROM information_schema.statistics \
                 WHERE table_schema = DATABASE() AND table_name = 'invoice_request' \
                 AND index_name = 'uk_invoice_active' ORDER BY seq_in_index",
            )
            .fetch_all(&mut *connection)
            .await?;
            let compatible = matches!(fields.as_slice(), [(Some(kind), 0), (Some(id), 0)]
                if kind == "biz_type" && id == "biz_id");
            ensure!(
                if applied {
                    compatible
                } else {
                    fields.is_empty()
                },
                "发票唯一索引与 Goose 版本记录不一致"
            );
        } else if matches!(step, Step::CouponGrantRule) {
            let column: i64 = sqlx::query_scalar(
                "SELECT COUNT(*) FROM information_schema.columns \
                 WHERE table_schema = DATABASE() AND table_name = 'coupon_grant' \
                 AND column_name = 'activity_rule_id'",
            )
            .fetch_one(&mut *connection)
            .await?;
            let index: i64 = sqlx::query_scalar(
                "SELECT COUNT(*) FROM information_schema.statistics \
                 WHERE table_schema = DATABASE() AND table_name = 'coupon_grant' \
                 AND index_name = 'idx_coupon_grant_activity_rule'",
            )
            .fetch_one(&mut *connection)
            .await?;
            let present = column == 1 && index >= 1;
            ensure!(present == applied, "活动发券规则列与 Goose 版本记录不一致");
        } else if matches!(step, Step::UserLivePhone) {
            verify_user_live_phone(connection, applied).await?;
        } else if matches!(step, Step::DevicePortLive) {
            verify_device_port_live_key(connection, applied).await?;
        } else if matches!(step, Step::CouponCheckout) {
            let reserved = column_present(connection, "coupon_grant", "reserved_intent_id").await?;
            let active = index_columns(
                connection,
                "charge_payment_intent",
                "uk_active_coupon_grant",
            )
            .await?;
            let redemption =
                index_columns(connection, "coupon_redemption", "uk_coupon_redemption_biz").await?;
            let enum_type: Option<String> = sqlx::query_scalar(
                "SELECT column_type FROM information_schema.columns \
                 WHERE table_schema = DATABASE() AND table_name = 'coupon_grant' AND column_name = 'status'",
            )
            .fetch_optional(&mut *connection)
            .await?;
            let present = reserved
                && !active.is_empty()
                && !redemption.is_empty()
                && enum_type
                    .as_deref()
                    .is_some_and(|kind| kind.contains("reserved"));
            let absent = !reserved
                && active.is_empty()
                && redemption.is_empty()
                && enum_type
                    .as_deref()
                    .is_none_or(|kind| !kind.contains("reserved"));
            ensure!(
                if applied { present } else { absent },
                "优惠券下单预占与 Goose 版本记录不一致"
            );
        } else {
            for name in sql.lines().filter_map(|line| {
                line.trim_start()
                    .strip_prefix("CREATE TABLE `")
                    .and_then(|rest| rest.split_once('`').map(|(table, _)| table))
            }) {
                let exists = tables.iter().any(|table| table == name);
                ensure!(exists == applied, "表 {name} 与 Goose 版本记录不一致");
            }
        }
    }
    Ok(())
}

/// verify_user_live_phone 核对未删除手机号约束是否与 Goose 版本一致。
/// applied 为真时必须已有 live_phone、唯一键 uk_live_phone 和查找索引 idx_phone，且旧的 uk_phone 已删除。
/// 为假时这些新增列和索引必须尚未出现，避免对执行到一半的 DDL 继续重放。
async fn verify_user_live_phone(connection: &mut MySqlConnection, applied: bool) -> Result<()> {
    ensure!(
        column_present(connection, "user", "live_phone").await? == applied,
        "user.live_phone 与 Goose 版本记录不一致"
    );
    let live = index_columns(connection, "user", "uk_live_phone").await?;
    let lookup = index_columns(connection, "user", "idx_phone").await?;
    let legacy = index_columns(connection, "user", "uk_phone").await?;
    let live_ok = matches!(live.as_slice(), [(Some(column), 0)] if column == "live_phone");
    let lookup_ok = matches!(lookup.as_slice(), [(Some(column), 1)] if column == "phone");
    ensure!(
        if applied {
            live_ok && lookup_ok && legacy.is_empty()
        } else {
            live.is_empty() && lookup.is_empty()
        },
        "用户手机号有效唯一键与 Goose 版本记录不一致"
    );
    Ok(())
}

/// verify_device_port_live_key 核对未删除设备端口约束是否与 Goose 版本一致。
/// applied 为真时 device_port 必须有 live_device_id、live_port_no 及唯一键 uk_live_device_port，且旧的 uk_device_port 已删除。
/// 为假时这些新增列和索引必须尚未出现。检查限定 device_port，不涉及其他表上的同名索引。
async fn verify_device_port_live_key(
    connection: &mut MySqlConnection,
    applied: bool,
) -> Result<()> {
    ensure!(
        column_present(connection, "device_port", "live_device_id").await? == applied
            && column_present(connection, "device_port", "live_port_no").await? == applied,
        "device_port 有效端口列与 Goose 版本记录不一致"
    );
    let live = index_columns(connection, "device_port", "uk_live_device_port").await?;
    let legacy = index_columns(connection, "device_port", "uk_device_port").await?;
    let live_ok = matches!(
        live.as_slice(),
        [(Some(device), 0), (Some(port), 0)] if device == "live_device_id" && port == "live_port_no"
    );
    ensure!(
        if applied {
            live_ok && legacy.is_empty()
        } else {
            live.is_empty()
        },
        "设备端口有效唯一键与 Goose 版本记录不一致"
    );
    Ok(())
}

/// column_present 判断当前库是否恰有一列使用该表名和列名。
async fn column_present(
    connection: &mut MySqlConnection,
    table: &str,
    column: &str,
) -> Result<bool> {
    let count: i64 = sqlx::query_scalar(
        "SELECT CAST(COUNT(*) AS SIGNED) FROM information_schema.columns \
         WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?",
    )
    .bind(table)
    .bind(column)
    .fetch_one(&mut *connection)
    .await?;
    Ok(count == 1)
}

/// index_columns 按顺序返回索引列名和 non_unique。索引不存在时为空。
async fn index_columns(
    connection: &mut MySqlConnection,
    table: &str,
    index: &str,
) -> Result<Vec<(Option<String>, i64)>> {
    Ok(sqlx::query_as(
        "SELECT column_name, CAST(non_unique AS SIGNED) FROM information_schema.statistics \
         WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ? ORDER BY seq_in_index",
    )
    .bind(table)
    .bind(index)
    .fetch_all(&mut *connection)
    .await?)
}

/// DDL 可能隐式提交。先记录负版本，全部执行成功后以同一事务替换为正式版本。
/// 负版本会让旧版迁移入口也停止，避免 MySQL 中断后未知状态的自动重放。
async fn apply(connection: &mut MySqlConnection, version: i64, sql: String) -> Result<()> {
    let guard =
        sqlx::query("INSERT INTO goose_db_version (version_id, is_applied) VALUES (?, TRUE)")
            .bind(-version)
            .execute(&mut *connection)
            .await?
            .last_insert_id();
    // SQL 来自编译时嵌入的签入文件及固定的单库表名映射。
    sqlx::raw_sql(AssertSqlSafe(sql))
        .execute(&mut *connection)
        .await?;
    let mut transaction = connection.begin().await?;
    let updated = sqlx::query("UPDATE goose_db_version SET version_id = ?, tstamp = CURRENT_TIMESTAMP WHERE id = ? AND version_id = ?")
        .bind(version).bind(guard).bind(-version).execute(&mut *transaction).await?;
    ensure!(updated.rows_affected() == 1, "迁移执行标记已变化");
    transaction.commit().await?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn goose_history_requires_known_contiguous_applied_versions() {
        let latest_rolled_back = [(2, false), (2, true), (1, true), (0, true)];
        assert_eq!(current_version(&latest_rolled_back, 2).unwrap(), 1);
        assert!(current_version(&[(-2, true), (1, true), (0, true)], 2).is_err());
        assert!(current_version(&[(3, true), (1, true), (0, true)], 2).is_err());
        assert!(current_version(&[(2, true), (0, true)], 2).is_err());
    }

    #[test]
    fn unified_plan_keeps_go_order_and_only_renames_gateway_outbox() -> Result<()> {
        let [target] = Selection::Unified.targets() else {
            panic!("单库模式只能使用一个目标库");
        };
        let plans = target
            .steps
            .iter()
            .map(|step| step.sql())
            .collect::<Result<Vec<_>>>()?;
        assert!(plans[0].contains("CREATE TABLE `event_outbox`"));
        assert!(plans[1].contains("CREATE TABLE `gateway_event_outbox`"));
        assert!(!plans[1].contains("`event_outbox`"));
        assert!(plans[2].contains("CREATE TABLE `scheduled_task`"));
        assert!(plans[3].contains("ADD UNIQUE KEY `uk_invoice_active`"));
        assert!(plans[4].contains("activity_rule_id"));
        assert!(plans[5].contains("uk_live_phone"));
        assert!(plans[6].contains("uk_live_device_port"));
        assert!(plans[7].contains("uk_active_coupon_grant"));
        let central = Selection::Central.targets()[0]
            .steps
            .iter()
            .map(|step| step.sql())
            .collect::<Result<Vec<_>>>()?;
        assert!(central[2].contains("activity_rule_id"));
        assert_eq!(central[2], plans[4]);
        assert!(central[4].contains("uk_active_coupon_grant"));
        assert_eq!(central[4], plans[7]);
        assert!(plans.iter().all(|plan| !plan.contains("+goose Down")));
        Ok(())
    }
}
