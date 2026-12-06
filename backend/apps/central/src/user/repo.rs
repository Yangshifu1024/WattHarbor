//! 用户、初始钱包和 Snowflake ID 共用 Central 事务。

use serde::Serialize;
use sqlx::{MySql, MySqlPool, Row, Transaction, mysql::MySqlDatabaseError};
use time::{OffsetDateTime, PrimitiveDateTime};

#[derive(Debug, thiserror::Error)]
pub(super) enum Error {
    #[error("账号已冻结")]
    Frozen,
    #[error("登录身份无效")]
    Identity,
    #[error("手机号已绑定其他用户")]
    PhoneTaken,
    #[error("Snowflake 时钟或状态无效")]
    Clock,
    #[error("登录重试次数已用尽")]
    Contended,
    #[error("Central 用户存储失败")]
    Storage(#[from] sqlx::Error),
}

pub(super) struct Account {
    pub id: u64,
    pub is_new: bool,
}

/// 同一 OpenID 同时登录时只允许创建一份用户及钱包，最多重试五次死锁或锁超时。
pub(super) async fn login(
    pool: &MySqlPool,
    openid: &str,
    unionid: Option<&str>,
) -> Result<Account, Error> {
    if openid.is_empty() || openid.len() > 64 || unionid.is_some_and(|value| value.len() > 64) {
        return Err(Error::Identity);
    }
    for attempt in 1..=5 {
        let result = login_once(pool, openid.as_bytes(), unionid.map(str::as_bytes)).await;
        let retryable = matches!(&result, Err(Error::Storage(sqlx::Error::Database(error)))
            if error.try_downcast_ref::<MySqlDatabaseError>()
                .is_some_and(|error| matches!(error.number(), 1205 | 1213)));
        if !retryable {
            return result;
        }
        tokio::time::sleep(std::time::Duration::from_millis(attempt * 20)).await;
    }
    Err(Error::Contended)
}

async fn login_once(
    pool: &MySqlPool,
    openid: &[u8],
    unionid: Option<&[u8]>,
) -> Result<Account, Error> {
    // 身份行先自动提交，与 Go 使用同一把身份行锁，再进入开户事务。
    sqlx::query("INSERT INTO user_login_identity (openid) VALUES (?) ON DUPLICATE KEY UPDATE openid = openid")
        .bind(openid).execute(pool).await?;
    let mut tx = pool.begin().await?;
    sqlx::query_scalar::<_, Vec<u8>>(
        "SELECT openid FROM user_login_identity WHERE openid = ? FOR UPDATE",
    )
    .bind(openid)
    .fetch_one(&mut *tx)
    .await?;
    let current: Option<(u64, String)> = sqlx::query_as(
        "SELECT id, CAST(status AS CHAR) FROM `user` WHERE openid = ? AND deleted_at IS NULL ORDER BY id LIMIT 1 FOR UPDATE",
    ).bind(openid).fetch_optional(&mut *tx).await?;
    let account = if let Some((id, status)) = current {
        if status != "active" {
            return Err(Error::Frozen);
        }
        sqlx::query("UPDATE `user` SET last_login_at = UTC_TIMESTAMP(3) WHERE id = ?")
            .bind(id)
            .execute(&mut *tx)
            .await?;
        Account { id, is_new: false }
    } else {
        let id = crate::snowflake::next(&mut tx)
            .await
            .map_err(|failure| match failure {
                crate::snowflake::Error::Clock => Error::Clock,
                crate::snowflake::Error::Storage(error) => Error::Storage(error),
            })?;
        sqlx::query("INSERT INTO `user` (id, openid, unionid, last_login_at) VALUES (?, ?, ?, UTC_TIMESTAMP(3))")
            .bind(id).bind(openid).bind(unionid).execute(&mut *tx).await?;
        sqlx::query("INSERT INTO wallet_account (user_id, balance_cents, frozen_cents, status) VALUES (?, 0, 0, 'active')")
            .bind(id).execute(&mut *tx).await?;
        Account { id, is_new: true }
    };
    tx.commit().await?;
    Ok(account)
}

/// 未删除且状态启用的账号才允许使用已发行会话。
pub(super) async fn active(pool: &MySqlPool, id: u64) -> Result<bool, sqlx::Error> {
    let status = sqlx::query_scalar::<_, String>(
        "SELECT CAST(status AS CHAR) FROM `user` WHERE id = ? AND deleted_at IS NULL",
    )
    .bind(id)
    .fetch_optional(pool)
    .await?;
    Ok(status.as_deref() == Some("active"))
}

/// 锁住仍启用的用户再更新昵称，与冻结或删除串行。同值更新仍视为成功。
pub(super) async fn set_nickname(pool: &MySqlPool, id: u64, nickname: &str) -> Result<(), Error> {
    let mut tx = pool.begin().await?;
    lock_active(&mut tx, id).await?;
    sqlx::query("UPDATE `user` SET nickname = ? WHERE id = ?")
        .bind(nickname)
        .bind(id)
        .execute(&mut *tx)
        .await?;
    tx.commit().await?;
    Ok(())
}

/// 加锁核对启用状态，避免已冻结或已删除用户的资料变更。
async fn lock_active(tx: &mut Transaction<'_, MySql>, id: u64) -> Result<(), Error> {
    let active: Option<u64> = sqlx::query_scalar(
        "SELECT id FROM `user` WHERE id = ? AND status = 'active' AND deleted_at IS NULL FOR UPDATE",
    ).bind(id).fetch_optional(&mut **tx).await?;
    if active.is_none() {
        return Err(Error::Frozen);
    }
    Ok(())
}

/// 绑定使用未删除用户的手机号唯一键处理并发归属冲突。已软删号码可以再次绑定。解绑写入 NULL。
pub(super) async fn bind_phone(
    pool: &MySqlPool,
    id: u64,
    phone: Option<&str>,
) -> Result<(), Error> {
    let mut tx = pool.begin().await?;
    lock_active(&mut tx, id).await?;
    let changed = sqlx::query("UPDATE `user` SET phone = ? WHERE id = ?")
        .bind(phone)
        .bind(id)
        .execute(&mut *tx)
        .await;
    match changed {
        Err(sqlx::Error::Database(error)) if error.is_unique_violation() => {
            return Err(Error::PhoneTaken);
        }
        result => {
            result?;
        }
    }
    tx.commit().await?;
    Ok(())
}

#[derive(Serialize)]
pub(super) struct Profile {
    user_id: String,
    nickname: String,
    avatar_url: String,
    phone: String,
    phone_bound: bool,
    #[serde(with = "time::serde::rfc3339")]
    registered_at: OffsetDateTime,
    wallet: Wallet,
    coupon_unused_count: i64,
}

#[derive(Serialize)]
struct Wallet {
    status: String,
    available_cents: i64,
    frozen_cents: i64,
}

/// 当前用户、钱包及未使用权益在一次读查询中投影，金额沿用整数分。
pub(super) async fn profile(pool: &MySqlPool, id: u64) -> Result<Profile, sqlx::Error> {
    let row = sqlx::query(
        "SELECT u.nickname, u.avatar_url, u.phone, u.first_seen_at, w.balance_cents, w.frozen_cents, \
         CAST(w.status AS CHAR) AS wallet_status, \
         (SELECT COUNT(*) FROM coupon_grant g WHERE g.user_id = u.id AND g.status IN ('unused', 'reserved') \
           AND g.expired_at > UTC_TIMESTAMP(3) AND g.deleted_at IS NULL) AS coupon_unused_count \
         FROM `user` u JOIN wallet_account w ON w.user_id = u.id AND w.deleted_at IS NULL \
         WHERE u.id = ? AND u.status = 'active' AND u.deleted_at IS NULL LIMIT 1",
    ).bind(id).fetch_one(pool).await?;
    let phone = row
        .try_get::<Option<String>, _>("phone")?
        .unwrap_or_default();
    let balance: i64 = row.try_get("balance_cents")?;
    let frozen_cents: i64 = row.try_get("frozen_cents")?;
    Ok(Profile {
        user_id: id.to_string(),
        nickname: row
            .try_get::<Option<String>, _>("nickname")?
            .unwrap_or_default(),
        avatar_url: row
            .try_get::<Option<String>, _>("avatar_url")?
            .unwrap_or_default(),
        phone_bound: !phone.is_empty(),
        phone,
        registered_at: row
            .try_get::<PrimitiveDateTime, _>("first_seen_at")?
            .assume_utc(),
        wallet: Wallet {
            status: row.try_get("wallet_status")?,
            available_cents: balance - frozen_cents,
            frozen_cents,
        },
        coupon_unused_count: row.try_get("coupon_unused_count")?,
    })
}
