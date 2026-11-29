//! 微信小程序登录和手机号授权客户端。

use std::time::{Duration, Instant};

use anyhow::{Context, Result, ensure};
use reqwest::{RequestBuilder, Url};
use serde::{Deserialize, de::DeserializeOwned};
use serde_json::json;
use tokio::sync::Mutex;

pub(super) struct Client {
    http: reqwest::Client,
    origin: Url,
    app_id: String,
    secret: String,
    access: Mutex<Option<Access>>,
}

struct Access {
    token: String,
    refresh_after: Instant,
}

pub(super) struct Identity {
    pub openid: String,
    pub unionid: Option<String>,
}

impl Client {
    pub(super) fn new(app_id: String, secret: String) -> Result<Self> {
        Ok(Self {
            http: reqwest::Client::builder()
                .connect_timeout(Duration::from_secs(3))
                .timeout(Duration::from_secs(5))
                .redirect(reqwest::redirect::Policy::none())
                .retry(reqwest::retry::never())
                .build()
                .context("装配微信小程序客户端")?,
            origin: Url::parse("https://api.weixin.qq.com/")?,
            app_id,
            secret,
            access: Mutex::default(),
        })
    }

    /// 微信 code 一次失效，交换只发送一次，错误不暴露含凭据的请求 URL。
    pub(super) async fn exchange(&self, code: &str) -> Result<Identity> {
        #[derive(Deserialize)]
        struct Reply {
            #[serde(default)]
            openid: String,
            unionid: Option<String>,
            #[serde(default)]
            errcode: i64,
        }
        let request = self
            .http
            .get(self.origin.join("sns/jscode2session")?)
            .query(&[
                ("appid", self.app_id.as_str()),
                ("secret", self.secret.as_str()),
                ("js_code", code),
                ("grant_type", "authorization_code"),
            ]);
        let reply: Reply = send_json(request).await?;
        ensure!(
            reply.errcode == 0 && !reply.openid.is_empty(),
            "微信未返回用户身份"
        );
        Ok(Identity {
            openid: reply.openid,
            unionid: reply.unionid,
        })
    }

    /// 手机号仅取微信的 purePhoneNumber；渠道拒绝时要求客户端重新授权，避免重放原 code。
    pub(super) async fn exchange_phone(&self, code: &str) -> Result<String> {
        #[derive(Deserialize)]
        struct PhoneInfo {
            #[serde(rename = "purePhoneNumber")]
            pure_phone_number: String,
        }
        #[derive(Deserialize)]
        struct Reply {
            #[serde(default)]
            errcode: i64,
            phone_info: Option<PhoneInfo>,
        }
        let token = self.access_token().await?;
        let request = self
            .http
            .post(self.origin.join("wxa/business/getuserphonenumber")?)
            .query(&[("access_token", &token)])
            .json(&json!({"code":code}));
        let reply: Reply = send_json(request).await?;
        if matches!(reply.errcode, 40001 | 42001) {
            let mut access = self.access.lock().await;
            if access.as_ref().is_some_and(|access| access.token == token) {
                *access = None;
            }
        }
        ensure!(reply.errcode == 0, "微信拒绝手机号授权");
        Ok(reply
            .phone_info
            .context("微信缺少授权手机号")?
            .pure_phone_number)
    }

    /// 使用与 Go 相同的稳定版访问凭据，锁内刷新以避免并发授权重复获取。
    async fn access_token(&self) -> Result<String> {
        #[derive(Deserialize)]
        struct Reply {
            #[serde(default)]
            access_token: String,
            #[serde(default)]
            expires_in: u64,
            #[serde(default)]
            errcode: i64,
        }
        let mut cached = self.access.lock().await;
        let now = Instant::now();
        if let Some(access) = cached.as_ref().filter(|access| access.refresh_after > now) {
            return Ok(access.token.clone());
        }
        let request = self.http.post(self.origin.join("cgi-bin/stable_token")?).json(&json!({
            "appid": self.app_id, "secret": self.secret, "grant_type": "client_credential", "force_refresh": false,
        }));
        let reply: Reply = send_json(request).await?;
        ensure!(
            reply.errcode == 0 && !reply.access_token.is_empty() && reply.expires_in > 0,
            "微信未返回有效访问凭据"
        );
        let refresh_after = now
            .checked_add(Duration::from_secs(reply.expires_in / 2))
            .context("微信访问凭据有效期无效")?;
        *cached = Some(Access {
            token: reply.access_token.clone(),
            refresh_after,
        });
        Ok(reply.access_token)
    }
}

