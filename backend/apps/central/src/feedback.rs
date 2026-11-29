//! 订单评价、后台处理与反馈审计。

use backend_infra::mysql::begin_read_committed;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::{MySql, MySqlPool, QueryBuilder, Row, mysql::MySqlRow, types::Json};
use time::{OffsetDateTime, PrimitiveDateTime};

use crate::{
    audit::{self, Actor, Change},
    paging,
    web_url::valid_https_url,
};

#[derive(Debug, thiserror::Error)]
pub(crate) enum Error {
    #[error("订单不存在或不可评价")]
    Order,
    #[error("该订单已评价")]
    Exists,
    #[error("当前记录状态不允许此操作，请刷新后重试")]
    Conflict,
    #[error(transparent)]
    Storage(#[from] sqlx::Error),
}

#[derive(Default, Deserialize)]
#[serde(default)]
pub(crate) struct Submission {
    rating: i8,
    category: String,
    content: Option<String>,
    images: Option<Vec<String>>,
}

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub(crate) struct Reply {
    action: String,
    reply_content: Option<String>,
}

#[derive(Serialize)]
pub(crate) struct Stored {
    id: String,
    user_id: String,
    order_id: Option<String>,
    device_id: Option<String>,
    rating: Option<u8>,
    category: String,
    content: Option<String>,
    images: Value,
    status: String,
    replied_by: Option<u64>,
    #[serde(with = "time::serde::rfc3339::option")]
    replied_at: Option<OffsetDateTime>,
    reply_content: Option<String>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339::option")]
    deleted_at: Option<OffsetDateTime>,
}

pub(crate) async fn resolve(db: &MySqlPool, user: u64, number: &str) -> Result<u64, sqlx::Error> {
    if number.bytes().all(|byte| byte.is_ascii_digit())
        && let Ok(id) = number.parse::<u64>()
        && id > 0
    {
        return Ok(id);
    }
    sqlx::query_scalar("SELECT id FROM charge_order WHERE order_no = ? AND user_id = ? AND deleted_at IS NULL LIMIT 1")
        .bind(number.trim()).bind(user).fetch_one(db).await
}

impl Submission {
    pub(crate) fn validate(&self) -> Result<(), &'static str> {
        if !(1..=5).contains(&self.rating)
            || !matches!(
                self.category.as_str(),
                "rating" | "complaint" | "suggestion"
            )
        {
            return Err("评分或反馈类型无效");
        }
        if self
            .content
            .as_deref()
            .is_some_and(|value| value.chars().count() > 2000)
        {
            return Err("反馈内容过长");
        }
        let images = self.images.as_deref().unwrap_or_default();
        if images.len() > 5 {
            return Err("图片最多 5 张");
        }
        if images.iter().any(|image| !valid_https_url(image)) {
            return Err("图片链接必须为 HTTPS");
        }
        Ok(())
    }

    pub(crate) async fn save(&self, db: &MySqlPool, user: u64, order: u64) -> Result<u64, Error> {
        let mut tx = begin_read_committed(db).await?;
        let (device, status): (String, String) = sqlx::query_as(
            "SELECT device_id, CAST(status AS CHAR) FROM charge_order
             WHERE id = ? AND user_id = ? AND deleted_at IS NULL LIMIT 1 FOR UPDATE",
        )
        .bind(order)
        .bind(user)
        .fetch_optional(&mut *tx)
        .await?
        .ok_or(Error::Order)?;
        if !matches!(status.as_str(), "completed" | "refunding" | "refunded") {
            return Err(Error::Order);
        }
        let exists: bool = sqlx::query_scalar(
            "SELECT EXISTS (SELECT 1 FROM feedback WHERE order_id = ? AND deleted_at IS NULL)",
        )
        .bind(order)
        .fetch_one(&mut *tx)
        .await?;
        if exists {
            return Err(Error::Exists);
        }
        let result = sqlx::query(
            "INSERT INTO feedback (user_id, order_id, device_id, rating, category, content, images_json, status)
             VALUES (?, ?, ?, ?, ?, ?, ?, 'pending')",
        )
        .bind(user).bind(order).bind(device).bind(self.rating).bind(&self.category)
        .bind(&self.content).bind(Json(&self.images)).execute(&mut *tx).await?;
        tx.commit().await?;
        Ok(result.last_insert_id())
    }
}

