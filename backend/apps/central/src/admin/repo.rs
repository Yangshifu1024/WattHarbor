//! 管理员凭证、认证版本及审计事务。

use std::future::Future;

use serde::Serialize;
use sqlx::{MySql, MySqlConnection, MySqlPool, Row, Transaction, mysql::MySqlRow};
use time::{Duration, OffsetDateTime, PrimitiveDateTime};

use super::{
    Error,
    credentials::{Passwords, totp_step},
    sessions::Identity,
};
use crate::session::ExactId;

pub(super) struct Account {
    pub id: u64,
    pub username: String,
    pub password_hash: String,
    pub auth_version: u64,
    pub status: String,
    locked_until: Option<PrimitiveDateTime>,
    failed_attempts: u32,
    pub mfa_enabled: bool,
    pub mfa_secret: Option<String>,
    mfa_secret_version: u64,
    pub mfa_last_step: Option<i64>,
}

impl Account {
    fn from_row(row: MySqlRow) -> Result<Self, sqlx::Error> {
        Ok(Self {
            id: row.try_get("id")?,
            username: row.try_get("username")?,
            password_hash: row.try_get("password_hash")?,
            auth_version: row.try_get("auth_version")?,
            status: row.try_get("status")?,
            locked_until: row.try_get("locked_until")?,
            failed_attempts: row.try_get("failed_login_count")?,
            mfa_enabled: row.try_get("mfa_enabled")?,
            mfa_secret: row.try_get("mfa_secret")?,
            mfa_secret_version: row.try_get("mfa_secret_version")?,
            mfa_last_step: row.try_get("mfa_last_step")?,
        })
    }

    fn available(&self, now: OffsetDateTime) -> Result<(), Error> {
        match self.status.as_str() {
            "disabled" => Err(Error::Credentials),
            "locked"
                if self
                    .locked_until
                    .is_none_or(|until| until.assume_utc() > now) =>
            {
                Err(Error::Locked)
            }
            _ => Ok(()),
        }
    }

    fn identity(&self) -> Identity {
        Identity {
            uid: ExactId(self.id),
            version: ExactId(self.auth_version),
            username: self.username.clone(),
        }
    }
}

pub(super) struct Login {
    pub identity: Identity,
    pub mfa_required: bool,
}

/// 与旧实例在同一个内置角色上串行，只在没有未删除账号时初始化。
pub(super) async fn bootstrap(
    pool: &MySqlPool,
    username: &str,
    hash: &str,
) -> Result<(), sqlx::Error> {
    let mut tx = pool.begin().await?;
    let role: u64 =
        sqlx::query_scalar("SELECT id FROM role WHERE active_code = 'customer_admin' FOR UPDATE")
            .fetch_one(&mut *tx)
            .await?;
    let existing: i64 =
        sqlx::query_scalar("SELECT COUNT(*) FROM admin_user WHERE deleted_at IS NULL")
            .fetch_one(&mut *tx)
            .await?;
    if existing == 0 {
        let account = sqlx::query(
            "INSERT INTO admin_user (username, password_hash, role_id) VALUES (?, ?, ?)",
        )
        .bind(username)
        .bind(hash)
        .bind(role)
        .execute(&mut *tx)
        .await?
        .last_insert_id();
        audit(&mut tx, account, username, "bootstrap", "").await?;
    }
    tx.commit().await?;
    Ok(())
}

