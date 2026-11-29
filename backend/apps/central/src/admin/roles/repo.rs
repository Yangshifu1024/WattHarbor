//! 读取权限字典并保存角色与完整权限集合。

use std::collections::{HashMap, HashSet};

use backend_infra::mysql::begin_read_committed;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::{MySql, MySqlPool, QueryBuilder, Row, Transaction, mysql::MySqlRow};

use super::super::repo::{Profile, lock_management_profile, locked_role_permissions, retired};
use crate::audit::{self, Actor, Change};

const CREATE: &str =
    "角色无效：编码须为小写字母开头的 3–64 位，名称必填，权限须非空且只能从自己已持有的权限中选择";
const UPDATE: &str = "角色无效：只能从自己已持有的权限中选择";

#[derive(Debug, thiserror::Error)]
pub(super) enum Error {
    #[error("{0}")]
    Input(&'static str),
    #[error("{0}")]
    Conflict(&'static str),
    #[error("角色不存在")]
    Missing,
    #[error(transparent)]
    Auth(#[from] super::super::Error),
    #[error(transparent)]
    Storage(#[from] sqlx::Error),
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
pub(super) struct Input {
    code: String,
    name: String,
    description: Option<String>,
    permissions: Vec<String>,
}

#[derive(Serialize)]
pub(super) struct Role {
    id: u64,
    code: String,
    name: String,
    description: Option<String>,
    is_builtin: bool,
    active_code: Option<String>,
    permissions: Vec<String>,
    user_count: i64,
}

#[derive(Serialize)]
pub(super) struct Permission {
    id: u64,
    code: String,
    name: String,
    module: String,
    description: String,
}

pub(super) async fn read_roles(db: &MySqlPool) -> Result<Vec<Role>, sqlx::Error> {
    let mut roles = sqlx::query(
        "SELECT r.id, r.code, r.name, r.description, r.is_builtin, r.active_code,
         (SELECT COUNT(*) FROM admin_user a WHERE a.role_id = r.id AND a.deleted_at IS NULL) AS user_count
         FROM role r WHERE r.deleted_at IS NULL ORDER BY r.id",
    )
    .try_map(|row: MySqlRow| {
        let count = row.try_get("user_count")?;
        let mut role = read(row)?;
        role.user_count = count;
        Ok(role)
    })
    .fetch_all(db)
    .await?;
    let allowed: Vec<(u64, String)> = sqlx::query_as(
        "SELECT rp.role_id, p.code FROM role_permission rp JOIN permission p ON p.id = rp.permission_id
         JOIN role r ON r.id = rp.role_id AND r.deleted_at IS NULL ORDER BY rp.role_id, p.code",
    )
    .fetch_all(db)
    .await?;
    let mut by_role: HashMap<u64, Vec<String>> = HashMap::new();
    for (role, code) in allowed {
        if !retired(&code) {
            by_role.entry(role).or_default().push(code);
        }
    }
    for role in &mut roles {
        role.permissions = by_role.remove(&role.id).unwrap_or_default();
    }
    Ok(roles)
}

pub(super) async fn read_permissions(db: &MySqlPool) -> Result<Vec<Permission>, sqlx::Error> {
    let items = sqlx::query(
        "SELECT id, code, name, CASE WHEN code LIKE 'feedback.%' THEN 'device' ELSE module END AS module,
         COALESCE(description, '') AS description FROM permission ORDER BY module, code",
    )
    .try_map(|row: MySqlRow| {
        Ok(Permission {
            id: row.try_get("id")?,
            code: row.try_get("code")?,
            name: row.try_get("name")?,
            module: row.try_get("module")?,
            description: row.try_get("description")?,
        })
    })
    .fetch_all(db)
    .await?;
    Ok(items
        .into_iter()
        .filter(|item| !retired(&item.code))
        .collect())
}

impl Input {
    pub(super) async fn create(
        &self,
        db: &MySqlPool,
        original: &Profile,
        context: &AuditRequest<'_>,
    ) -> Result<u64, Error> {
        self.validate(CREATE)?;
        let mut tx = begin_read_committed(db).await?;
        let current = lock_management_profile(&mut tx, original, "role.create").await?;
        let codes = self.grants(&current, CREATE)?;
        let role = sqlx::query(
            "INSERT INTO role (code, name, description, is_builtin) VALUES (?, ?, ?, FALSE)",
        )
        .bind(&self.code)
        .bind(&self.name)
        .bind(&self.description)
        .execute(&mut *tx)
        .await?
        .last_insert_id();
        replace(&mut tx, role, &codes).await?;
        record(
            &mut tx,
            &current,
            context,
            "create",
            role,
            Value::Null,
            json!(self),
        )
        .await?;
        tx.commit().await?;
        Ok(role)
    }

    pub(super) async fn update(
        &self,
        db: &MySqlPool,
        original: &Profile,
        context: &AuditRequest<'_>,
        id: u64,
    ) -> Result<bool, Error> {
        self.validate(UPDATE)?;
        let mut tx = begin_read_committed(db).await?;
        let current = lock_management_profile(&mut tx, original, "role.update").await?;
        let codes = self.grants(&current, UPDATE)?;
        let before = locked(&mut tx, id).await?;
        sqlx::query("UPDATE role SET name = ?, description = ? WHERE id = ?")
            .bind(&self.name)
            .bind(&self.description)
            .bind(id)
            .execute(&mut *tx)
            .await?;
        let mut after = json!(self);
        after["code"] = json!(&before.code);
        after["permissions"] = if before.is_builtin {
            json!(&before.permissions)
        } else {
            replace(&mut tx, id, &codes).await?;
            json!(locked_role_permissions(&mut tx, id).await?)
        };
        record(
            &mut tx,
            &current,
            context,
            "update",
            id,
            json!(&before),
            after,
        )
        .await?;
        tx.commit().await?;
        Ok(before.is_builtin)
    }

    fn validate(&self, message: &'static str) -> Result<(), Error> {
        let mut code = self.code.bytes();
        if !(3..=64).contains(&self.code.len())
            || code.next().is_none_or(|byte| !byte.is_ascii_lowercase())
            || !code.all(|byte| byte.is_ascii_lowercase() || byte.is_ascii_digit() || byte == b'_')
            || !(1..=128).contains(&self.name.chars().count())
            || self
                .description
                .as_deref()
                .is_some_and(|text| text.chars().count() > 255)
            || self.permissions.is_empty()
        {
            return Err(Error::Input(message));
        }
        Ok(())
    }

    fn grants<'a>(
        &'a self,
        current: &Profile,
        message: &'static str,
    ) -> Result<Vec<&'a str>, Error> {
        let codes: Vec<_> = self.permissions.iter().map(|code| code.trim()).collect();
        let mut seen = HashSet::new();
        if !codes
            .iter()
            .all(|code| current.permits(code) && seen.insert(*code))
        {
            return Err(Error::Input(message));
        }
        Ok(codes)
    }
}

pub(super) async fn remove(
    db: &MySqlPool,
    original: &Profile,
    context: &AuditRequest<'_>,
    id: u64,
) -> Result<(), Error> {
    let mut tx = begin_read_committed(db).await?;
    let actor = lock_management_profile(&mut tx, original, "role.delete").await?;
    let before = locked(&mut tx, id).await?;
    if before.is_builtin {
        return Err(Error::Conflict(
            "内置角色不可删除：它承载运营自身的访问权限",
        ));
    }
    if before.code == actor.role {
        return Err(Error::Conflict("不能删除自己正在使用的角色"));
    }
    let usage: Option<u64> = sqlx::query_scalar(
        "SELECT id FROM admin_user WHERE role_id = ? AND deleted_at IS NULL LIMIT 1 FOR UPDATE",
    )
    .bind(id)
    .fetch_optional(&mut *tx)
    .await?;
    if usage.is_some() {
        return Err(Error::Conflict("该角色下仍有账号，请先改派后再删除"));
    }
    sqlx::query(
        "UPDATE role SET deleted_at = UTC_TIMESTAMP(3) WHERE id = ? AND deleted_at IS NULL",
    )
    .bind(id)
    .execute(&mut *tx)
    .await?;
    sqlx::query("DELETE FROM role_permission WHERE role_id = ?")
        .bind(id)
        .execute(&mut *tx)
        .await?;
    record(
        &mut tx,
        &actor,
        context,
        "delete",
        id,
        json!(before),
        Value::Null,
    )
    .await?;
    tx.commit().await?;
    Ok(())
}

async fn locked(tx: &mut Transaction<'_, MySql>, id: u64) -> Result<Role, Error> {
    let mut role = sqlx::query(
        "SELECT id, code, name, description, is_builtin, active_code FROM role
         WHERE id = ? AND deleted_at IS NULL FOR UPDATE",
    )
    .bind(id)
    .try_map(read)
    .fetch_optional(&mut **tx)
    .await?
    .ok_or(Error::Missing)?;
    role.permissions = locked_role_permissions(tx, id).await?;
    Ok(role)
}

async fn replace(
    tx: &mut Transaction<'_, MySql>,
    role: u64,
    permissions: &[&str],
) -> Result<(), sqlx::Error> {
    sqlx::query("DELETE FROM role_permission WHERE role_id = ?")
        .bind(role)
        .execute(&mut **tx)
        .await?;
    let mut query =
        QueryBuilder::<MySql>::new("INSERT INTO role_permission (role_id, permission_id) SELECT ");
    query
        .push_bind(role)
        .push(", id FROM permission WHERE code IN (");
    let mut codes = query.separated(", ");
    for code in permissions {
        codes.push_bind(*code);
    }
    codes.push_unseparated(")");
    query.build().execute(&mut **tx).await?;
    Ok(())
}

fn read(row: MySqlRow) -> Result<Role, sqlx::Error> {
    Ok(Role {
        id: row.try_get("id")?,
        code: row.try_get("code")?,
        name: row.try_get("name")?,
        description: row.try_get("description")?,
        is_builtin: row.try_get("is_builtin")?,
        active_code: row.try_get("active_code")?,
        permissions: Vec::new(),
        user_count: 0,
    })
}

pub(super) struct AuditRequest<'a> {
    pub ip: &'a str,
    pub id: &'a str,
}

async fn record(
    tx: &mut Transaction<'_, MySql>,
    profile: &Profile,
    context: &AuditRequest<'_>,
    action: &str,
    role: u64,
    before: Value,
    after: Value,
) -> Result<(), sqlx::Error> {
    audit::append(
        tx,
        &Actor {
            id: profile.id,
            username: &profile.username,
            client_ip: context.ip,
        },
        Change {
            module: "role",
            action,
            target_id: role,
            request_id: context.id,
            before,
            after,
        },
    )
    .await
}
