//! 人工退款申请、双人审核和重试，只登记执行任务。

use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use sqlx::{MySql, Transaction, types::Json};
use time::PrimitiveDateTime;
use uuid::Uuid;

use super::{Error, locked_order_settlement, payment_row, refund_row, reserved_refunds};

#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
pub(crate) struct ManualRequest {
    pub request_id: String,
    pub amount_cents: i64,
    pub reason: String,
}

impl ManualRequest {
    pub(crate) fn valid(&self) -> bool {
        self.request_id.len() == 36
            && Uuid::parse_str(&self.request_id).is_ok()
            && self.amount_cents > 0
            && valid_reason(&self.reason)
    }
}

pub(crate) fn valid_reason(text: &str) -> bool {
    !text.trim().is_empty() && text.chars().count() <= 255
}

pub(crate) struct Created {
    pub number: String,
    /// 重放复用原号，不再次审计。
    pub new_record: Option<u64>,
}

pub(crate) async fn create(
    tx: &mut Transaction<'_, MySql>,
    actor: u64,
    order: u64,
    input: &ManualRequest,
) -> Result<Created, Error> {
    let payment_id = sqlx::query_scalar::<_, Option<u64>>(
        "SELECT payment_order_id FROM charge_order WHERE id=? AND deleted_at IS NULL LIMIT 1",
    )
    .bind(order)
    .fetch_one(&mut **tx)
    .await?
    .ok_or(sqlx::Error::RowNotFound)?;
    let payment = payment_row(tx, payment_id, false).await?;
    let payload = json!({"actor_id":actor,"order_id":order,"amount_cents":input.amount_cents,"reason":input.reason});
    let receipt: Option<(Json<Value>, Option<String>)> = sqlx::query_as(
        "SELECT payload_json,refund_no FROM manual_refund_request WHERE request_id=? FOR UPDATE",
    )
    .bind(&input.request_id)
    .fetch_optional(&mut **tx)
    .await?;
    if let Some((Json(original), number)) = receipt {
        if original != payload {
            return Err(Error::Conflict);
        }
        return Ok(Created {
            number: number.ok_or(Error::Conflict)?,
            new_record: None,
        });
    }
    let (user, business_status, started, current_payment): (
        u64,
        String,
        Option<PrimitiveDateTime>,
        Option<u64>,
    ) = sqlx::query_as(
        "SELECT user_id,CAST(business_status AS CHAR),started_at,payment_order_id FROM charge_order
             WHERE id=? AND deleted_at IS NULL LIMIT 1 FOR UPDATE",
    )
    .bind(order)
    .fetch_one(&mut **tx)
    .await?;
    if Some(payment_id) != current_payment
        || !matches!(
            business_status.as_str(),
            "completed" | "cancelled" | "failed"
        )
        || payment.user != user
        || payment.method != "wechat"
        || !matches!(payment.status.as_str(), "paid" | "partial_refunded")
        || input.amount_cents > payment.paid - payment.refunded
    {
        return Err(Error::Conflict);
    }
    locked_order_settlement(tx, order, &business_status, started.is_some()).await?;
    if reserved_refunds(tx, payment_id, None).await?
        > payment.paid - payment.refunded - input.amount_cents
    {
        return Err(Error::Conflict);
    }
    let number = format!(
        "MR{}",
        hex::encode(&Sha256::digest(&input.request_id)[..16])
    );
    let id = sqlx::query(
        "INSERT INTO refund_record (refund_no,payment_order_id,user_id,biz_type,biz_id,refund_cents,
         reason,status,execution_policy,next_attempt_at,created_month)
         VALUES (?,?,?,'charge',?,?,?,'pending','manual_review',UTC_TIMESTAMP(3),
         UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)",
    ).bind(&number).bind(payment_id).bind(user).bind(order).bind(input.amount_cents).bind(&input.reason)
        .execute(&mut **tx).await?.last_insert_id();
    sqlx::query(
        "INSERT INTO manual_refund_request (request_id,payload_json,refund_no) VALUES (?,?,?)",
    )
    .bind(&input.request_id)
    .bind(Json(payload))
    .bind(&number)
    .execute(&mut **tx)
    .await?;
    Ok(Created {
        number,
        new_record: Some(id),
    })
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
pub(crate) struct ReviewRequest {
    pub approve_comment: String,
    pub reason: String,
}