/// 锁定账号后验证密码。失败次数、临时锁和审计同时提交。
pub(super) async fn login(
    pool: &MySqlPool,
    passwords: &Passwords,
    username: &str,
    password: String,
    ip: &str,
) -> Result<Login, Error> {
    let mut tx = pool.begin().await?;
    let account = sqlx::query(
        "SELECT id, username, password_hash, auth_version, CAST(status AS CHAR) AS status, locked_until, failed_login_count, \
         mfa_enabled, mfa_secret, mfa_secret_version, mfa_last_step FROM admin_user \
         WHERE username = ? AND deleted_at IS NULL LIMIT 1 FOR UPDATE",
    ).bind(username).try_map(Account::from_row).fetch_optional(&mut *tx).await?.ok_or(Error::Credentials)?;
    let now = OffsetDateTime::now_utc();
    account.available(now)?;
    if !passwords
        .verify(password, account.password_hash.clone())
        .await?
    {
        let denial = rejected(
            &mut tx,
            &account,
            now,
            ip,
            "login_failed",
            Error::Credentials,
        )
        .await?;
        tx.commit().await?;
        return Err(denial);
    }
    if !account.mfa_enabled {
        accepted(&mut tx, &account, now, ip, "login").await?;
    }
    tx.commit().await?;
    Ok(Login {
        identity: account.identity(),
        mfa_required: account.mfa_enabled,
    })
}

/// 先锁账号并核对挑战版本，再消费正确验证码和挑战。坏码只更新失败状态。
pub(super) async fn complete_mfa(
    pool: &MySqlPool,
    identity: &Identity,
    code: &str,
    ip: &str,
    consume: impl Future<Output = Result<(), Error>>,
) -> Result<Identity, Error> {
    let mut tx = pool.begin().await?;
    let account = lock_account(&mut tx, identity.uid.0).await?;
    let now = OffsetDateTime::now_utc();
    if account.auth_version != identity.version.0 || account.username != identity.username {
        return Err(Error::Challenge);
    }
    account.available(now)?;
    let secret = account
        .mfa_secret
        .as_deref()
        .filter(|secret| account.mfa_enabled && !secret.is_empty())
        .ok_or(Error::Credentials)?;
    let Some(step) = totp_step(secret, code, now) else {
        let denial = rejected(&mut tx, &account, now, ip, "mfa_failed", Error::InvalidTotp).await?;
        tx.commit().await?;
        return Err(denial);
    };
    if account.mfa_last_step.is_some_and(|last| step <= last) {
        return Err(Error::UsedTotp);
    }
    consume.await?;
    let consumed = sqlx::query(
        "UPDATE admin_user SET mfa_last_step = ? WHERE id = ? AND mfa_secret_version = ? \
         AND (mfa_last_step IS NULL OR mfa_last_step < ?)",
    )
    .bind(step)
    .bind(account.id)
    .bind(account.mfa_secret_version)
    .bind(step)
    .execute(&mut *tx)
    .await?;
    if consumed.rows_affected() != 1 {
        return Err(Error::InvalidTotp);
    }
    accepted(&mut tx, &account, now, ip, "login_mfa").await?;
    tx.commit().await?;
    Ok(account.identity())
}

pub(super) async fn lock_account(
    tx: &mut Transaction<'_, MySql>,
    id: u64,
) -> Result<Account, Error> {
    sqlx::query(
        "SELECT id, username, password_hash, auth_version, CAST(status AS CHAR) AS status, locked_until, failed_login_count, \
         mfa_enabled, mfa_secret, mfa_secret_version, mfa_last_step FROM admin_user \
         WHERE id = ? AND deleted_at IS NULL LIMIT 1 FOR UPDATE",
    ).bind(id).try_map(Account::from_row).fetch_optional(&mut **tx).await?.ok_or(Error::Credentials)
}

async fn rejected(
    tx: &mut Transaction<'_, MySql>,
    account: &Account,
    now: OffsetDateTime,
    ip: &str,
    action: &str,
    failure: Error,
) -> Result<Error, Error> {
    let attempts = if account
        .locked_until
        .is_some_and(|until| until.assume_utc() <= now)
    {
        1
    } else {
        account.failed_attempts.saturating_add(1)
    };
    let locked = attempts >= 5;
    let until = locked.then(|| utc(now + Duration::minutes(30)));
    sqlx::query(
        "UPDATE admin_user SET failed_login_count = ?, status = ?, locked_until = ? WHERE id = ?",
    )
    .bind(attempts)
    .bind(if locked { "locked" } else { "active" })
    .bind(until)
    .bind(account.id)
    .execute(&mut **tx)
    .await?;
    audit(tx, account.id, &account.username, action, ip).await?;
    Ok(if locked { Error::Locked } else { failure })
}

