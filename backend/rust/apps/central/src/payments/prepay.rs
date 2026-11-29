//! 在支付事务提交后请求渠道，并以支付单主键冻结首次响应。

use sqlx::{MySqlPool, types::Json};

use crate::payment_channel::{PrepayParams, PrepayRequest, Provider};

#[derive(Debug, thiserror::Error)]
pub(super) enum Error {
    #[error("支付渠道未配置")]
    Disabled,
    #[error("预支付渠道暂不可用")]
    Channel(#[source] anyhow::Error),
    #[error("预支付参数存储失败")]
    Storage(#[from] sqlx::Error),
    #[error("已保存的预支付参数与支付渠道不一致")]
    Conflict,
}

pub(super) async fn prepare(
    pool: &MySqlPool,
    provider: Option<&Provider>,
    payment: u64,
    request: &PrepayRequest<'_>,
) -> Result<PrepayParams, Error> {
    let provider = provider.ok_or(Error::Disabled)?;
    if let Some(saved) = saved(pool, payment).await? {
        return check(saved, provider);
    }
    let generated = match provider.prepay(request).await {
        Ok(params) => params,
        Err(error) => {
            // 两实例并发请求同一商户单号时，先读取另一实例已经冻结的结果。
            if let Some(saved) = saved(pool, payment).await? {
                return check(saved, provider);
            }
            return Err(Error::Channel(error));
        }
    };
    check_params(&generated, provider)?;
    sqlx::query(
        "INSERT INTO charge_prepay (payment_order_id, params_json, prepay_id) VALUES (?, ?, ?) \
         ON DUPLICATE KEY UPDATE payment_order_id = payment_order_id",
    )
    .bind(payment)
    .bind(Json(&generated))
    .bind(&generated.prepay_id)
    .execute(pool)
    .await?;
    check(
        saved(pool, payment).await?.ok_or(Error::Conflict)?,
        provider,
    )
}

async fn saved(pool: &MySqlPool, payment: u64) -> Result<Option<PrepayParams>, sqlx::Error> {
    let data: Option<Json<PrepayParams>> =
        sqlx::query_scalar("SELECT params_json FROM charge_prepay WHERE payment_order_id = ?")
            .bind(payment)
            .fetch_optional(pool)
            .await?;
    Ok(data.map(|Json(params)| params))
}

fn check(params: PrepayParams, provider: &Provider) -> Result<PrepayParams, Error> {
    check_params(&params, provider)?;
    Ok(params)
}

fn check_params(params: &PrepayParams, provider: &Provider) -> Result<(), Error> {
    if params.prepay_id.is_empty()
        || params.prepay_id.len() > 128
        || !matches!(params.provider.as_str(), "simulation" | "wechat_direct")
        || provider.name() != params.provider
    {
        return Err(Error::Conflict);
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn disabled_channel_rejects_before_loading_saved_parameters() {
        let db = sqlx::mysql::MySqlPoolOptions::new()
            .connect_lazy("mysql://localhost/fixture")
            .unwrap();
        db.close().await;
        let request = PrepayRequest {
            order_no: "fixture",
            openid: "fixture",
            cents: 100,
            expires_at: time::OffsetDateTime::now_utc(),
        };
        assert!(matches!(
            prepare(&db, None, 1, &request).await,
            Err(Error::Disabled)
        ));
        let params = PrepayParams {
            prepay_id: "fixture".into(),
            provider: "wechat_direct".into(),
            ..Default::default()
        };
        assert!(matches!(
            check_params(&params, &Provider::Simulation),
            Err(Error::Conflict)
        ));
    }
}
