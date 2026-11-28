//! 渠道退款查询和创建接口。资金入账由已校验的业务事务负责。

use anyhow::{Result, ensure};
use clap::ValueEnum;
use time::OffsetDateTime;

#[derive(Clone, Copy, ValueEnum)]
pub enum Mode {
    Disabled,
    Simulation,
}

#[derive(Clone)]
pub(super) enum Provider {
    Simulation,
}

/// 一次领取固定同一商户号、退款号、渠道交易号和人民币分。
#[derive(Clone, PartialEq, Eq)]
pub(super) struct Request {
    pub refund_no: String,
    pub merchant_order_no: String,
    pub transaction_id: String,
    pub total_cents: i64,
    pub refund_cents: i64,
}

pub(super) struct Receipt {
    pub original: Request,
    pub refund_id: String,
    pub status: String,
    pub success_at: Option<OffsetDateTime>,
}

impl Mode {
    pub(super) fn provider(self) -> Option<Provider> {
        match self {
            Self::Disabled => None,
            Self::Simulation => Some(Provider::Simulation),
        }
    }
}

impl Provider {
    pub(super) fn name(&self) -> &'static str {
        match self {
            Self::Simulation => "simulation",
        }
    }

    /// 明确缺单才返回空，其他错误保留在途状态。
    pub(super) async fn query(&self, _request: &Request) -> Result<Option<Receipt>> {
        match self {
            Self::Simulation => Ok(None),
        }
    }

    pub(super) async fn create(&self, request: &Request) -> Result<Receipt> {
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
        }
    }
}