async fn accepted(
    tx: &mut Transaction<'_, MySql>,
    account: &Account,
    now: OffsetDateTime,
    ip: &str,
    action: &str,
) -> Result<(), sqlx::Error> {
    sqlx::query("UPDATE admin_user SET failed_login_count = 0, status = 'active', locked_until = NULL, last_login_at = ? WHERE id = ?")
        .bind(utc(now)).bind(account.id).execute(&mut **tx).await?;
    audit(tx, account.id, &account.username, action, ip).await
}

async fn audit(
    tx: &mut Transaction<'_, MySql>,
    account: u64,
    username: &str,
    action: &str,
    ip: &str,
) -> Result<(), sqlx::Error> {
    sqlx::query(
        "INSERT INTO audit_log (actor_id, actor_name, module, action, target_type, target_id, client_ip, created_month) \
         VALUES (?, ?, 'auth', ?, 'admin_user', ?, ?, UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)",
    ).bind(account).bind(username).bind(action).bind(account.to_string()).bind(ip)
        .execute(&mut **tx).await?;
    Ok(())
}

/// 修改 MFA 并提升认证版本。启用时记录首次消费步，关闭时清除密钥和时间步。
pub(super) async fn set_mfa(
    tx: &mut Transaction<'_, MySql>,
    account: &Account,
    secret: Option<&str>,
    step: Option<i64>,
    ip: &str,
) -> Result<(), Error> {
    let enabled = secret.is_some();
    let advance_generation = u8::from(account.mfa_secret.as_deref() != secret);
    sqlx::query(
        "UPDATE admin_user SET mfa_enabled = ?, mfa_secret = ?, mfa_last_step = ?, \
         mfa_secret_version = mfa_secret_version + ?, auth_version = auth_version + 1 WHERE id = ?",
    )
    .bind(enabled)
    .bind(secret)
    .bind(step)
    .bind(advance_generation)
    .bind(account.id)
    .execute(&mut **tx)
    .await?;
    audit(
        tx,
        account.id,
        &account.username,
        if enabled { "mfa_enable" } else { "mfa_disable" },
        ip,
    )
    .await?;
    Ok(())
}

fn utc(now: OffsetDateTime) -> PrimitiveDateTime {
    PrimitiveDateTime::new(now.date(), now.time())
}

#[derive(Serialize)]
pub(super) struct Profile {
    #[serde(skip)]
    pub auth_version: u64,
    #[serde(rename = "admin_user_id")]
    pub id: u64,
    pub(super) username: String,
    display_name: String,
    pub(super) role: String,
    role_name: String,
    pub role_id: u64,
    mfa_enabled: bool,
    pub(super) permissions: Vec<String>,
}

impl Profile {
    pub(super) fn permits(&self, code: &str) -> bool {
        self.permissions.iter().any(|permission| permission == code)
    }
}

/// 读取当前业务角色和生效权限，令牌内角色声明不参与授权。
pub(super) async fn profile(pool: &MySqlPool, id: u64) -> Result<Profile, Error> {
    profile_in(&mut *pool.acquire().await?, id).await
}

pub(super) async fn profile_in(
    connection: &mut MySqlConnection,
    id: u64,
) -> Result<Profile, Error> {
    let row = sqlx::query(
        "SELECT a.auth_version, a.username, a.display_name, r.code, r.name, r.id AS role_id, a.mfa_enabled \
         FROM admin_user a JOIN role r ON r.id = a.role_id AND r.deleted_at IS NULL \
         WHERE a.id = ? AND a.status = 'active' AND a.deleted_at IS NULL LIMIT 1",
    ).bind(id).fetch_optional(&mut *connection).await?.ok_or(Error::Credentials)?;
    let role_id: u64 = row.try_get("role_id")?;
    let mut permissions: Vec<String> = sqlx::query_scalar(
        "SELECT p.code FROM permission p JOIN role_permission r ON r.permission_id = p.id WHERE r.role_id = ? ORDER BY p.code",
    ).bind(role_id).fetch_all(&mut *connection).await?;
    permissions.retain(|code| !retired(code));
    Ok(Profile {
        id,
        role_id,
        permissions,
        auth_version: row.try_get("auth_version")?,
        username: row.try_get("username")?,
        display_name: row
            .try_get::<Option<String>, _>("display_name")?
            .unwrap_or_default(),
        role: row.try_get("code")?,
        role_name: row.try_get("name")?,
        mfa_enabled: row.try_get("mfa_enabled")?,
    })
}

