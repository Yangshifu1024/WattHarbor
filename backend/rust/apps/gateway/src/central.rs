//! 内部 Central 授权客户端，按原订单路径读取授权结果。

use std::time::Duration;

use anyhow::{Context, Result, ensure};
use reqwest::{StatusCode, Url, header::HeaderValue};
use serde::{Deserialize, de::DeserializeOwned};

/// 共享的授权客户端。连接、响应超时与凭据均按内部服务配置。
#[derive(Clone)]
pub struct Client {
    http: reqwest::Client,
    base: Url,
    token: HeaderValue,
}

#[derive(Deserialize)]
struct Reply<T> {
    code: i64,
    data: Option<T>,
}

impl Client {
    /// 只接受 HTTP(S) 根地址，避免把内部服务令牌发送到重定向目的地。
    pub fn new(base: &str, token: &str) -> Result<Self> {
        let base = Url::parse(base).map_err(|_| anyhow::anyhow!("Central 内部地址格式错误"))?;
        ensure!(
            matches!(base.scheme(), "http" | "https")
                && base.host().is_some()
                && base.username().is_empty()
                && base.password().is_none()
                && base.query().is_none()
                && base.fragment().is_none()
                && base.path() == "/",
            "Central 内部地址必须为 HTTP(S) 根地址"
        );
        let mut token = HeaderValue::from_str(token)
            .map_err(|_| anyhow::anyhow!("服务令牌不是有效的请求头"))?;
        token.set_sensitive(true);
        let http = reqwest::Client::builder()
            .connect_timeout(Duration::from_secs(3))
            .timeout(Duration::from_secs(10))
            .no_proxy()
            .redirect(reqwest::redirect::Policy::none())
            .retry(reqwest::retry::never())
            .build()?;
        Ok(Self { http, base, token })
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
        let mut url = self.base.clone();
        url.path_segments_mut()
            .expect("已校验的 Central 根地址")
            .pop_if_empty()
            .extend(["api", "v1", "internal", "charge-orders", order, action]);
        if let Some(user_id) = user_id {
            url.query_pairs_mut()
                .append_pair("user_id", &user_id.to_string());
        }
        let response = self
            .http
            .get(url)
            .header("x-service-token", self.token.clone())
            .send()
            .await
            .map_err(|error| error.without_url())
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
            .map_err(|error| error.without_url())
            .context("无法解码 Central 授权响应")?;
        Ok(if result.code == 0 { result.data } else { None })
    }
}
