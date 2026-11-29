//! 内部 Central 授权客户端，按原订单路径读取授权结果。

use anyhow::{Context, Result, ensure};
use backend_infra::service_client;
use reqwest::{Method, StatusCode};
use serde::{Deserialize, de::DeserializeOwned};

/// 共享的授权客户端。连接、响应超时与凭据均按内部服务配置。
#[derive(Clone)]
pub struct Client(service_client::Client);

#[derive(Deserialize)]
struct Reply<T> {
    code: i64,
    data: Option<T>,
}

impl Client {
    pub fn new(base: &str, token: &str) -> Result<Self> {
        Ok(Self(
            service_client::Client::new(base, token).context("装配 Central 授权客户端")?,
        ))
    }

    /// 访问已配置的授权接口。授权被拒绝返回空，网络、协议或其他非成功状态返回依赖错误。
    pub async fn authorization<T: DeserializeOwned>(
        &self,
        order: &str,
        action: &str,
        user_id: Option<u64>,
    ) -> Result<Option<T>> {
        if order.is_empty() || order.len() > 64 || order.contains(['/', '?', '#']) {
            return Ok(None);
        }
        let mut request = self.0.request(
            Method::GET,
            &["api", "v1", "internal", "charge-orders", order, action],
        );
        if let Some(user_id) = user_id {
            request = request.query(&[("user_id", user_id.to_string())]);
        }
        let response = service_client::Client::send(request)
            .await
            .context("Central 授权请求失败")?;
        if matches!(
            response.status(),
            StatusCode::NOT_FOUND | StatusCode::CONFLICT
        ) {
            return Ok(None);
        }
        ensure!(
            response.status().is_success(),
            "Central 授权返回 HTTP {}",
            response.status()
        );
        let result: Reply<T> = response
            .json()
            .await
            .map_err(reqwest::Error::without_url)
            .context("无法解码 Central 授权响应")?;
        Ok(if result.code == 0 { result.data } else { None })
    }
}
