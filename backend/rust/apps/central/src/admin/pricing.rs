//! 后台计费方案与发布接口。

mod preview;
mod publication;
mod templates;

use axum::{Router, http::StatusCode, response::Response};
use backend_infra::http::{RequestId, respond};
use serde_json::Value;

use super::Service;

pub(super) fn routes() -> Router<Service> {
    templates::routes()
        .merge(publication::routes())
        .merge(preview::routes())
}

const CONFLICT: &str = "当前记录状态不允许此操作，请刷新后重试";

enum Error {
    Conflict,
    Rejected(String),
    Scope(&'static str),
    Unavailable,
    Storage(sqlx::Error),
    Auth(super::Error),
}

impl From<sqlx::Error> for Error {
    fn from(cause: sqlx::Error) -> Self {
        Self::Storage(cause)
    }
}

impl From<super::Error> for Error {
    fn from(cause: super::Error) -> Self {
        match cause {
            super::Error::Database(cause) => Self::Storage(cause),
            cause => Self::Auth(cause),
        }
    }
}

fn error_response(id: &RequestId, cause: Error) -> Response {
    let (status, code, message) = match cause {
        Error::Conflict => (StatusCode::CONFLICT, 2009, CONFLICT),
        Error::Rejected(message) => {
            return respond(
                id,
                StatusCode::CONFLICT,
                2009,
                &format!("{CONFLICT}: {message}"),
                Value::Null,
            );
        }
        Error::Scope(message) => (StatusCode::FORBIDDEN, 1003, message),
        Error::Unavailable => (
            StatusCode::SERVICE_UNAVAILABLE,
            5003,
            "数据暂时无法读取或保存，请稍后重试",
        ),
        Error::Auth(cause) => return super::failure(id, cause),
        Error::Storage(sqlx::Error::RowNotFound) => {
            (StatusCode::NOT_FOUND, 1004, "记录不存在或已删除")
        }
        Error::Storage(cause) => {
            tracing::warn!(%cause, "后台计费资料不可读或未保存");
            (
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法读取或保存，请稍后重试",
            )
        }
    };
    respond(id, status, code, message, Value::Null)
}

/// 后台按既有 JSON 契约拒绝未知方案字段，历史库表读取仍允许兼容扩展。
#[derive(Default, serde::Serialize)]
#[serde(transparent)]
struct SchemeInput(crate::charging::pricing::Scheme);

impl<'de> serde::Deserialize<'de> for SchemeInput {
    fn deserialize<D: serde::Deserializer<'de>>(decoder: D) -> Result<Self, D::Error> {
        let mut value = Value::deserialize(decoder)?;
        if value.is_null() {
            return Ok(Self::default());
        }
        let valid = fields(
            &value,
            &[
                "name", "remark", "amount", "energy", "packages", "policy", "stop", "card",
                "display",
            ],
        ) && fields(&value["amount"], &["algorithm", "periods"])
            && elements(&value["amount"]["periods"], |period| {
                fields(
                    period,
                    &["end_minute", "electric_cents", "service_cents", "tiers"],
                ) && elements(&period["tiers"], |tier| {
                    fields(tier, &["max_watts", "electric_cents", "service_cents"])
                })
            })
            && fields(&value["energy"], &["electric_cents", "service_cents"])
            && elements(&value["packages"], |package| {
                fields(
                    package,
                    &["id", "name", "mode", "price_cents", "minutes", "kwh"],
                )
            })
            && fields(
                &value["policy"],
                &[
                    "free_minutes",
                    "min_electric_cents",
                    "max_minutes",
                    "loss_rate_bp",
                    "channel_bp",
                ],
            )
            && fields(
                &value["stop"],
                &[
                    "stop_when_full",
                    "max_minutes",
                    "float_power_deci_watts",
                    "float_seconds",
                ],
            )
            && fields(&value["card"], &["package_id", "max_minutes"])
            && fields(
                &value["display"],
                &[
                    "show_energy",
                    "show_power",
                    "show_tariff",
                    "show_fee_split",
                    "fee_split_inline",
                    "show_fee_on_end",
                    "show_method",
                    "show_rule",
                    "hide_unit",
                ],
            );
        if !valid {
            return Err(serde::de::Error::custom("计费方案包含未知字段"));
        }
        let object = value
            .as_object_mut()
            .ok_or_else(|| serde::de::Error::custom("计费方案须为对象"))?;
        // Go 对标量和结构的 null 采用零值，对可选的金额和电量配置保留空值。
        defaults(object);
        serde_json::from_value(value)
            .map(Self)
            .map_err(serde::de::Error::custom)
    }
}

fn defaults(object: &mut serde_json::Map<String, Value>) {
    object.retain(|_, value| !value.is_null());
    for value in object.values_mut() {
        if let Some(object) = value.as_object_mut() {
            defaults(object);
        } else if let Some(items) = value.as_array_mut() {
            for item in items {
                if let Some(object) = item.as_object_mut() {
                    defaults(object);
                }
            }
        }
    }
}

fn fields(value: &Value, allowed: &[&str]) -> bool {
    value
        .as_object()
        .is_none_or(|object| object.keys().all(|key| allowed.contains(&key.as_str())))
}

fn elements(value: &Value, matches: impl Fn(&Value) -> bool) -> bool {
    value
        .as_array()
        .is_none_or(|items| items.iter().all(matches))
}

/// 保留历史方案的 nil 套餐序列，跳过无法解析或缺少完整方案的模板。
fn scheme_view(mut spec: Value) -> Option<Value> {
    let raw = spec.get_mut("scheme")?.as_object_mut()?;
    let nil_packages = raw.get("packages").is_none_or(Value::is_null);
    defaults(raw);
    let scheme = serde_json::from_value::<crate::charging::pricing::RuleSpec>(spec)
        .ok()?
        .scheme?;
    let mut value = serde_json::to_value(scheme).ok()?;
    if nil_packages {
        value["packages"] = Value::Null;
    }
    Some(value)
}