pub(super) fn retired(code: &str) -> bool {
    [
        "customer_service.",
        "ota.",
        "alert.rule.",
        "alert.subscription.",
    ]
    .iter()
    .any(|prefix| code.starts_with(prefix))
        || matches!(
            code,
            "settings.ota.update"
                | "membership.create"
                | "alert.risk_config.update"
                | "pricing.template.create"
        )
}

/// 管理写入沿用客户管理员角色、操作者、当前角色及权限的锁序。
pub(super) async fn lock_management_profile(
    tx: &mut Transaction<'_, MySql>,
    original: &Profile,
    permission: &str,
) -> Result<Profile, Error> {
    sqlx::query_scalar::<_, u64>(
        "SELECT id FROM role WHERE active_code = 'customer_admin' FOR UPDATE",
    )
    .fetch_one(&mut **tx)
    .await?;
    let account = sqlx::query(
        "SELECT auth_version, username, display_name, role_id, mfa_enabled FROM admin_user
         WHERE id = ? AND status = 'active' AND deleted_at IS NULL FOR UPDATE",
    )
    .bind(original.id)
    .fetch_optional(&mut **tx)
    .await?
    .ok_or(Error::Credentials)?;
    let auth_version: u64 = account.try_get("auth_version")?;
    if auth_version != original.auth_version {
        return Err(Error::Credentials);
    }
    let role_id: u64 = account
        .try_get::<Option<u64>, _>("role_id")?
        .ok_or(Error::Credentials)?;
    let (role, role_name): (String, String) = sqlx::query_as(
        "SELECT code, name FROM role WHERE id = ? AND deleted_at IS NULL FOR UPDATE",
    )
    .bind(role_id)
    .fetch_optional(&mut **tx)
    .await?
    .ok_or(Error::Credentials)?;
    let permissions = locked_role_permissions(tx, role_id).await?;
    let profile = Profile {
        id: original.id,
        auth_version,
        role_id,
        role,
        role_name,
        permissions,
        username: account.try_get("username")?,
        display_name: account
            .try_get::<Option<String>, _>("display_name")?
            .unwrap_or_default(),
        mfa_enabled: account.try_get("mfa_enabled")?,
    };
    if !profile.permits(permission) {
        return Err(Error::Permission);
    }
    Ok(profile)
}

pub(super) async fn locked_role_permissions(
    tx: &mut Transaction<'_, MySql>,
    role: u64,
) -> Result<Vec<String>, sqlx::Error> {
    let mut permissions: Vec<String> = sqlx::query_scalar(
        "SELECT p.code FROM permission p JOIN role_permission rp ON rp.permission_id = p.id
         WHERE rp.role_id = ? ORDER BY p.code FOR SHARE",
    )
    .bind(role)
    .fetch_all(&mut **tx)
    .await?;
    permissions.retain(|code| !retired(code));
    Ok(permissions)
}

/// 核对已有签名人的当前财务角色和权限，业务提交前保持当前读。
pub(crate) async fn has_finance_permission(
    tx: &mut Transaction<'_, MySql>,
    account: u64,
    permission: &str,
) -> Result<bool, sqlx::Error> {
    let permitted: Option<u64> = sqlx::query_scalar(
        "SELECT p.id FROM admin_user a JOIN role r ON r.id=a.role_id AND r.deleted_at IS NULL
         JOIN role_permission rp ON rp.role_id=r.id JOIN permission p ON p.id=rp.permission_id
         WHERE a.id=? AND a.status='active' AND a.deleted_at IS NULL
         AND r.code='customer_finance' AND p.code=? LIMIT 1 FOR SHARE",
    )
    .bind(account)
    .bind(permission)
    .fetch_optional(&mut **tx)
    .await?;
    Ok(permitted.is_some())
}

