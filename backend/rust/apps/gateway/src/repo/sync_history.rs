//! 同步退避使用源记录先于退避记录的锁序。

use sqlx::{MySql, MySqlPool, Transaction};
use time::{Duration, OffsetDateTime, PrimitiveDateTime};

/// 启动结果尚未被 Central 确认。
pub async fn pending_start(
    tx: &mut Transaction<'_, MySql>,
    key: &str,
) -> Result<bool, sqlx::Error> {
    let reported = sqlx::query_scalar::<_, bool>(
        "SELECT result_reported FROM charge_command WHERE command_id = ? LIMIT 1 FOR UPDATE",
    )
    .bind(key)
    .fetch_optional(&mut **tx)
    .await?;
    Ok(reported == Some(false))
}

/// 结束事件尚未被 Central 确认。
pub async fn pending_end(tx: &mut Transaction<'_, MySql>, id: u64) -> Result<bool, sqlx::Error> {
    let processed = sqlx::query_scalar::<_, Option<PrimitiveDateTime>>(
        "SELECT processed_at FROM device_event WHERE id = ? LIMIT 1 FOR UPDATE",
    )
    .bind(id)
    .fetch_optional(&mut **tx)
    .await?;
    Ok(matches!(processed, Some(None)))
}

/// 清理已完成或缺少源记录的旧退避，每轮最多 500 条。
pub async fn purge(pool: &MySqlPool) -> anyhow::Result<()> {
    let cutoff = super::mysql_time(OffsetDateTime::now_utc() - Duration::days(30));
    let candidates: Vec<(String, String)> = sqlx::query_as(
        "SELECT CAST(r.kind AS CHAR), r.delivery_key FROM sync_delivery_retry r WHERE r.updated_at < ? \
         AND ((r.kind = 'start' AND NOT EXISTS (SELECT 1 FROM charge_command c \
             WHERE c.command_id = CONVERT(r.delivery_key USING utf8mb4) COLLATE utf8mb4_bin AND NOT c.result_reported)) \
         OR (r.kind = 'end' AND NOT EXISTS (SELECT 1 FROM device_event e \
             WHERE e.id = CAST(r.delivery_key AS UNSIGNED) AND e.processed_at IS NULL))) \
         ORDER BY r.updated_at, r.kind, r.delivery_key LIMIT 500",
    )
    .bind(cutoff)
    .fetch_all(pool)
    .await?;
    for (kind, key) in candidates {
        let mut tx = pool.begin().await?;
        let pending = if kind == "start" {
            pending_start(&mut tx, &key).await?
        } else {
            let id: u64 = key.parse()?;
            anyhow::ensure!(id != 0 && id.to_string() == key, "结束事件投递编号无效");
            pending_end(&mut tx, id).await?
        };
        if !pending {
            // 等待源记录时，重试任务可能已经刷新了该记录的时间。
            sqlx::query("DELETE FROM sync_delivery_retry WHERE kind = ? AND delivery_key = ? AND updated_at < ?")
                .bind(kind).bind(key).bind(cutoff).execute(&mut *tx).await?;
        }
        tx.commit().await?;
    }
    Ok(())
}