pub(crate) async fn review(
    tx: &mut Transaction<'_, MySql>,
    number: &str,
    actor: u64,
    approve: bool,
    input: &ReviewRequest,
) -> Result<(u64, &'static str), Error> {
    let id = refund_id(tx, number, false).await?;
    let initial = refund_row(tx, id, false).await?;
    let payment = payment_row(tx, initial.identity.payment, false).await?;
    let refund = refund_row(tx, id, true).await?;
    if initial.identity != refund.identity
        || refund.status != "pending"
        || refund.policy != "manual_review"
    {
        return Err(Error::Conflict);
    }
    let current: Option<(Json<Value>, u64, Option<u64>)> = sqlx::query_as(
        "SELECT snapshot_json,first_signer,second_signer FROM refund_review
         WHERE refund_record_id=? FOR UPDATE",
    )
    .bind(id)
    .fetch_optional(&mut **tx)
    .await?;
    if !approve {
        sqlx::query(
            "INSERT INTO refund_rejection (refund_record_id,actor_id,reason) VALUES (?,?,?)",
        )
        .bind(id)
        .bind(actor)
        .bind(&input.reason)
        .execute(&mut **tx)
        .await?;
        sqlx::query("UPDATE refund_record SET status='rejected',failure_reason=? WHERE id=?")
            .bind(&input.reason)
            .bind(id)
            .execute(&mut **tx)
            .await?;
        return Ok((id, "rejected"));
    }
    let reference = refund.identity;
    if payment.method != "wechat"
        || payment.user != reference.user
        || payment.biz != reference.biz_id
        || payment.kind != reference.biz_type
        || reference.cents <= 0
        || reference.cents > payment.paid - payment.refunded
    {
        return Err(Error::Conflict);
    }
    if reference.biz_type == "charge" {
        let (business_status, started): (String, Option<PrimitiveDateTime>) = sqlx::query_as(
            "SELECT CAST(business_status AS CHAR),started_at FROM charge_order WHERE id=? AND deleted_at IS NULL LIMIT 1 FOR SHARE",
        ).bind(reference.biz_id).fetch_one(&mut **tx).await?;
        locked_order_settlement(tx, reference.biz_id, &business_status, started.is_some()).await?;
    }
    let snapshot = json!({
        "refund_no":reference.number,"payment_order_id":reference.payment,"user_id":reference.user,
        "biz_type":reference.biz_type,"biz_id":reference.biz_id,"refund_cents":reference.cents,
    });
    if let Some((Json(stored), first, second)) = current {
        if first == actor || second.is_some() || stored != snapshot {
            return Err(Error::Conflict);
        }
        if !crate::admin::has_finance_permission(tx, first, "order.refund.review").await? {
            return Err(Error::Conflict);
        }
        sqlx::query(
            "UPDATE refund_review SET second_signer=?,second_comment=?,approved_at=UTC_TIMESTAMP(3)
             WHERE refund_record_id=?",
        )
        .bind(actor)
        .bind(&input.approve_comment)
        .bind(id)
        .execute(&mut **tx)
        .await?;
        sqlx::query(
            "UPDATE refund_record SET execution_policy='automatic',next_attempt_at=UTC_TIMESTAMP(3) WHERE id=?",
        ).bind(id).execute(&mut **tx).await?;
        return Ok((id, "approved"));
    }
    sqlx::query(
        "INSERT INTO refund_review (refund_record_id,snapshot_json,first_signer,first_comment) VALUES (?,?,?,?)",
    ).bind(id).bind(Json(snapshot)).bind(actor).bind(&input.approve_comment).execute(&mut **tx).await?;
    Ok((id, "awaiting_second"))
}

pub(crate) async fn retry(tx: &mut Transaction<'_, MySql>, number: &str) -> Result<u64, Error> {
    let id = refund_id(tx, number, true).await?;
    let refund = refund_row(tx, id, true).await?;
    if refund.policy != "automatic" || !matches!(refund.status.as_str(), "pending" | "processing") {
        return Err(Error::Conflict);
    }
    sqlx::query("UPDATE refund_record SET next_attempt_at=UTC_TIMESTAMP(3) WHERE id=?")
        .bind(id)
        .execute(&mut **tx)
        .await?;
    Ok(id)
}

async fn refund_id(
    tx: &mut Transaction<'_, MySql>,
    number: &str,
    lock: bool,
) -> Result<u64, sqlx::Error> {
    let query = if lock {
        "SELECT id FROM refund_record WHERE refund_no=? AND deleted_at IS NULL LIMIT 1 FOR UPDATE"
    } else {
        "SELECT id FROM refund_record WHERE refund_no=? AND deleted_at IS NULL LIMIT 1"
    };
    sqlx::query_scalar(query)
        .bind(number)
        .fetch_one(&mut **tx)
        .await
}
