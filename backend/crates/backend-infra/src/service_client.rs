//! 受控内网 HTTP 客户端，绑定服务令牌和固定源地址。

use std::time::Duration;

use anyhow::{Context, Result, ensure};
use reqwest::{Method, RequestBuilder, Response, StatusCode, Url, header::HeaderValue};
use serde::{Deserialize, de::DeserializeOwned};

#[derive(Clone)]
pub struct Client {
    http: reqwest::Client,
    origin: Url,
    token: HeaderValue,
}

#[derive(Deserialize)]
struct Envelope<T> {
    code: i64,
    data: Option<T>,
}

#[derive(Debug)]
pub struct ResponseTooLarge;

impl std::fmt::Display for ResponseTooLarge {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter.write_str("内部服务响应超长")
    }
}

impl std::error::Error for ResponseTooLarge {}

#[derive(Debug)]
pub struct BusinessError(i64);

impl std::fmt::Display for BusinessError {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(formatter, "内部服务返回业务错误 {}", self.0)
    }
}

impl std::error::Error for BusinessError {}

impl Client {
    /// 仅接受 HTTP(S) 根地址，转发重定向、代理和传输层重试均关闭。
    pub fn new(origin: &str, token: &str) -> Result<Self> {
        let origin = Url::parse(origin).map_err(|_| anyhow::anyhow!("内部服务地址格式错误"))?;
        ensure!(
            matches!(origin.scheme(), "http" | "https")
                && origin.host().is_some()
                && origin.username().is_empty()
                && origin.password().is_none()
                && origin.query().is_none()
                && origin.fragment().is_none()
                && origin.path() == "/",
            "内部服务地址必须为 HTTP(S) 根地址"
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
        Ok(Self {
            http,
            origin,
            token,
        })
    }

    /// 路径按段转义，业务编号无法更改源地址或追加查询字段。
    pub fn request(&self, method: Method, segments: &[&str]) -> RequestBuilder {
        let mut url = self.origin.clone();
        url.path_segments_mut()
            .expect("已校验的内部服务根地址")
            .pop_if_empty()
            .extend(segments.iter().copied());
        self.http
            .request(method, url)
            .header("x-service-token", self.token.clone())
    }

    /// 网络错误去掉请求 URL，避免把订单号或设备信息置于依赖错误中。
    pub async fn send(request: RequestBuilder) -> Result<Response> {
        request
            .send()
            .await
            .map_err(reqwest::Error::without_url)
            .context("内部服务请求失败")
    }

    /// 读取成功 HTTP 响应中的业务数据；错误文案只保留状态及业务码。
    pub async fn json<T: DeserializeOwned>(request: RequestBuilder) -> Result<T> {
        let response = Self::send(request).await?;
        let status = response.status();
        if !status.is_success() {
            anyhow::bail!("内部服务返回 HTTP {status}");
        }
        let envelope: Envelope<T> = response
            .json()
            .await
            .map_err(reqwest::Error::without_url)
            .context("内部服务响应无法解码")?;
        envelope.into_data()
    }

    /// 支持需要单独映射 HTTP 状态的接口，并保留其原有响应体上限。
    pub async fn bounded_json<T: DeserializeOwned>(
        response: Response,
        expected: StatusCode,
        max: usize,
    ) -> Result<T> {
        ensure!(
            response.status() == expected,
            "内部服务返回 HTTP {}",
            response.status()
        );
        Self::bounded_decode::<Envelope<T>>(response, max)
            .await?
            .into_data()
    }

    /// 读取有大小上限的内部 JSON，调用方负责校验可公开的业务状态。
    pub async fn bounded_decode<T: DeserializeOwned>(
        mut response: Response,
        max: usize,
    ) -> Result<T> {
        if response
            .content_length()
            .is_some_and(|bytes| bytes > max as u64)
        {
            return Err(ResponseTooLarge.into());
        }
        let mut body = Vec::new();
        while let Some(chunk) = response
            .chunk()
            .await
            .map_err(reqwest::Error::without_url)?
        {
            if chunk.len() > max - body.len() {
                return Err(ResponseTooLarge.into());
            }
            body.extend_from_slice(&chunk);
        }
        serde_json::from_slice(&body).context("内部服务响应无法解码")
    }

    /// 检查受控内部服务的就绪接口。
    pub async fn ready(&self) -> Result<()> {
        let status = Self::send(self.request(Method::GET, &["health", "ready"]))
            .await?
            .status();
        ensure!(status == StatusCode::OK, "内部服务未就绪，HTTP {status}");
        Ok(())
    }
}

impl<T> Envelope<T> {
    fn into_data(self) -> Result<T> {
        if self.code != 0 {
            return Err(BusinessError(self.code).into());
        }
        self.data.context("内部服务响应缺少 data")
    }
}
