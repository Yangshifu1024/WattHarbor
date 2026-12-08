//! 从旧版订单快照、实测计量和已批准的核实记录读取计价依据。

use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::{MySql, Row, Transaction, types::Json};
use time::{Duration, PrimitiveDateTime, format_description::well_known::Rfc3339};

use super::Error;
use crate::charging::{
    end::EndMeter,
    pricing::{self, Display, Fee, Meter, Mode, Offer, Rule},
};

#[derive(Serialize)]
pub(super) struct Source {
    #[serde(skip_serializing_if = "Option::is_none")]
    final_fee: Option<Fee>,
    #[serde(skip_serializing_if = "String::is_empty")]
    review_id: String,
    pub charge_order_id: u64,
    pub order_no: String,
    pub user_id: u64,
    rule: Value,
    offer: Value,
    pub meter: Meter,
}

impl Source {
    #[cfg(test)]
    pub(super) fn stub(charge_order_id: u64, user_id: u64) -> Self {
        let epoch = time::OffsetDateTime::UNIX_EPOCH;
        Self {
            final_fee: None,
            review_id: String::new(),
            charge_order_id,
            order_no: format!("C20261207000000TEST{charge_order_id:02}"),
            user_id,
            rule: Value::Null,
            offer: Value::Null,
            meter: Meter {
                review_required: false,
                started_at: epoch,
                ended_at: epoch,
                charged_wh: 0,
                charged_seconds: 0,
                segments: Vec::new(),
            },
        }
    }

    /// 保留原规则和套餐 JSON，以便 Go 在回滚后继续使用同一计算凭证。
    pub(super) fn rule(&self) -> Result<Rule, Error> {
        Ok(serde_json::from_value(self.rule.clone())?)
    }

    pub(super) fn display(&self) -> Result<Display, Error> {
        if self.rule["spec"]["display"].is_null() {
            return Ok(Display::default());
        }
        Ok(serde_json::from_value(
            self.rule["spec"]["display"].clone(),
        )?)
    }

    pub(super) fn offer_limit(&self) -> Result<i64, Error> {
        Ok(serde_json::from_value::<Offer>(self.offer.clone())?.price_cents)
    }

    pub(super) fn validate_review(&self) -> Result<(), Error> {
        let rule = self.rule()?;
        if self.meter.review_required {
            return Err(pricing::Error::Meter.into());
        }
        if rule.rule_id == 0
            || rule.version == 0
            || !matches!(
                rule.spec.mode,
                Mode::ServerRealtimePower | Mode::ServerMaxPower | Mode::ServerEnergy,
            )
        {
            return Err(pricing::Error::Invalid.into());
        }
        let offer: Offer = serde_json::from_value(self.offer.clone())?;
        pricing::price(
            rule.spec.scheme.as_ref().ok_or(pricing::Error::Invalid)?,
            &offer,
            &self.meter,
        )?;
        Ok(())
    }

    pub(super) fn fee(&self) -> Result<Fee, Error> {
        let offer: Offer = serde_json::from_value(self.offer.clone())?;
        if let Some(fee) = &self.final_fee {
            if self.review_id.is_empty() || fee.total_cents > offer.price_cents {
                return Err(Error::Conflict);
            }
            return Ok(fee.clone());
        }
        let rule = self.rule()?;
        pricing::price(
            rule.spec.scheme.as_ref().ok_or(Error::Conflict)?,
            &offer,
            &self.meter,
        )
        .map_err(Error::Pricing)
    }
}

struct Order {
    order_no: String,
    user_id: u64,
    business_status: String,
    started_at: Option<PrimitiveDateTime>,
    ended_at: PrimitiveDateTime,
}

#[derive(Deserialize)]
struct Snapshot {
    rule: Value,
    offer: Value,
}

struct Card {
    paid_cents: i64,
    purchased_minutes: u16,
    max_minutes: u16,
}

struct Cutoff {
    cutoff_at: PrimitiveDateTime,
    reason: String,
    electric_cents: Option<i64>,
    service_cents: Option<i64>,
}