/// 渠道 URL 可能携带凭据，统一在错误离开客户端前移除。
async fn send_json<T: DeserializeOwned>(request: RequestBuilder) -> reqwest::Result<T> {
    request
        .send()
        .await
        .map_err(reqwest::Error::without_url)?
        .error_for_status()
        .map_err(reqwest::Error::without_url)?
        .json()
        .await
        .map_err(reqwest::Error::without_url)
}

#[cfg(test)]
mod tests {
    use std::sync::{
        Arc,
        atomic::{AtomicUsize, Ordering},
    };

    use axum::{
        Json, Router,
        extract::{RawQuery, State},
        routing::{get, post},
    };
    use serde_json::Value;
    use tokio::net::TcpListener;

    use super::*;

    #[derive(Default)]
    struct Calls {
        token: AtomicUsize,
        phone: AtomicUsize,
    }

    #[tokio::test]
    async fn wechat_authorization_uses_go_wire_fields_and_does_not_replay_codes() -> Result<()> {
        let calls = Arc::new(Calls::default());
        let routes = Router::new()
            .route("/sns/jscode2session", get(async |RawQuery(query): RawQuery| {
                assert_eq!(query.as_deref(), Some("appid=fixture-app&secret=fixture-secret&js_code=login-code&grant_type=authorization_code"));
                Json(json!({"openid":"test-openid", "unionid":"test-unionid"}))
            }))
            .route("/cgi-bin/stable_token", post(async |State(calls): State<Arc<Calls>>, Json(body): Json<Value>| {
                assert_eq!(body, json!({"appid":"fixture-app", "secret":"fixture-secret", "grant_type":"client_credential", "force_refresh":false}));
                let n = calls.token.fetch_add(1, Ordering::Relaxed) + 1;
                Json(json!({"access_token":format!("test-token-{n}"), "expires_in":7200}))
            }))
            .route("/wxa/business/getuserphonenumber", post(async |State(calls): State<Arc<Calls>>, RawQuery(query): RawQuery, Json(body): Json<Value>| {
                calls.phone.fetch_add(1, Ordering::Relaxed);
                if body["code"] == "expired-code" {
                    assert_eq!(query.as_deref(), Some("access_token=test-token-1"));
                    return Json(json!({"errcode":42001}));
                }
                let expected = if body["code"] == "new-code" { "access_token=test-token-2" } else { "access_token=test-token-1" };
                assert_eq!(query.as_deref(), Some(expected));
                Json(json!({"errcode":0, "phone_info":{"purePhoneNumber":"13900001234","phoneNumber":"+8613900001234"}}))
            }))
            .with_state(calls.clone());
        let listener = TcpListener::bind("127.0.0.1:0").await?;
        let mut client = Client::new("fixture-app".into(), "fixture-secret".into())?;
        client.origin = Url::parse(&format!("http://{}/", listener.local_addr()?))?;
        let stub = tokio::spawn(async move { axum::serve(listener, routes).await });
        let identity = client.exchange("login-code").await?;
        assert_eq!(identity.openid, "test-openid");
        assert_eq!(identity.unionid.as_deref(), Some("test-unionid"));
        let (first, second) = tokio::join!(
            client.exchange_phone("first"),
            client.exchange_phone("second")
        );
        assert_eq!(first?, "13900001234");
        assert_eq!(second?, "13900001234");
        assert_eq!(calls.token.load(Ordering::Relaxed), 1);
        assert!(client.exchange_phone("expired-code").await.is_err());
        assert_eq!(calls.phone.load(Ordering::Relaxed), 3);
        assert_eq!(client.exchange_phone("new-code").await?, "13900001234");
        assert_eq!(calls.token.load(Ordering::Relaxed), 2);
        assert_eq!(calls.phone.load(Ordering::Relaxed), 4);
        stub.abort();
        Ok(())
    }
}
