//! 活动写入先锁规则，再按模板编号持有奖励券的共享锁，与自动发券顺序一致。

use std::collections::{BTreeMap, BTreeSet};

use serde::Serialize;
use serde_json::{Value, json};
use sqlx::{MySql, MySqlPool, QueryBuilder, Row, Transaction, mysql::MySqlRow};
use time::OffsetDateTime;

use super::{Activity, Error, Input};
use crate::{
    audit::{self, Actor, Change},
    charging::go_zero_time,
    paging::{self, Page},
};

const COLUMNS: &str = "SELECT r.id,r.name,CAST(r.trigger_type AS CHAR) AS trigger_type,r.coupon_id,
 r.inviter_coupon_id,r.threshold_cents,r.max_grants,r.per_user_limit,CAST(r.status AS CHAR) AS status,
 r.start_at,r.end_at";
const FROM: &str = " FROM coupon_activity_rule r LEFT JOIN coupon c ON c.id=r.coupon_id
 WHERE r.deleted_at IS NULL";

#[derive(Serialize)]
pub(super) struct View {
    id: u64,
    name: String,
    trigger_type: String,
    coupon_id: u64,
    coupon_name: String,
    inviter_coupon_id: Option<u64>,
    threshold_cents: i64,
    max_grants: i32,
    per_user_limit: i32,
    status: String,
    #[serde(with = "time::serde::rfc3339")]
    start_at: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339::option")]
    end_at: Option<OffsetDateTime>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
    granted_count: i64,
}

fn activity(row: MySqlRow) -> Result<View, sqlx::Error> {
    Ok(View {
        id: row.try_get("id")?,
        name: row.try_get("name")?,
        trigger_type: row.try_get("trigger_type")?,
        coupon_id: row.try_get("coupon_id")?,
        coupon_name: row
            .try_get::<Option<String>, _>("coupon_name")?
            .unwrap_or_default(),
        inviter_coupon_id: row.try_get("inviter_coupon_id")?,
        threshold_cents: row.try_get("threshold_cents")?,
        max_grants: row.try_get("max_grants")?,
        per_user_limit: row.try_get("per_user_limit")?,
        status: row.try_get("status")?,
        start_at: row.try_get("start_at")?,
        end_at: row.try_get("end_at")?,
        created_at: row
            .try_get::<Option<OffsetDateTime>, _>("created_at")?
            .unwrap_or_else(go_zero_time),
        granted_count: 0,
    })
}