/// 在计费任务锁中读取计价来源。人工核实也持有同一任务锁，退款阶段会再次核对来源。
pub(super) async fn read(tx: &mut Transaction<'_, MySql>, order_id: u64) -> Result<Source, Error> {
    let mut source = read_original(tx, order_id).await?;
    if source.final_fee.is_none() {
        apply_meter_review(tx, &mut source).await?;
    }
    Ok(source)
}

pub(super) async fn read_original(
    tx: &mut Transaction<'_, MySql>,
    order_id: u64,
) -> Result<Source, Error> {
    let order = sqlx::query(
        "SELECT order_no, user_id, CAST(business_status AS CHAR) AS business_status, started_at, ended_at \
         FROM charge_order WHERE id = ? AND ended_at IS NOT NULL AND deleted_at IS NULL LIMIT 1",
    )
    .bind(order_id)
    .try_map(|row: sqlx::mysql::MySqlRow| {
        Ok(Order {
            order_no: row.try_get("order_no")?,
            user_id: row.try_get("user_id")?,
            business_status: row.try_get("business_status")?,
            started_at: row.try_get("started_at")?,
            ended_at: row.try_get("ended_at")?,
        })
    })
    .fetch_one(&mut **tx)
    .await?;
    if order.business_status != "completed" {
        return Err(Error::Conflict);
    }
    let started_at = order.started_at.ok_or(Error::Conflict)?.assume_utc();
    let Json(snapshot): Json<Snapshot> = sqlx::query_scalar(
        "SELECT pricing_snapshot FROM charge_order_pricing WHERE charge_order_id = ?",
    )
    .bind(order_id)
    .fetch_one(&mut **tx)
    .await?;
    let rule: Rule = serde_json::from_value(snapshot.rule.clone())?;
    if rule.spec.scheme.is_none() || !snapshot.offer.is_object() {
        return Err(Error::Conflict);
    }
    let Json(meter): Json<EndMeter> =
        sqlx::query_scalar("SELECT meter_json FROM charge_end_receipt WHERE charge_order_id = ?")
            .bind(order_id)
            .fetch_one(&mut **tx)
            .await?;
    if meter.ended_at != order.ended_at.assume_utc() {
        return Err(Error::Conflict);
    }
    let mut source = Source {
        final_fee: None,
        review_id: String::new(),
        charge_order_id: order_id,
        order_no: order.order_no,
        user_id: order.user_id,
        rule: snapshot.rule,
        offer: snapshot.offer,
        meter: Meter {
            review_required: false,
            started_at,
            ended_at: meter.ended_at,
            charged_wh: meter.charged_wh,
            charged_seconds: meter.charged_seconds,
            segments: meter.segments,
        },
    };
    let mut offer: Offer = serde_json::from_value(source.offer.clone())?;
    if let Some(card) = sqlx::query(
        "SELECT paid_cents, purchased_minutes, max_minutes FROM card_charge WHERE charge_order_id = ?",
    ).bind(order_id).try_map(|row: sqlx::mysql::MySqlRow| Ok(Card {
        paid_cents: row.try_get("paid_cents")?,
        purchased_minutes: row.try_get("purchased_minutes")?,
        max_minutes: row.try_get("max_minutes")?,
    })).fetch_optional(&mut **tx).await?
    {
        reconcile_card(tx, order_id, &card, &offer).await?;
        source.offer["purchase_count"] = json!(card.paid_cents / offer.price_cents);
        source.offer["price_cents"] = json!(card.paid_cents);
        source.offer["duration_minutes"] = json!(card.purchased_minutes);
        offer.price_cents = card.paid_cents;
    }
    apply_cutoff(tx, &rule, &offer, &mut source).await?;
    let manual: Option<(String, i64, i64)> = sqlx::query_as(
        "SELECT request_id, electric_cents, service_cents FROM charge_manual_settlement WHERE charge_order_id = ?",
    ).bind(order_id).fetch_optional(&mut **tx).await?;
    if let Some((request_id, electric, service)) = manual {
        source.final_fee = Some(Fee::split(electric, service).map_err(|_| Error::Conflict)?);
        source.review_id = request_id;
    }
    Ok(source)
}

