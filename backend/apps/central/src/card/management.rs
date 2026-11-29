//! 后台绑定及状态调整，与在线卡审计一同写入。

use backend_infra::mysql::begin_read_committed;
use sqlx::MySqlPool;

use super::{Card, audit, read_card, set_status};

#[derive(Debug, thiserror::Error)]
pub(crate) enum Error {
    #[error("当前记录状态不允许此操作，请刷新后重试: 卡已绑定，须先由原用户解绑")]
    Bound,
    #[error("当前记录状态不允许此操作，请刷新后重试")]
    Unbound,
    #[error(transparent)]
    Storage(#[from] sqlx::Error),
}

pub(crate) async fn list(db: &MySqlPool) -> Result<Vec<Card>, sqlx::Error> {
    sqlx::query(
        "SELECT id, card_no, user_id, CAST(status AS CHAR) AS status
         FROM online_card ORDER BY id DESC LIMIT 500",
    )
    .try_map(read_card)
    .fetch_all(db)
    .await
}

pub(crate) async fn bind(
    db: &MySqlPool,
    actor: u64,
    number: &str,
    user: u64,
    reason: &str,
) -> Result<u64, Error> {
    let mut tx = begin_read_committed(db).await?;
    sqlx::query_scalar::<_, u64>(
        "SELECT id FROM user WHERE id = ? AND status = 'active' AND deleted_at IS NULL",
    )
    .bind(user)
    .fetch_one(&mut *tx)
    .await?;

    // 唯一卡号先占行。已有记录也取得排他锁，避免并发重放升级共享锁。
    // 连接池关闭 CLIENT_FOUND_ROWS，原样更新返回 0，新建返回 1。
    let created = sqlx::query(
        "INSERT INTO online_card (card_no, user_id, status) VALUES (?, ?, 'active')
         ON DUPLICATE KEY UPDATE id = id",
    )
    .bind(number)
    .bind(user)
    .execute(&mut *tx)
    .await?
    .rows_affected()
        == 1;
    let (id, owner, status): (u64, u64, String) = sqlx::query_as(
        "SELECT id, user_id, CAST(status AS CHAR) FROM online_card WHERE card_no = ? FOR UPDATE",
    )
    .bind(number)
    .fetch_one(&mut *tx)
    .await?;
    if !created {
        if status != "unbound" {
            if owner == user && status == "active" {
                tx.commit().await?;
                return Ok(id);
            }
            return Err(Error::Bound);
        }
        sqlx::query("UPDATE online_card SET user_id = ?, status = 'active' WHERE id = ?")
            .bind(user)
            .bind(id)
            .execute(&mut *tx)
            .await?;
    }
    audit(&mut tx, id, actor, "bind", reason).await?;
    tx.commit().await?;
    Ok(id)
}

pub(crate) async fn change(
    db: &MySqlPool,
    actor: u64,
    card: u64,
    status: &str,
    reason: &str,
) -> Result<(), Error> {
    let mut tx = begin_read_committed(db).await?;
    let previous: String =
        sqlx::query_scalar("SELECT CAST(status AS CHAR) FROM online_card WHERE id = ? FOR UPDATE")
            .bind(card)
            .fetch_one(&mut *tx)
            .await?;
    if previous == "unbound" && status != "unbound" {
        return Err(Error::Unbound);
    }
    set_status(&mut tx, card, status).await?;
    audit(&mut tx, card, actor, status, reason).await?;
    tx.commit().await?;
    Ok(())
}
