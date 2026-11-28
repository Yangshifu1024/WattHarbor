//! 扫描已批准的渠道退款。渠道确认前保留原编号与资金预占。

mod provider;
mod repo;

use std::time::Duration;

use anyhow::{Context, Result};
use axum::{
    Extension, Router, extract::State, http::StatusCode, middleware, response::Response,
    routing::post,
};
use backend_infra::http::{RequestId, authenticate, respond, token_digest};
use serde_json::json;
use sqlx::MySqlPool;
use tokio::time::{Instant, MissedTickBehavior, interval, timeout, timeout_at};
use tokio_util::sync::CancellationToken;

use provider::Provider;

pub use provider::{Mode, WechatConfig};

#[derive(Clone)]
pub struct Refunds {
    pool: MySqlPool,
    provider: Option<Provider>,
}

impl Refunds {
    pub async fn new(
        pool: MySqlPool,
        mode: Mode,
        app: Option<&str>,
        wechat: WechatConfig,
    ) -> Result<Self> {
        Ok(Self {
            pool,
            provider: mode.provider(app, wechat).await?,
        })
    }

    pub fn router(&self, token: &str) -> Router {
        Router::new()
            .route("/api/v1/internal/refunds/dispatch", post(dispatch))
            .route_layer(middleware::from_fn_with_state(
                token_digest(token),
                authenticate,
            ))
            .with_state(self.clone())
    }

    pub fn enabled(&self) -> bool {
        self.provider.is_some()
    }

    /// 渠道执行独立于 Gateway，取消后未确认的退款按已持久化的退避恢复。
    pub async fn run(self, stop: CancellationToken) -> Result<()> {
        let mut timer = interval(Duration::from_secs(1));
        timer.set_missed_tick_behavior(MissedTickBehavior::Skip);
        loop {
            tokio::select! {
                biased;
                _ = stop.cancelled() => return Ok(()),
                _ = timer.tick() => {}
            }
            tokio::select! {
                biased;
                _ = stop.cancelled() => return Ok(()),
                (_, result) = self.batch() => {
                    if let Err(error) = result {
                        tracing::warn!(%error, "退款批次等待重试");
                    }
                }
            }
        }
    }

    async fn batch(&self) -> (usize, Result<()>) {
        let Some(provider) = &self.provider else {
            return (0, Ok(()));
        };
        let deadline = Instant::now() + Duration::from_secs(20);
        let ids = match timeout_at(deadline, repo::due(&self.pool)).await {
            Ok(Ok(ids)) => ids,
            Ok(Err(error)) => return (0, Err(error).context("读取待执行退款")),
            Err(error) => return (0, Err(error).context("读取待执行退款超时")),
        };
        let mut completed = 0;
        let mut first = None;
        for id in ids {
            match timeout_at(deadline, self.execute(provider, id)).await {
                Ok(Ok(processed)) => completed += usize::from(processed),
                Ok(Err(error)) => {
                    first.get_or_insert(error);
                }
                Err(error) => {
                    first.get_or_insert_with(|| anyhow::Error::new(error).context("退款批次超时"));
                    break;
                }
            }
        }
        (completed, first.map_or(Ok(()), Err))
    }

    async fn execute(&self, provider: &Provider, id: u64) -> Result<bool> {
        let claim = match repo::claim(&self.pool, id, provider.name()).await {
            Ok(Some(claim)) => claim,
            Ok(None) => return Ok(false),
            Err(repo::Error::Storage(sqlx::Error::RowNotFound)) => {
                repo::missing_reference(&self.pool, id).await?;
                anyhow::bail!("退款依赖的支付单或钱包记录已不存在");
            }
            Err(error) => return Err(error.into()),
        };
        let attempt = timeout(Duration::from_secs(10), async {
            let receipt = provider.query(&claim.request).await?;
            if let Some(receipt) = receipt {
                return Ok(receipt);
            }
            // 查询明确找不到原单时才允许创建。费用闸门不阻碍已存在的渠道单据对账。
            if let Err(error) = repo::require_settlement(&self.pool, &claim.refund).await {
                return Err(ChannelError::Gate(error));
            }
            Ok(provider.create(&claim.request).await?)
        })
        .await;
        match attempt {
            Ok(Ok(receipt)) => {
                repo::apply(&self.pool, &claim, &receipt).await?;
                Ok(true)
            }
            Ok(Err(ChannelError::Gate(error))) => Err(error.into()),
            Ok(Err(ChannelError::Provider(error))) => {
                repo::unknown(&self.pool, id).await?;
                Err(error)
            }
            Err(error) => {
                repo::unknown(&self.pool, id).await?;
                Err(error).context("渠道结果未知，等待原单查询")
            }
        }
    }
}

enum ChannelError {
    Gate(repo::Error),
    Provider(anyhow::Error),
}

impl From<anyhow::Error> for ChannelError {
    fn from(error: anyhow::Error) -> Self {
        Self::Provider(error)
    }
}

async fn dispatch(State(refunds): State<Refunds>, Extension(id): Extension<RequestId>) -> Response {
    let (processed, result) = refunds.batch().await;
    match result {
        Ok(()) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({
                "processed":processed, "enabled": refunds.enabled()
            }),
        ),
        Err(error) => {
            tracing::warn!(%error, "退款批次等待重试");
            respond(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "refund dispatch incomplete; retry scheduled",
                json!({"processed":processed}),
            )
        }
    }
}