pub(crate) async fn list(
    db: &MySqlPool,
    page: &paging::Page,
    status: &str,
) -> Result<(Vec<Stored>, i64), sqlx::Error> {
    let mut count = QueryBuilder::<MySql>::new("SELECT COUNT(*)");
    filter(&mut count, status);
    let total: i64 = count.build_query_scalar().fetch_one(db).await?;
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT id, user_id, order_id, device_id, rating, CAST(category AS CHAR) AS category,
         content, images_json, CAST(status AS CHAR) AS status, replied_by, replied_at,
         reply_content, created_at, deleted_at",
    );
    filter(&mut query, status);
    query
        .push(" ORDER BY id DESC LIMIT ")
        .push_bind(page.size)
        .push(" OFFSET ")
        .push_bind(page.offset());
    let rows = query.build().try_map(read).fetch_all(db).await?;
    Ok((rows, total))
}

fn filter(query: &mut QueryBuilder<MySql>, status: &str) {
    query.push(" FROM feedback WHERE deleted_at IS NULL");
    if !status.is_empty() {
        query.push(" AND status = ").push_bind(status);
    }
}

impl Reply {
    pub(crate) fn validate(&self) -> bool {
        match self.action.as_str() {
            "close" => true,
            "reply" => self.reply_content.as_deref().is_some_and(|content| {
                !content.trim().is_empty() && content.chars().count() <= 2000
            }),
            _ => false,
        }
    }

    pub(crate) async fn save(
        &self,
        db: &MySqlPool,
        actor: &Actor<'_>,
        id: u64,
        request: &str,
    ) -> Result<(), Error> {
        let mut tx = begin_read_committed(db).await?;
        let before: String = sqlx::query_scalar(
            "SELECT CAST(status AS CHAR) FROM feedback WHERE id = ? AND deleted_at IS NULL FOR UPDATE",
        ).bind(id).fetch_one(&mut *tx).await?;
        let close = self.action == "close";
        if close && before == "closed" {
            tx.commit().await?;
            return Ok(());
        }
        if !close && before != "pending" {
            return Err(Error::Conflict);
        }
        let after = if close {
            sqlx::query("UPDATE feedback SET status = 'closed' WHERE id = ?")
                .bind(id)
                .execute(&mut *tx)
                .await?;
            json!({"status": "closed"})
        } else {
            let at: PrimitiveDateTime = sqlx::query_scalar("SELECT UTC_TIMESTAMP(3)")
                .fetch_one(&mut *tx)
                .await?;
            let content = self.reply_content.as_deref().unwrap_or_default();
            sqlx::query(
                "UPDATE feedback SET status = 'processed', reply_content = ?, replied_by = ?, replied_at = ? WHERE id = ?",
            ).bind(content).bind(actor.id).bind(at).bind(id).execute(&mut *tx).await?;
            json!({"status":"processed","reply_content":content,"replied_by":actor.id,
                   "replied_at": at.assume_utc().format(&time::format_description::well_known::Rfc3339)
                    .expect("数据库 UTC 时刻可编码为 RFC3339")})
        };
        audit::append(
            &mut tx,
            actor,
            Change {
                module: "feedback",
                action: &self.action,
                target_id: id,
                request_id: request,
                before: json!({"status": before}),
                after,
            },
        )
        .await?;
        tx.commit().await?;
        Ok(())
    }
}

fn read(row: MySqlRow) -> Result<Stored, sqlx::Error> {
    let images = row
        .try_get::<Option<Json<Value>>, _>("images_json")?
        .map(|Json(value)| value);
    Ok(Stored {
        id: row.try_get::<u64, _>("id")?.to_string(),
        user_id: row.try_get::<u64, _>("user_id")?.to_string(),
        order_id: row
            .try_get::<Option<u64>, _>("order_id")?
            .map(|id| id.to_string()),
        device_id: row.try_get("device_id")?,
        rating: row.try_get("rating")?,
        category: row.try_get("category")?,
        content: row.try_get("content")?,
        images: images
            .filter(|value| !value.is_null())
            .unwrap_or_else(|| json!([])),
        status: row.try_get("status")?,
        replied_by: row.try_get("replied_by")?,
        replied_at: row
            .try_get::<Option<PrimitiveDateTime>, _>("replied_at")?
            .map(PrimitiveDateTime::assume_utc),
        reply_content: row.try_get("reply_content")?,
        created_at: row
            .try_get::<PrimitiveDateTime, _>("created_at")?
            .assume_utc(),
        deleted_at: row
            .try_get::<Option<PrimitiveDateTime>, _>("deleted_at")?
            .map(PrimitiveDateTime::assume_utc),
    })
}