async fn reconcile_card(
    tx: &mut Transaction<'_, MySql>,
    order: u64,
    card: &Card,
    offer: &Offer,
) -> Result<(), Error> {
    if !offer.valid()
        || !offer.server_duration
        || card.paid_cents <= 0
        || card.paid_cents % offer.price_cents != 0
        || card.paid_cents / offer.price_cents > i64::from(u16::MAX)
        || card.purchased_minutes > card.max_minutes
    {
        return Err(Error::Conflict);
    }
    let pending: bool = sqlx::query_scalar(
        "SELECT EXISTS (SELECT 1 FROM card_operation WHERE charge_order_id = ? AND status = 'confirming')",
    ).bind(order).fetch_one(&mut **tx).await?;
    if pending {
        return Err(Error::PendingCard);
    }
    Ok(())
}

async fn apply_cutoff(
    tx: &mut Transaction<'_, MySql>,
    rule: &Rule,
    offer: &Offer,
    source: &mut Source,
) -> Result<(), Error> {
    let saved = sqlx::query(
        "SELECT cutoff_at, CAST(reason AS CHAR) AS reason, electric_cents, service_cents \
         FROM charge_billing_cutoff WHERE charge_order_id = ?",
    )
    .bind(source.charge_order_id)
    .try_map(|row: sqlx::mysql::MySqlRow| {
        Ok(Cutoff {
            cutoff_at: row.try_get("cutoff_at")?,
            reason: row.try_get("reason")?,
            electric_cents: row.try_get("electric_cents")?,
            service_cents: row.try_get("service_cents")?,
        })
    })
    .fetch_optional(&mut **tx)
    .await?;
    let mut cutoff = saved.as_ref().map(|value| value.cutoff_at.assume_utc());
    if offer.mode == "amount"
        && let Some(time) = &rule.spec.time_charge
    {
        let max = source
            .meter
            .started_at
            .checked_add(Duration::minutes(i64::from(time.max_minutes)))
            .ok_or(Error::Conflict)?;
        cutoff = Some(cutoff.map_or(max, |at| at.min(max)));
    }
    if let Some(at) = cutoff {
        if pricing::cutoff(rule.spec.mode, &mut source.meter, at).is_err() {
            source.meter.review_required = true;
        }
        if offer.mode == "amount"
            && let Some(saved) = saved
            && saved.reason == "budget_exhausted"
            && let (Some(electric), Some(service)) = (saved.electric_cents, saved.service_cents)
        {
            let fee = Fee::split(electric, service).map_err(|_| Error::Conflict)?;
            if fee.total_cents != offer.price_cents {
                return Err(Error::Conflict);
            }
            source.final_fee = Some(fee);
            source.review_id = format!(
                "budget:{}",
                at.format(&Rfc3339).map_err(|_| Error::Conflict)?
            );
        }
    }
    Ok(())
}

async fn apply_meter_review(
    tx: &mut Transaction<'_, MySql>,
    source: &mut Source,
) -> Result<(), Error> {
    let review: Option<(Json<Value>, Json<Value>)> = sqlx::query_as(
        "SELECT original_json, corrected_json FROM charge_meter_review \
         WHERE charge_order_id = ? AND status = 'approved' ORDER BY id DESC LIMIT 1",
    )
    .bind(source.charge_order_id)
    .fetch_optional(&mut **tx)
    .await?;
    if let Some((Json(original), Json(corrected))) = review {
        if original != serde_json::to_value(&source)? {
            return Err(Error::Conflict);
        }
        let meter: Meter = serde_json::from_value(corrected["meter"].clone())?;
        source.meter.segments = meter.segments;
        if corrected != serde_json::to_value(source)? {
            return Err(Error::Conflict);
        }
    }
    Ok(())
}