pub(super) async fn list(
    db: &MySqlPool,
    page: &Page,
    status: &str,
    keyword: &str,
) -> Result<(Vec<View>, i64), sqlx::Error> {
    let mut count = QueryBuilder::<MySql>::new("SELECT COUNT(*)");
    let mut rows = QueryBuilder::<MySql>::new(COLUMNS);
    rows.push(",c.name AS coupon_name,r.created_at");
    let pattern = paging::like_pattern(keyword);
    for query in [&mut count, &mut rows] {
        query.push(FROM);
        if !status.is_empty() {
            query.push(" AND r.status=").push_bind(status);
        }
        if !keyword.is_empty() {
            query
                .push(" AND r.name LIKE ")
                .push_bind(&pattern)
                .push(" ESCAPE '!'");
        }
    }
    let total = count.build_query_scalar().fetch_one(db).await?;
    let mut items = rows
        .push(" ORDER BY r.id DESC LIMIT ")
        .push_bind(page.size)
        .push(" OFFSET ")
        .push_bind(page.offset())
        .build()
        .try_map(activity)
        .fetch_all(db)
        .await?;
    if !items.is_empty() {
        let ids: BTreeSet<_> = items.iter().map(|row| row.coupon_id).collect();
        let mut query = QueryBuilder::<MySql>::new(
            "SELECT coupon_id,COUNT(*) FROM coupon_grant WHERE deleted_at IS NULL
             AND grant_source IN ('activity','invite_reward') AND coupon_id IN (",
        );
        let mut list = query.separated(",");
        for id in ids {
            list.push_bind(id);
        }
        let counts: BTreeMap<u64, i64> = query
            .push(") GROUP BY coupon_id")
            .build_query_as()
            .fetch_all(db)
            .await?
            .into_iter()
            .collect();
        for row in &mut items {
            row.granted_count = counts.get(&row.coupon_id).copied().unwrap_or_default();
        }
    }
    Ok((items, total))
}

pub(super) async fn save(
    tx: &mut Transaction<'_, MySql>,
    actor: &Actor<'_>,
    request: &str,
    target: Option<u64>,
    activity: Activity,
) -> Result<u64, Error> {
    let previous = if let Some(id) = target {
        let row = lock(tx, id).await?;
        if row.trigger_type != activity.input.trigger_type {
            return Err(Error::Input("活动触发类型不可修改"));
        }
        Some(row)
    } else {
        None
    };
    let input = activity.input;
    lock_rewards(tx, &input).await?;
    let (id, action) = if let Some(id) = target {
        let changed = sqlx::query(
            "UPDATE coupon_activity_rule SET name=?,coupon_id=?,inviter_coupon_id=?,threshold_cents=?,
             max_grants=?,per_user_limit=?,status=?,start_at=?,end_at=? WHERE id=? AND deleted_at IS NULL",
        )
        .bind(&input.name).bind(input.coupon_id).bind(input.inviter_coupon_id).bind(input.threshold_cents)
        .bind(input.max_grants).bind(input.per_user_limit).bind(&input.status).bind(activity.start).bind(activity.end)
        .bind(id).execute(&mut **tx).await?;
        if changed.rows_affected() != 1 {
            return Err(sqlx::Error::RowNotFound.into());
        }
        (id, "update")
    } else {
        let id = sqlx::query(
            "INSERT INTO coupon_activity_rule
             (name,trigger_type,coupon_id,inviter_coupon_id,threshold_cents,max_grants,per_user_limit,status,start_at,end_at)
             VALUES (?,?,?,?,?,?,?,?,?,?)",
        )
        .bind(&input.name).bind(&input.trigger_type).bind(input.coupon_id).bind(input.inviter_coupon_id)
        .bind(input.threshold_cents).bind(input.max_grants).bind(input.per_user_limit).bind(&input.status)
        .bind(activity.start).bind(activity.end).execute(&mut **tx).await?.last_insert_id();
        (id, "create")
    };
    audit::append(
        tx,
        actor,
        Change {
            module: "coupon_activity",
            action,
            target_id: id,
            request_id: request,
            before: previous.map_or(Value::Null, |row| json!(row)),
            after: json!(input),
        },
    )
    .await?;
    Ok(id)
}

async fn lock(tx: &mut Transaction<'_, MySql>, id: u64) -> Result<View, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new(COLUMNS);
    query
        .push(",NULL AS coupon_name,NULL AS created_at FROM coupon_activity_rule r WHERE r.id=")
        .push_bind(id)
        .push(" AND r.deleted_at IS NULL FOR UPDATE")
        .build()
        .try_map(activity)
        .fetch_one(&mut **tx)
        .await
}

async fn lock_rewards(tx: &mut Transaction<'_, MySql>, input: &Input) -> Result<(), Error> {
    let inviter = input.inviter_coupon_id.filter(|id| *id != 0);
    let ids: BTreeSet<_> = [Some(input.coupon_id), inviter]
        .into_iter()
        .flatten()
        .collect();
    let mut usable = BTreeSet::new();
    for id in ids {
        let active: Option<String> = sqlx::query_scalar(
            "SELECT CAST(status AS CHAR) FROM coupon WHERE id=? AND deleted_at IS NULL FOR SHARE",
        )
        .bind(id)
        .fetch_optional(&mut **tx)
        .await?;
        if active.as_deref() == Some("active") {
            usable.insert(id);
        }
    }
    if !usable.contains(&input.coupon_id) {
        return Err(Error::Input("活动券不存在或已停用"));
    }
    if inviter.is_some_and(|id| !usable.contains(&id)) {
        return Err(Error::Input("邀请人券不存在或已停用"));
    }
    Ok(())
}
