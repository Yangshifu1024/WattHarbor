//! 微信与模拟支付渠道。报文验证与资金事务分离。

mod wechat;

use std::sync::Arc;

use anyhow::{Result, ensure};
use clap::ValueEnum;
use reqwest::header::HeaderMap;
use serde::{Deserialize, Serialize};
use time::OffsetDateTime;

pub use wechat::Config as WechatConfig;
use wechat::Wechat;

#[derive(Clone, Copy, ValueEnum)]
pub enum Mode {
    Disabled,
    Simulation,
    #[value(name = "wechat_direct")]
    WechatDirect,
}

#[derive(Clone)]
pub(crate) enum Provider {
    Simulation,
    WechatDirect(Arc<Wechat>),
}

/// 一次领取固定同一商户号、退款号、渠道交易号和人民币分。
#[derive(Clone, PartialEq, Eq)]
pub(crate) struct Request {
    pub refund_no: String,
    pub merchant_order_no: String,
    pub transaction_id: String,
    pub total_cents: i64,
    pub refund_cents: i64,
}

pub(crate) struct Receipt {
    pub original: Request,
    pub refund_id: String,
    pub status: String,
    pub success_at: Option<OffsetDateTime>,
}

/// 只有完成渠道验签和核对后才能构造；模拟模式以已保存的支付意图为依据。
pub(crate) struct VerifiedPayment {
    pub provider: &'static str,
    pub merchant: String,
    pub app: String,
    pub order_no: String,
    pub transaction: String,
    pub openid: String,
    pub cents: i64,
    pub at: OffsetDateTime,
}

/// 预支付的单号、应付分值和有效期以数据库已提交的申请为准。
pub(crate) struct PrepayRequest<'a> {
    pub order_no: &'a str,
    pub openid: &'a str,
    pub cents: i64,
    pub expires_at: OffsetDateTime,
}

/// 沿用小程序前端与 Go 已存预付参数的字段名。
#[derive(Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
pub(crate) struct PrepayParams {
    pub provider: String,
    #[serde(rename = "prepay_id")]
    pub prepay_id: String,
    pub app_id: String,
    pub time_stamp: String,
    pub nonce_str: String,
    pub package: String,
    pub sign_type: String,
    pub pay_sign: String,
}

impl Mode {
    pub(crate) async fn provider(
        self,
        app: Option<&str>,
        wechat: WechatConfig,
    ) -> Result<Option<Provider>> {
        Ok(match self {
            Self::Disabled => None,
            Self::Simulation => Some(Provider::Simulation),
            Self::WechatDirect => Some(Provider::WechatDirect(Arc::new(
                Wechat::open(app, wechat).await?,
            ))),
        })
    }
}

impl Provider {
    pub(crate) fn name(&self) -> &'static str {
        match self {
            Self::Simulation => "simulation",
            Self::WechatDirect(_) => "wechat_direct",
        }
    }

    pub(crate) async fn prepay(&self, request: &PrepayRequest<'_>) -> Result<PrepayParams> {
        match self {
            Self::WechatDirect(wechat) => wechat.prepay(request).await,
            Self::Simulation => {
                let valid_order = request.order_no.strip_prefix("PAY").is_some_and(|rest| {
                    !rest.is_empty() && rest.bytes().all(|byte| byte.is_ascii_alphanumeric())
                }) || request.order_no.strip_prefix('P').is_some_and(|rest| {
                    (5..=19).contains(&rest.len())
                        && !rest.starts_with('0')
                        && rest.bytes().all(|byte| byte.is_ascii_digit())
                });
                ensure!(
                    valid_order && !request.openid.is_empty() && request.cents > 0,
                    "模拟预支付参数无效"
                );
                Ok(PrepayParams {
                    provider: "simulation".into(),
                    prepay_id: format!("SIM{}", request.order_no),
                    ..PrepayParams::default()
                })
            }
        }
    }

    pub(crate) async fn verify_payment(
        &self,
        headers: &HeaderMap,
        body: &[u8],
    ) -> Result<VerifiedPayment> {
        match self {
            Self::WechatDirect(wechat) => wechat.verify_payment(headers, body).await,
            Self::Simulation => anyhow::bail!("当前支付渠道不接受微信通知"),
        }
    }

    /// 明确缺单才返回空，其他错误保留在途状态。
    pub(crate) async fn query(&self, request: &Request) -> Result<Option<Receipt>> {
        match self {
            Self::Simulation => Ok(None),
            Self::WechatDirect(wechat) => wechat.query(request).await,
        }
    }

    pub(crate) async fn create(&self, request: &Request) -> Result<Receipt> {
        match self {
            Self::Simulation => {
                ensure!(
                    !request.refund_no.is_empty()
                        && request.transaction_id.starts_with("SIM")
                        && request.total_cents > 0
                        && (1..=request.total_cents).contains(&request.refund_cents),
                    "模拟渠道拒绝无效或真实渠道退款"
                );
                Ok(Receipt {
                    original: request.clone(),
                    refund_id: format!("SIMRF{}", request.refund_no),
                    status: "SUCCESS".into(),
                    success_at: Some(OffsetDateTime::now_utc()),
                })
            }
            Self::WechatDirect(wechat) => wechat.create(request).await,
        }
    }
}
