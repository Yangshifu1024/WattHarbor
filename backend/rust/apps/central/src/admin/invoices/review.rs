//! 发票申请、双审进度和操作审计共享同一事务。

use backend_infra::mysql::begin_read_committed;
use serde_json::json;
use sqlx::{MySql, MySqlPool, Transaction};

use super::{Action, PERMISSION};
use crate::audit::{self, Actor, Change};

#[derive(Debug, thiserror::Error)]
pub(super) enum Error {
    #[error("发票状态或审核签名冲突")]
    Conflict,
    #[error(transparent)]
    Storage(#[from] sqlx::Error),
}

pub(super) struct Decision<'a> {
    pub action: Action,
    pub url: &'a str,
    pub reason: &'a str,
}

struct Existing {
    status: String,
    first: Option<u64>,
    url: Option<String>,
}

pub(super) async fn apply(
    db: &MySqlPool,
    actor: &Actor<'_>,
    invoice: u64,
    decision: Decision<'_>,
    request: &str,
) -> Result<&'static str, Error> {
    let mut tx = begin_read_committed(db).await?;
    let (status, previous_url): (String, Option<String>) = sqlx::query_as(
        "SELECT CAST(review_status AS CHAR), invoice_url FROM invoice_request
         WHERE id = ? AND deleted_at IS NULL FOR UPDATE",
    )
    .bind(invoice)
    .fetch_one(&mut *tx)
    .await?;
    if status != "pending" {
        return Err(Error::Conflict);
    }
    let row: Option<(String, Option<u64>, Option<String>)> = sqlx::query_as(
        "SELECT CAST(review_status AS CHAR), first_reviewer_id, invoice_url FROM invoice_admin_review
         WHERE invoice_request_id = ?",
    ).bind(invoice).fetch_optional(&mut *tx).await?;
    let existing = row.map(|(status, first, url)| Existing { status, first, url });
    let review = match decision.action {
        Action::Approve => approve(&mut tx, invoice, actor.id, decision.url, existing).await?,
        Action::Reject => {
            if existing.is_some_and(|row| row.status != "awaiting_second") {
                return Err(Error::Conflict);
            }
            refuse(&mut tx, invoice, actor.id, decision.reason).await?;
            "rejected"
        }
    };
    audit::append(
        &mut tx,
        actor,
        Change {
            module: "invoice",
            action: review,
            target_id: invoice,
            request_id: request,
            before: json!({"review_status": status, "invoice_url": previous_url}),
            after: json!({"invoice_url": decision.url, "reason": decision.reason}),
        },
    )
    .await?;
    tx.commit().await?;
    Ok(review)
}

async fn approve(
    tx: &mut Transaction<'_, MySql>,
    invoice: u64,
    reviewer: u64,
    url: &str,
    existing: Option<Existing>,
) -> Result<&'static str, Error> {
    let Some(row) = existing.filter(|row| row.first.is_some()) else {
        sqlx::query(
            "INSERT INTO invoice_admin_review (invoice_request_id, review_status, first_reviewer_id, invoice_url)
             VALUES (?, 'awaiting_second', ?, ?)",
        ).bind(invoice).bind(reviewer).bind(url).execute(&mut **tx).await?;
        return Ok("awaiting_second");
    };
    let first = row.first.ok_or(Error::Conflict)?;
    if first == reviewer || row.status != "awaiting_second" || row.url.as_deref() != Some(url) {
        return Err(Error::Conflict);
    }
    let permitted: bool = sqlx::query_scalar(
        "SELECT EXISTS (SELECT 1 FROM admin_user a
         JOIN role r ON r.id = a.role_id AND r.deleted_at IS NULL
         JOIN role_permission rp ON rp.role_id = r.id
         JOIN permission p ON p.id = rp.permission_id
         WHERE a.id = ? AND a.status = 'active' AND a.deleted_at IS NULL
         AND r.code = 'customer_finance' AND p.code = ?)",
    )
    .bind(first)
    .bind(PERMISSION)
    .fetch_one(&mut **tx)
    .await?;
    if !permitted {
        return Err(Error::Conflict);
    }
    sqlx::query(
        "UPDATE invoice_admin_review SET review_status = 'approved', second_reviewer_id = ?
         WHERE invoice_request_id = ?",
    )
    .bind(reviewer)
    .bind(invoice)
    .execute(&mut **tx)
    .await?;
    sqlx::query(
        "UPDATE invoice_request SET review_status = 'issued', invoice_url = ?, reviewed_by = ?,
         reviewed_at = UTC_TIMESTAMP(3) WHERE id = ?",
    )
    .bind(url)
    .bind(reviewer)
    .bind(invoice)
    .execute(&mut **tx)
    .await?;
    Ok("approved")
}

async fn refuse(
    tx: &mut Transaction<'_, MySql>,
    invoice: u64,
    reviewer: u64,
    reason: &str,
) -> Result<(), sqlx::Error> {
    sqlx::query(
        "INSERT INTO invoice_admin_review (invoice_request_id, review_status, reject_reason)
         VALUES (?, 'rejected', ?) AS incoming
         ON DUPLICATE KEY UPDATE review_status = 'rejected', reject_reason = incoming.reject_reason,
         invoice_url = NULL",
    )
    .bind(invoice)
    .bind(reason)
    .execute(&mut **tx)
    .await?;
    sqlx::query(
        "UPDATE invoice_request SET review_status = 'rejected', reviewed_by = ?,
         reviewed_at = UTC_TIMESTAMP(3), reject_reason = ? WHERE id = ?",
    )
    .bind(reviewer)
    .bind(reason)
    .bind(invoice)
    .execute(&mut **tx)
    .await?;
    Ok(())
}
