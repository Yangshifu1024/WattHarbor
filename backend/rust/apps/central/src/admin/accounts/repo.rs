//! 账号状态、会话失效、角色分配和 MFA 变更事务。

use backend_infra::mysql::begin_read_committed;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::{MySql, MySqlPool, QueryBuilder, Row, Transaction, mysql::MySqlRow};
use subtle::ConstantTimeEq;
use time::{OffsetDateTime, PrimitiveDateTime};

use super::super::{
    Error as AuthError, Service,
    credentials::{new_totp_secret, otp_uri, totp_code, totp_step},
    repo::{Profile, lock_account, lock_management_profile, locked_role_permissions},
};
use crate::{
    audit::{self, Actor, Change},
    paging::Page,
};

const CONFLICT: &str = "当前记录状态不允许此操作，请刷新后重试";

#[derive(Debug, thiserror::Error)]
pub(super) enum Error {
    #[error("{0}")]
    Input(&'static str),
    #[error("{0}")]
    Conflict(&'static str),
    #[error("记录不存在或已删除")]
    Missing,
    #[error("不能授予自己未拥有的权限")]
    Insufficient,
    #[error(transparent)]
    Auth(#[from] AuthError),
    #[error(transparent)]
    Storage(#[from] sqlx::Error),
}

#[derive(Serialize)]
pub(super) struct Item {
    id: u64,
    username: String,
    display_name: Option<String>,
    role_id: Option<u64>,
    role_code: Option<String>,
    role_name: Option<String>,
    phone: Option<String>,
    email: Option<String>,
    status: String,
    mfa_enabled: bool,
    #[serde(with = "time::serde::rfc3339::option")]
    last_login_at: Option<OffsetDateTime>,
    #[serde(with = "time::serde::rfc3339::option")]
    locked_until: Option<OffsetDateTime>,
    failed_login_count: u32,
}

pub(super) async fn list(
    db: &MySqlPool,
    page: &Page,
    keyword: &str,
    status: &str,
) -> Result<(Vec<Item>, i64), sqlx::Error> {
    let pattern = format!(
        "%{}%",
        keyword
            .replace('!', "!!")
            .replace('%', "!%")
            .replace('_', "!_")
    );
    let mut count = QueryBuilder::new("SELECT COUNT(*) FROM admin_user u");
    let mut rows = QueryBuilder::new(
        "SELECT u.id,u.username,u.display_name,u.role_id,r.code AS role_code,r.name AS role_name,u.phone,
         u.email,CAST(u.status AS CHAR) AS status,u.mfa_enabled,u.last_login_at,u.locked_until,u.failed_login_count
         FROM admin_user u LEFT JOIN role r ON r.id=u.role_id AND r.deleted_at IS NULL",
    );
    for query in [&mut count, &mut rows] {
        query.push(" WHERE u.deleted_at IS NULL");
        if !status.is_empty() {
            query.push(" AND u.status=").push_bind(status);
        }
        if !keyword.is_empty() {
            query
                .push(" AND (u.username LIKE ")
                .push_bind(&pattern)
                .push(" ESCAPE '!' OR u.display_name LIKE ")
                .push_bind(&pattern)
                .push(" ESCAPE '!')");
        }
    }
    let total = count.build_query_scalar().fetch_one(db).await?;
    let items = rows
        .push(" ORDER BY u.id DESC LIMIT ")
        .push_bind(page.size)
        .push(" OFFSET ")
        .push_bind(page.offset())
        .build()
        .try_map(|row| {
            Ok(Item {
                id: row.try_get("id")?,
                username: row.try_get("username")?,
                display_name: row.try_get("display_name")?,
                role_id: row.try_get("role_id")?,
                role_code: row.try_get("role_code")?,
                role_name: row.try_get("role_name")?,
                phone: row.try_get("phone")?,
                email: row.try_get("email")?,
                status: row.try_get("status")?,
                mfa_enabled: row.try_get("mfa_enabled")?,
                last_login_at: timestamp(&row, "last_login_at")?,
                locked_until: timestamp(&row, "locked_until")?,
                failed_login_count: row.try_get("failed_login_count")?,
            })
        })
        .fetch_all(db)
        .await?;
    Ok((items, total))
}

fn timestamp(row: &MySqlRow, column: &str) -> Result<Option<OffsetDateTime>, sqlx::Error> {
    Ok(row
        .try_get::<Option<PrimitiveDateTime>, _>(column)?
        .map(PrimitiveDateTime::assume_utc))
}

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub(super) struct Create {
    username: Option<String>,
    display_name: Option<String>,
    password: Option<String>,
    role_id: Option<u64>,
    phone: Option<String>,
}

impl Create {
    pub(super) async fn create(
        self,
        service: &Service,
        profile: &Profile,
        ip: &str,
        request: &str,
    ) -> Result<u64, Error> {
        let username = self.username.unwrap_or_default();
        let display_name = self.display_name.unwrap_or_default();
        let password = self.password.unwrap_or_default();
        let role = self.role_id.unwrap_or_default();
        let phone = self.phone.unwrap_or_default();
        if !(3..=64).contains(&username.len())
            || !username
                .bytes()
                .all(|byte| byte.is_ascii_alphanumeric() || b"_.-".contains(&byte))
            || !valid_password(&password)
            || display_name.chars().count() > 64
            || phone.len() > 32
            || role == 0
        {
            return Err(Error::Input(
                "用户名须为 3–64 位英文/数字，密码须为 12–72 字节，并选择有效角色",
            ));
        }
        let hash = service.passwords.hash(password).await?;
        let mut tx = begin_read_committed(&service.db).await?;
        let actor = lock_management_profile(&mut tx, profile, "admin_user.create").await?;
        assign(&mut tx, &actor, role, true).await?;
        let id = sqlx::query(
            "INSERT INTO admin_user (username,display_name,password_hash,phone,role_id,status)
             VALUES (?,?,?,?,?,'active')",
        )
        .bind(&username)
        .bind(display_name)
        .bind(hash)
        .bind(phone)
        .bind(role)
        .execute(&mut *tx)
        .await?
        .last_insert_id();
        audit::append(
            &mut tx,
            &Actor {
                id: actor.id,
                username: &actor.username,
                client_ip: ip,
            },
            Change {
                module: "admin_user",
                action: "create",
                target_id: id,
                request_id: request,
                before: Value::Null,
                after: json!({"username":username,"role_id":role}),
            },
        )
        .await?;
        tx.commit().await?;
        Ok(id)
    }
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
pub(super) struct Update {
    display_name: Option<String>,
    phone: Option<String>,
    email: Option<String>,
    role_id: Option<u64>,
    status: Option<String>,
}

impl Update {
    fn validate(&self) -> Result<(), Error> {
        if self
            .display_name
            .as_ref()
            .is_some_and(|value| value.chars().count() > 128)
        {
            return Err(Error::Input("显示名称过长"));
        }
        if self.phone.as_ref().is_some_and(|value| value.len() > 32) {
            return Err(Error::Input("手机号过长"));
        }
        if self
            .email
            .as_ref()
            .is_some_and(|value| value.len() > 128 || (!value.is_empty() && !value.contains('@')))
        {
            return Err(Error::Input("邮箱格式无效"));
        }
        if self
            .status
            .as_deref()
            .is_some_and(|status| !matches!(status, "active" | "disabled"))
        {
            return Err(Error::Input("账号状态无效"));
        }
        if self.display_name.is_none()
            && self.phone.is_none()
            && self.email.is_none()
            && self.role_id.is_none()
            && self.status.is_none()
        {
            return Err(Error::Input("没有可更新的字段"));
        }
        Ok(())
    }

    async fn update(
        &self,
        tx: &mut Transaction<'_, MySql>,
        actor: &Profile,
        target: &Snapshot,
    ) -> Result<bool, Error> {
        let new_role = self.role_id.filter(|id| Some(*id) != target.role_id);
        let disables = self.status.as_deref() == Some("disabled");
        if target.id == actor.id && (disables || new_role.is_some()) {
            return Err(Error::Conflict(CONFLICT));
        }
        if let Some(role) = new_role {
            assign(tx, actor, role, false).await?;
        }
        if disables || new_role.is_some() {
            protect_last_admin(tx, target).await?;
        }
        let revoke = new_role.is_some()
            || self
                .status
                .as_ref()
                .is_some_and(|status| *status != target.status);
        sqlx::query(
            "UPDATE admin_user SET display_name=COALESCE(?,display_name),phone=COALESCE(?,phone),
             email=COALESCE(?,email),role_id=COALESCE(?,role_id),status=COALESCE(?,status),
             auth_version=auth_version+? WHERE id=?",
        )
        .bind(&self.display_name)
        .bind(&self.phone)
        .bind(&self.email)
        .bind(new_role)
        .bind(&self.status)
        .bind(u8::from(revoke))
        .bind(target.id)
        .execute(&mut **tx)
        .await?;
        Ok(revoke)
    }
}

async fn assign(
    tx: &mut Transaction<'_, MySql>,
    actor: &Profile,
    role: u64,
    create: bool,
) -> Result<(), Error> {
    let exists = sqlx::query_scalar::<_, u64>(
        "SELECT id FROM role WHERE id=? AND deleted_at IS NULL FOR UPDATE",
    )
    .bind(role)
    .fetch_optional(&mut **tx)
    .await?
    .is_some();
    let permissions = if exists {
        locked_role_permissions(tx, role).await?
    } else {
        Vec::new()
    };
    if permissions.is_empty() {
        return Err(if create {
            Error::Input("角色不存在或没有任何权限")
        } else {
            Error::Conflict(CONFLICT)
        });
    }
    if permissions.iter().any(|code| !actor.permits(code)) {
        return Err(Error::Insufficient);
    }
    Ok(())
}

#[derive(Serialize)]
struct Snapshot {
    id: u64,
    username: String,
    display_name: Option<String>,
    role_id: Option<u64>,
    phone: Option<String>,
    email: Option<String>,
    status: String,
    mfa_enabled: bool,
    #[serde(with = "time::serde::rfc3339::option")]
    last_login_at: Option<OffsetDateTime>,
    #[serde(with = "time::serde::rfc3339::option")]
    locked_until: Option<OffsetDateTime>,
    failed_login_count: u32,
    auth_version: u64,
    #[serde(with = "time::serde::rfc3339::option")]
    deleted_at: Option<OffsetDateTime>,
    deleted_by: Option<u64>,
}

impl Snapshot {
    async fn lock(tx: &mut Transaction<'_, MySql>, id: u64) -> Result<Self, Error> {
        sqlx::query(
            "SELECT id,username,display_name,role_id,phone,email,CAST(status AS CHAR) AS status,mfa_enabled,
             last_login_at,locked_until,failed_login_count,auth_version,deleted_at,deleted_by
             FROM admin_user WHERE id=? AND deleted_at IS NULL FOR UPDATE",
        ).bind(id).try_map(|row| Ok(Self {
            id: row.try_get("id")?,
            username: row.try_get("username")?,
            display_name: row.try_get("display_name")?,
            role_id: row.try_get("role_id")?,
            phone: row.try_get("phone")?,
            email: row.try_get("email")?,
            status: row.try_get("status")?,
            mfa_enabled: row.try_get("mfa_enabled")?,
            last_login_at: timestamp(&row, "last_login_at")?,
            locked_until: timestamp(&row, "locked_until")?,
            failed_login_count: row.try_get("failed_login_count")?,
            auth_version: row.try_get("auth_version")?,
            deleted_at: timestamp(&row, "deleted_at")?,
            deleted_by: row.try_get("deleted_by")?,
        })).fetch_optional(&mut **tx).await?.ok_or(Error::Missing)
    }
}

async fn protect_last_admin(
    tx: &mut Transaction<'_, MySql>,
    target: &Snapshot,
) -> Result<(), Error> {
    let Some(role) = target.role_id.filter(|_| target.status == "active") else {
        return Ok(());
    };
    let code: Option<String> =
        sqlx::query_scalar("SELECT code FROM role WHERE id=? AND deleted_at IS NULL FOR UPDATE")
            .bind(role)
            .fetch_optional(&mut **tx)
            .await?;
    if code.as_deref() == Some("customer_admin") {
        let remaining: Option<u64> = sqlx::query_scalar(
            "SELECT id FROM admin_user WHERE role_id=? AND deleted_at IS NULL AND status='active'
             AND id<>? LIMIT 1 FOR UPDATE",
        )
        .bind(role)
        .bind(target.id)
        .fetch_optional(&mut **tx)
        .await?;
        if remaining.is_none() {
            return Err(Error::Conflict("必须保留至少一个有效的客户管理员账号"));
        }
    }
    Ok(())
}

fn valid_password(password: &str) -> bool {
    (12..=72).contains(&password.len())
}

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub(super) struct Mfa {
    action: Option<String>,
    secret: Option<String>,
    code: Option<String>,
}

pub(super) enum Mutation {
    Update(Update),
    Delete,
    Unlock,
    Reset(String),
    Mfa(Mfa),
}

impl Mutation {
    pub(super) async fn apply(
        mut self,
        service: &Service,
        profile: &Profile,
        id: u64,
        ip: &str,
        request: &str,
    ) -> Result<Value, Error> {
        let (permission, hashed) = match &mut self {
            Self::Delete => {
                if id == profile.id {
                    return Err(Error::Conflict("不能删除当前登录账号"));
                }
                ("admin_user.delete", None)
            }
            Self::Reset(password) => {
                if !valid_password(password) {
                    return Err(Error::Input("新密码须为 12–72 字节"));
                }
                (
                    "admin_user.reset_password",
                    Some(service.passwords.hash(std::mem::take(password)).await?),
                )
            }
            Self::Update(update) => {
                update.validate()?;
                ("admin_user.update", None)
            }
            Self::Mfa(mfa) => {
                mfa.validate(id == profile.id)?;
                ("admin_user.update", None)
            }
            Self::Unlock => ("admin_user.update", None),
        };
        let mut tx = begin_read_committed(&service.db).await?;
        let actor = lock_management_profile(&mut tx, profile, permission).await?;
        let before = Snapshot::lock(&mut tx, id).await?;
        let (action, reply, after) = match self {
            Self::Update(update) => {
                let revoked = update.update(&mut tx, &actor, &before).await?;
                (
                    "update",
                    json!({"id":id,"sessions_revoked":revoked}),
                    json!(update),
                )
            }
            Self::Delete => {
                protect_last_admin(&mut tx, &before).await?;
                sqlx::query(
                    "UPDATE admin_user SET deleted_at=UTC_TIMESTAMP(3),deleted_by=?,status='disabled',
                     auth_version=auth_version+1 WHERE id=?",
                ).bind(actor.id).bind(id).execute(&mut *tx).await?;
                ("delete", json!({"id":id,"deleted":true}), Value::Null)
            }
            Self::Unlock => {
                sqlx::query(
                    "UPDATE admin_user SET status='active',locked_until=NULL,failed_login_count=0,
                     auth_version=auth_version+? WHERE id=?",
                )
                .bind(u8::from(before.status != "active"))
                .bind(id)
                .execute(&mut *tx)
                .await?;
                ("unlock", json!({"id":id,"unlocked":true}), Value::Null)
            }
            Self::Reset(_) => {
                sqlx::query(
                    "UPDATE admin_user SET password_hash=?,locked_until=NULL,failed_login_count=0,
                     status=IF(status='locked','active',status),auth_version=auth_version+1 WHERE id=?",
                ).bind(hashed).bind(id).execute(&mut *tx).await?;
                (
                    "reset_password",
                    json!({"id":id,"sessions_revoked":true}),
                    Value::Null,
                )
            }
            Self::Mfa(mfa) => {
                let (action, reply) = mfa.apply(&mut tx, id).await?;
                (action, reply, Value::Null)
            }
        };
        audit::append(
            &mut tx,
            &Actor {
                id: actor.id,
                username: &actor.username,
                client_ip: ip,
            },
            Change {
                module: "admin_user",
                action,
                target_id: id,
                request_id: request,
                before: json!(before),
                after,
            },
        )
        .await?;
        tx.commit().await?;
        Ok(reply)
    }
}

impl Mfa {
    fn validate(&self, is_self: bool) -> Result<(), Error> {
        if is_self {
            return Err(Error::Conflict("请使用本人账号的安全设置修改双因素认证"));
        }
        match self.action.as_deref() {
            Some("enrol" | "disable") => Ok(()),
            Some("confirm")
                if self.secret.as_ref().is_some_and(|value| !value.is_empty())
                    && self.code.as_ref().is_some_and(|value| !value.is_empty()) =>
            {
                Ok(())
            }
            Some("confirm") => Err(Error::Input("请提供密钥和验证码")),
            _ => Err(Error::Input("请指定 enrol、confirm 或 disable")),
        }
    }

    async fn apply(
        &self,
        tx: &mut Transaction<'_, MySql>,
        id: u64,
    ) -> Result<(&'static str, Value), Error> {
        let account = lock_account(tx, id).await?;
        let now = OffsetDateTime::now_utc();
        let (action, reply, secret, enabled, step, revoke) = match self.action.as_deref() {
            Some("enrol") => {
                let secret = new_totp_secret()?;
                let uri = otp_uri(&account.username, &secret)?;
                let code = totp_code(&secret, now).ok_or(AuthError::SettingsUnavailable)?;
                (
                    "mfa_enrol",
                    json!({"secret":secret,"otpauth_uri":uri,"code":code,"enabled":false}),
                    Some(secret),
                    false,
                    None,
                    account.mfa_enabled,
                )
            }
            Some("confirm") => {
                let stored = account.mfa_secret.as_deref().unwrap_or_default();
                let proof = self.secret.as_deref().unwrap_or_default();
                let code = self.code.as_deref().unwrap_or_default();
                let step = totp_step(proof, code, now)
                    .filter(|&step| account.mfa_last_step.is_none_or(|last| step > last))
                    .filter(|_| bool::from(stored.as_bytes().ct_eq(proof.as_bytes())))
                    .ok_or(Error::Input("验证码校验失败"))?;
                (
                    "mfa_enable",
                    json!({"id":id,"mfa_enabled":true}),
                    account.mfa_secret.clone(),
                    true,
                    Some(step),
                    !account.mfa_enabled,
                )
            }
            Some("disable") => (
                "mfa_disable",
                json!({"id":id,"mfa_enabled":false}),
                None,
                false,
                None,
                account.mfa_enabled || account.mfa_secret.is_some(),
            ),
            _ => return Err(Error::Input("请指定 enrol、confirm 或 disable")),
        };
        let generation_changed = secret != account.mfa_secret;
        // 同一个已登记密钥确认后继续使用其代际；重新绑定或清空才重置时间步。
        sqlx::query(
            "UPDATE admin_user SET mfa_secret=?,mfa_enabled=?,mfa_last_step=?,
             mfa_secret_version=mfa_secret_version+?,auth_version=auth_version+? WHERE id=?",
        )
        .bind(secret)
        .bind(enabled)
        .bind(if generation_changed {
            None
        } else {
            step.or(account.mfa_last_step)
        })
        .bind(u8::from(generation_changed))
        .bind(u8::from(revoke))
        .bind(id)
        .execute(&mut **tx)
        .await?;
        Ok((action, reply))
    }
}