/// 修改口令、提升认证版本和写入审计同事务，写入时再次核对账号状态和版本。
/// 账号停用或会话版本变化返回凭据失效（401）；当前密码校验失败返回 SettingsProof（400），
/// 避免把密码输入错误当作登录态过期并强制清退当前会话。
pub(super) async fn change_password(
    pool: &MySqlPool,
    passwords: &Passwords,
    profile: &Profile,
    old_password: String,
    new_password: String,
    ip: &str,
) -> Result<(), Error> {
    let hash = passwords.hash(new_password).await?;
    let mut tx = pool.begin().await?;
    let account = lock_account(&mut tx, profile.id).await?;
    if account.status != "active" || account.auth_version != profile.auth_version {
        return Err(Error::Credentials);
    }
    if !passwords
        .verify(old_password, account.password_hash.clone())
        .await?
    {
        return Err(Error::SettingsProof);
    }
    sqlx::query(
        "UPDATE admin_user SET password_hash = ?, auth_version = auth_version + 1 WHERE id = ?",
    )
    .bind(hash)
    .bind(account.id)
    .execute(&mut *tx)
    .await?;
    audit(
        &mut tx,
        account.id,
        &account.username,
        "change_password",
        ip,
    )
    .await?;
    tx.commit().await?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    #[ignore = "需要隔离 Central MySQL"]
    async fn change_password_distinguishes_wrong_old_password_from_revoked_session_and_audits()
    -> anyhow::Result<()> {
        let db = crate::test_db::single_connection().await?;
        let passwords = Passwords::default();
        let old_pw = "initial-password-123".to_string();
        let new_pw = "updated-password-456".to_string();
        let initial_hash = passwords.hash(old_pw.clone()).await?;
        let username = format!("it_chpw_{}", uuid::Uuid::new_v4().simple());

        let role_id: u64 =
            sqlx::query_scalar("SELECT id FROM role WHERE deleted_at IS NULL ORDER BY id LIMIT 1")
                .fetch_one(&db)
                .await?;
        let inserted = sqlx::query(
            "INSERT INTO admin_user (username, display_name, password_hash, role_id, status, auth_version) \
             VALUES (?, '集成测试账号', ?, ?, 'active', 1)",
        )
        .bind(&username)
        .bind(&initial_hash)
        .bind(role_id)
        .execute(&db)
        .await?;
        let account_id = inserted.last_insert_id();

        let outcome: anyhow::Result<()> = async {
            let prof = profile(&db, account_id).await?;

            // 1. 当前密码错误：返回 SettingsProof（对应 400），不提升 auth_version 且不写入成功审计。
            let wrong_pw = change_password(
                &db,
                &passwords,
                &prof,
                "wrong-old-password".into(),
                new_pw.clone(),
                "203.0.113.10",
            )
            .await;
            anyhow::ensure!(
                matches!(wrong_pw, Err(Error::SettingsProof)),
                "错误旧密码期望 SettingsProof，实际为: {wrong_pw:?}"
            );
            let (ver_after_fail, hash_after_fail): (u64, String) =
                sqlx::query_as("SELECT auth_version, password_hash FROM admin_user WHERE id = ?")
                    .bind(account_id)
                    .fetch_one(&db)
                    .await?;
            assert_eq!(ver_after_fail, 1);
            assert_eq!(hash_after_fail, initial_hash);
            let audit_cnt_fail: i64 = sqlx::query_scalar(
                "SELECT COUNT(*) FROM audit_log WHERE actor_id = ? AND action = 'change_password'",
            )
            .bind(account_id)
            .fetch_one(&db)
            .await?;
            assert_eq!(audit_cnt_fail, 0);

            // 2. 会话版本过期：即使旧密码正确仍返回 Credentials（对应 401）。
            let mut stale_prof = profile(&db, account_id).await?;
            stale_prof.auth_version = 0;
            let stale_res = change_password(
                &db,
                &passwords,
                &stale_prof,
                old_pw.clone(),
                new_pw.clone(),
                "203.0.113.10",
            )
            .await;
            anyhow::ensure!(
                matches!(stale_res, Err(Error::Credentials)),
                "过期会话期望 Credentials，实际为: {stale_res:?}"
            );

            // 3. 凭据与会话有效：更新密码散列、auth_version 递增为 2，并同事务记录审计。
            change_password(
                &db,
                &passwords,
                &prof,
                old_pw.clone(),
                new_pw.clone(),
                "203.0.113.10",
            )
            .await?;
            let (ver_after_ok, hash_after_ok): (u64, String) =
                sqlx::query_as("SELECT auth_version, password_hash FROM admin_user WHERE id = ?")
                    .bind(account_id)
                    .fetch_one(&db)
                    .await?;
            assert_eq!(ver_after_ok, 2);
            assert!(
                passwords
                    .verify(new_pw.clone(), hash_after_ok.clone())
                    .await?
            );
            assert!(!passwords.verify(old_pw, hash_after_ok).await?);

            let audit_rows = sqlx::query(
                "SELECT CAST(module AS CHAR) AS module, CAST(action AS CHAR) AS action, target_type, target_id, client_ip \
                 FROM audit_log WHERE actor_id = ? AND action = 'change_password'",
            )
            .bind(account_id)
            .fetch_all(&db)
            .await?;
            assert_eq!(audit_rows.len(), 1);
            assert_eq!(audit_rows[0].try_get::<String, _>("module")?, "auth");
            assert_eq!(
                audit_rows[0].try_get::<String, _>("action")?,
                "change_password"
            );
            assert_eq!(
                audit_rows[0]
                    .try_get::<Option<String>, _>("target_type")?
                    .as_deref(),
                Some("admin_user")
            );
            assert_eq!(
                audit_rows[0]
                    .try_get::<Option<String>, _>("target_id")?
                    .as_deref(),
                Some(account_id.to_string().as_str())
            );
            assert_eq!(
                audit_rows[0]
                    .try_get::<Option<String>, _>("client_ip")?
                    .as_deref(),
                Some("203.0.113.10")
            );

            // 4. 账号停用后即使携带新密码与最新 auth_version 仍拒绝改密并返 Credentials。
            sqlx::query("UPDATE admin_user SET status = 'disabled' WHERE id = ?")
                .bind(account_id)
                .execute(&db)
                .await?;
            let mut disabled_prof = prof;
            disabled_prof.auth_version = 2;
            let disabled_res = change_password(
                &db,
                &passwords,
                &disabled_prof,
                new_pw,
                "another-password-789".into(),
                "203.0.113.10",
            )
            .await;
            anyhow::ensure!(
                matches!(disabled_res, Err(Error::Credentials)),
                "停用账号期望 Credentials，实际为: {disabled_res:?}"
            );

            Ok(())
        }
        .await;

        // 按完整主键（含 audit_log 分区键 created_month）清理夹具并确认无残留。
        let audit_keys: Vec<(u64, time::Date)> =
            sqlx::query_as("SELECT id, created_month FROM audit_log WHERE actor_id = ?")
                .bind(account_id)
                .fetch_all(&db)
                .await?;
        for (audit_id, month) in audit_keys {
            sqlx::query("DELETE FROM audit_log WHERE id = ? AND created_month = ?")
                .bind(audit_id)
                .bind(month)
                .execute(&db)
                .await?;
        }
        sqlx::query("DELETE FROM admin_user WHERE id = ?")
            .bind(account_id)
            .execute(&db)
            .await?;

        let rem_user: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM admin_user WHERE id = ?")
            .bind(account_id)
            .fetch_one(&db)
            .await?;
        let rem_audit: i64 =
            sqlx::query_scalar("SELECT COUNT(*) FROM audit_log WHERE actor_id = ?")
                .bind(account_id)
                .fetch_one(&db)
                .await?;
        assert_eq!(rem_user, 0);
        assert_eq!(rem_audit, 0);

        outcome
    }
}
