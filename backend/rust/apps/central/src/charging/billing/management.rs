//! 计量提案、复核及人工金额的事务。

mod view;

pub(crate) use view::list;

use serde::{Deserialize, Deserializer, Serialize, de};
use serde_json::Value;
use sqlx::{MySql, Transaction, types::Json};
use uuid::Uuid;

use super::{Error, source};
use crate::{
    admin::has_finance_permission,
    charging::{end::MeterSegment, pricing::Meter},
};

#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
pub(crate) struct Proposal {
    pub request_id: String,
    pub reason: String,
    #[serde(deserialize_with = "segments")]
    #[serde(rename = "segments")]
    proposed_segments: Vec<MeterSegment>,
}

fn segments<'de, D: Deserializer<'de>>(decoder: D) -> Result<Vec<MeterSegment>, D::Error> {
    Option::<Vec<Value>>::deserialize(decoder)?
        .unwrap_or_default()
        .into_iter()
        .map(|raw| {
            if raw.as_object().is_some_and(|fields| {
                fields.keys().any(|key| {
                    !matches!(
                        key.as_str(),
                        "started_at" | "ended_at" | "energy_wh" | "peak_w" | "power_w",
                    )
                })
            }) {
                return Err(de::Error::custom("计量分段包含未知字段"));
            }
            serde_json::from_value(raw).map_err(de::Error::custom)
        })
        .collect()
}

impl Proposal {
    pub(crate) fn valid(&self) -> bool {
        Uuid::parse_str(&self.request_id).is_ok()
            && valid_text(&self.reason, 500)
            && (1..=10080).contains(&self.proposed_segments.len())
    }
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
pub(crate) struct Decision {
    pub review_id: u64,
    pub approve: Option<bool>,
    pub reason: String,
}

impl Decision {
    pub(crate) fn valid(&self) -> bool {
        self.review_id != 0
            && self
                .approve
                .is_some_and(|approve| approve || valid_text(&self.reason, 500))
    }
}

#[derive(Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(default, deny_unknown_fields)]
pub(crate) struct Amount {
    pub charge_order_id: u64,
    pub request_id: String,
    pub actor_id: u64,
    pub electric_cents: i64,
    pub service_cents: i64,
    pub reason: String,
}

impl Amount {
    fn valid(&self) -> bool {
        Uuid::parse_str(&self.request_id).is_ok()
            && valid_text(&self.reason, 1000)
            && (0..=1_000_000).contains(&self.electric_cents)
            && (0..=1_000_000).contains(&self.service_cents)
    }
}

fn valid_text(text: &str, limit: usize) -> bool {
    !text.trim().is_empty() && text.chars().count() <= limit
}

async fn locked_job(tx: &mut Transaction<'_, MySql>, order: u64) -> Result<String, sqlx::Error> {
    sqlx::query_scalar(
        "SELECT CAST(status AS CHAR) FROM charge_billing_job WHERE charge_order_id=? FOR UPDATE",
    )
    .bind(order)
    .fetch_one(&mut **tx)
    .await
}

async fn enqueue(tx: &mut Transaction<'_, MySql>, order: u64) -> Result<(), sqlx::Error> {
    sqlx::query(
        "UPDATE charge_billing_job SET status='pending',generation=generation+1,
         next_attempt_at=UTC_TIMESTAMP(3),last_error=NULL WHERE charge_order_id=?",
    )
    .bind(order)
    .execute(&mut **tx)
    .await?;
    Ok(())
}

pub(crate) async fn propose(
    tx: &mut Transaction<'_, MySql>,
    order: u64,
    actor: u64,
    input: &Proposal,
) -> Result<(view::Review, bool), Error> {
    let job = locked_job(tx, order).await?;
    if let Some(previous) = view::lock_request(tx, &input.request_id).await? {
        let meter: Meter = serde_json::from_value(previous.corrected["meter"].clone())
            .map_err(|_| Error::Conflict)?;
        if previous.charge_order_id != order
            || previous.first_reviewer_id != actor
            || previous.reason != input.reason
            || meter.segments != input.proposed_segments
        {
            return Err(Error::Conflict);
        }
        return Ok((previous, false));
    }
    if job != "manual_review" {
        return Err(Error::Conflict);
    }
    let active = sqlx::query_scalar::<_, u64>(
        "SELECT id FROM charge_meter_review WHERE charge_order_id=?
         AND status IN ('awaiting_second','approved') LIMIT 1 FOR UPDATE",
    )
    .bind(order)
    .fetch_optional(&mut **tx)
    .await?;
    if active.is_some() {
        return Err(Error::Conflict);
    }
    let mut source = source::read_original(tx, order).await?;
    let original = serde_json::to_value(&source)?;
    source.meter.segments = input.proposed_segments.clone();
    source.validate_review()?;
    let corrected = serde_json::to_value(&source)?;
    let id=sqlx::query(
        "INSERT INTO charge_meter_review (request_id,charge_order_id,original_json,corrected_json,reason,status,first_reviewer_id)
         VALUES (?,?,?,?,?,'awaiting_second',?)",
    ).bind(&input.request_id).bind(order).bind(Json(original)).bind(Json(corrected)).bind(&input.reason)
        .bind(actor).execute(&mut **tx).await?.last_insert_id();
    Ok((view::lock_review(tx, order, id).await?, true))
}

pub(crate) async fn decide(
    tx: &mut Transaction<'_, MySql>,
    order: u64,
    actor: u64,
    input: &Decision,
) -> Result<Option<view::Review>, Error> {
    let approve = input.approve.ok_or(Error::Conflict)?;
    let job = locked_job(tx, order).await?;
    let review = view::lock_review(tx, order, input.review_id).await?;
    if approve
        && !has_finance_permission(tx, review.first_reviewer_id, "billing.meter.review").await?
    {
        return Err(Error::Signer);
    }
    let target = if approve { "approved" } else { "rejected" };
    if review.status == target && review.second_reviewer_id == Some(actor) {
        if !approve && review.reject_reason.as_deref() != Some(input.reason.as_str()) {
            return Err(Error::Conflict);
        }
        return Ok(None);
    }
    if job != "manual_review"
        || review.status != "awaiting_second"
        || review.first_reviewer_id == actor
    {
        return Err(Error::Conflict);
    }
    if approve {
        let mut current = source::read_original(tx, order).await?;
        if serde_json::to_value(&current)? != review.original {
            return Err(Error::Conflict);
        }
        let meter: Meter = serde_json::from_value(review.corrected["meter"].clone())
            .map_err(|_| Error::Conflict)?;
        current.meter.segments = meter.segments;
        if serde_json::to_value(&current)? != review.corrected {
            return Err(Error::Conflict);
        }
        current.validate_review()?;
    }
    sqlx::query(
        "UPDATE charge_meter_review SET status=?,second_reviewer_id=?,reviewed_at=UTC_TIMESTAMP(3),
         reject_reason=? WHERE id=?",
    )
    .bind(target)
    .bind(actor)
    .bind((!approve).then_some(&input.reason))
    .bind(review.id)
    .execute(&mut **tx)
    .await?;
    if approve {
        enqueue(tx, order).await?;
    }
    Ok(Some(review))
}

pub(crate) async fn resolve(
    tx: &mut Transaction<'_, MySql>,
    input: &Amount,
) -> Result<bool, Error> {
    if !input.valid() {
        return Err(Error::Conflict);
    }
    let id = input.charge_order_id;
    let job = locked_job(tx, id).await?;
    let mut prior: Vec<(u64, String, u64, i64, i64, String)> = sqlx::query_as(
        "SELECT charge_order_id,request_id,actor_id,electric_cents,service_cents,reason
         FROM charge_manual_settlement WHERE charge_order_id=? OR request_id=? FOR UPDATE",
    )
    .bind(id)
    .bind(&input.request_id)
    .fetch_all(&mut **tx)
    .await?;
    if prior.len() > 1 {
        return Err(Error::Conflict);
    }
    if let Some((order, request, actor, electric, service, reason)) = prior.pop() {
        let previous = Amount {
            charge_order_id: order,
            request_id: request,
            actor_id: actor,
            electric_cents: electric,
            service_cents: service,
            reason,
        };
        if previous != *input {
            return Err(Error::Conflict);
        }
        return Ok(false);
    }
    if job != "manual_review" {
        return Err(Error::Conflict);
    }
    let original = source::read_original(tx, id).await?;
    if input.electric_cents + input.service_cents > original.offer_limit()? {
        return Err(Error::Conflict);
    }
    sqlx::query(
        "INSERT INTO charge_manual_settlement (charge_order_id,request_id,actor_id,electric_cents,service_cents,reason)
         VALUES (?,?,?,?,?,?)",
    ).bind(id).bind(&input.request_id).bind(input.actor_id).bind(input.electric_cents)
        .bind(input.service_cents).bind(&input.reason).execute(&mut **tx).await?;
    sqlx::query(
        "INSERT INTO charge_event_log (charge_order_id,event_id,event,actor,detail,occurred_at)
         VALUES (?,?,'manual_settlement','admin',?,UTC_TIMESTAMP(3))",
    )
    .bind(id)
    .bind(&input.request_id)
    .bind(&input.reason)
    .execute(&mut **tx)
    .await?;
    enqueue(tx, id).await?;
    Ok(true)
}
