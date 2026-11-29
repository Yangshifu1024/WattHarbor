//! 微信支付 API v3 签名、平台证书轮换与退款。

use std::{
    collections::BTreeMap,
    path::{Path, PathBuf},
    time::Duration,
};

use anyhow::{Context, Result, ensure};
use aws_lc_rs::{
    aead::{AES_256_GCM, Aad, LessSafeKey, Nonce, UnboundKey},
    rand::SystemRandom,
    signature::{RSA_PKCS1_SHA256, RsaKeyPair},
};
use base64::{Engine, engine::general_purpose::STANDARD};
use clap::{
    Args,
    builder::{OsStringValueParser, TypedValueParser},
};
use reqwest::{
    Method, StatusCode, Url,
    header::{HeaderMap, HeaderValue},
};
use rustls_pki_types::{CertificateDer, PrivateKeyDer, pem::PemObject};
use serde::Deserialize;
use serde_json::json;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};
use tokio::{sync::Mutex, time::Instant};
use webpki::EndEntityCert;

use super::{PrepayParams, PrepayRequest, Receipt, Request, VerifiedPayment};

const MAX_PAYLOAD: usize = 1 << 20;
const CLOCK_WINDOW: u64 = 300;
const CERT_REFRESH: Duration = Duration::from_secs(12 * 60 * 60);
const CERT_RETRY: Duration = Duration::from_secs(20);

#[derive(Args)]
#[group(id = "wechat_pay")]
pub struct Config {
    #[arg(long, env = "WECHAT_MCH_ID", hide_env_values = true)]
    merchant: Option<String>,
    #[arg(long, env = "WECHAT_CERT_SERIAL", hide_env_values = true)]
    serial: Option<String>,
    #[arg(long, env = "WECHAT_APIV3_KEY", hide = true, hide_env_values = true)]
    key: Option<String>,
    #[arg(long, env = "WECHAT_PRIVATE_KEY_PATH", value_parser = OsStringValueParser::new().map(PathBuf::from))]
    private_key: Option<PathBuf>,
    #[arg(long, env = "WECHAT_NOTIFY_URL")]
    notify_url: Option<String>,
}

/// 商户私钥只用于签名，平台证书只用于验证渠道对原始报文的签名。
pub(crate) struct Wechat {
    merchant: Merchant,
    key: RsaKeyPair,
    aead: LessSafeKey,
    origin: Url,
    http: reqwest::Client,
    certificates: Mutex<Certificates>,
}

struct Merchant {
    id: String,
    app: String,
    serial: String,
    notify: Url,
}

#[derive(Default)]
struct Certificates {
    slots: BTreeMap<String, Certificate>,
    updated: Option<Instant>,
    last_attempt: Option<Instant>,
}

struct Certificate {
    public: CertificateDer<'static>,
    effective: OffsetDateTime,
    expires: OffsetDateTime,
}

impl Certificate {
    fn active(&self, at: OffsetDateTime) -> bool {
        self.effective <= at && at < self.expires
    }
}

struct Response {
    status: StatusCode,
    headers: HeaderMap,
    body: Vec<u8>,
}

#[derive(Deserialize)]
struct CertificateReply {
    data: Vec<CertificateItem>,
}

#[derive(Deserialize)]
struct CertificateItem {
    serial_no: String,
    #[serde(with = "time::serde::rfc3339")]
    effective_time: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339")]
    expire_time: OffsetDateTime,
    encrypt_certificate: Encrypted,
}

#[derive(Deserialize)]
struct Encrypted {
    algorithm: String,
    associated_data: String,
    nonce: String,
    ciphertext: String,
}

#[derive(Deserialize)]
struct RefundReply {
    out_refund_no: String,
    out_trade_no: String,
    transaction_id: String,
    refund_id: String,
    status: String,
    amount: Amount,
    #[serde(default, with = "time::serde::rfc3339::option")]
    success_time: Option<OffsetDateTime>,
}

#[derive(Deserialize)]
struct Amount {
    total: i64,
    refund: i64,
    currency: String,
}

#[derive(Deserialize)]
struct PrepayReply {
    prepay_id: String,
}

#[derive(Deserialize)]
struct FailureReply {
    code: String,
}

#[derive(Deserialize)]
struct Notification {
    event_type: String,
    resource: Encrypted,
}

#[derive(Deserialize)]
struct Transaction {
    mchid: String,
    appid: String,
    out_trade_no: String,
    transaction_id: String,
    trade_state: String,
    trade_type: String,
    payer: Payer,
    amount: PaidAmount,
    #[serde(with = "time::serde::rfc3339")]
    success_time: OffsetDateTime,
}

#[derive(Deserialize)]
struct Payer {
    openid: String,
}

#[derive(Deserialize)]
struct PaidAmount {
    total: i64,
    currency: String,
}

impl Wechat {
    pub(super) async fn open(app: Option<&str>, config: Config) -> Result<Self> {
        let merchant = config
            .merchant
            .filter(|s| alpha_digits(s))
            .context("微信商户号未配置或无效")?;
        let serial = config
            .serial
            .filter(|s| alpha_digits(s))
            .context("微信商户证书编号未配置或无效")?;
        let aead = config.key.context("微信 APIv3 密钥未配置")?;
        let key_file = config
            .private_key
            .as_deref()
            .filter(|path| !path.as_os_str().is_empty())
            .context("微信商户私钥路径未配置")?;
        let app = app
            .filter(|value| alpha_digits(value))
            .context("微信支付应用 ID 未配置或无效")?;
        let notify = config
            .notify_url
            .as_deref()
            .and_then(|url| Url::parse(url).ok())
            .filter(|url| {
                url.scheme() == "https"
                    && url.host().is_some()
                    && url.username().is_empty()
                    && url.password().is_none()
                    && url.fragment().is_none()
            })
            .context("微信支付通知地址未配置或无效")?;
        let origin = Url::parse("https://api.mch.weixin.qq.com/").expect("固定微信 API 地址有效");
        let http = reqwest::Client::builder()
            .https_only(true)
            .no_proxy()
            .redirect(reqwest::redirect::Policy::none())
            .retry(reqwest::retry::never())
            .connect_timeout(Duration::from_secs(3))
            .timeout(Duration::from_secs(7))
            .user_agent(concat!("WattHarbor/", env!("CARGO_PKG_VERSION")))
            .build()?;
        let client = Self::configured(
            Merchant {
                id: merchant,
                app: app.into(),
                serial,
                notify,
            },
            aead.as_bytes(),
            key_file,
            origin,
            http,
        )?;
        {
            let mut certificates = client.certificates.lock().await;
            client.refresh(&mut certificates, None).await?;
        }
        Ok(client)
    }

    fn configured(
        merchant: Merchant,
        key: &[u8],
        pem: &Path,
        origin: Url,
        http: reqwest::Client,
    ) -> Result<Self> {
        let aead = UnboundKey::new(&AES_256_GCM, key)
            .map_err(|_| anyhow::anyhow!("微信 APIv3 密钥须为 32 字节"))?;
        Ok(Self {
            merchant,
            key: merchant_key(pem)?,
            aead: LessSafeKey::new(aead),
            origin,
            http,
            certificates: Mutex::new(Certificates::default()),
        })
    }

    pub(super) async fn prepay(&self, request: &PrepayRequest<'_>) -> Result<PrepayParams> {
        let valid_order = (6..=32).contains(&request.order_no.len())
            && request.order_no.bytes().all(|byte| {
                byte.is_ascii_alphanumeric() || matches!(byte, b'_' | b'-' | b'|' | b'*')
            });
        ensure!(
            valid_order
                && !request.openid.is_empty()
                && request.cents > 0
                && request.expires_at > OffsetDateTime::now_utc(),
            "微信预支付参数无效"
        );
        let body = json!({
            "appid": self.merchant.app, "mchid": self.merchant.id, "description": "电瓶车充电",
            "out_trade_no": request.order_no, "time_expire": request.expires_at.format(&Rfc3339)?,
            "notify_url": self.merchant.notify.as_str(),
            "amount": {"total": request.cents, "currency": "CNY"},
            "payer": {"openid": request.openid}
        })
        .to_string();
        let response = self
            .request(Method::POST, &["v3", "pay", "transactions", "jsapi"], &body)
            .await?;
        ensure!(
            response.status.is_success(),
            "微信预支付返回 HTTP {}",
            response.status
        );
        self.verify(&response.headers, &response.body).await?;
        let reply: PrepayReply =
            serde_json::from_slice(&response.body).context("微信预支付编号缺失")?;
        ensure!(
            !reply.prepay_id.is_empty()
                && reply.prepay_id.len() <= 128
                && !reply.prepay_id.contains(['\r', '\n']),
            "微信预支付编号无效"
        );
        let timestamp = OffsetDateTime::now_utc().unix_timestamp().to_string();
        let nonce = nonce()?;
        let package = format!("prepay_id={}", reply.prepay_id);
        let signed = format!("{}\n{timestamp}\n{nonce}\n{package}\n", self.merchant.app);
        let signature = sign(&self.key, signed.as_bytes())?;
        Ok(PrepayParams {
            provider: "wechat_direct".into(),
            prepay_id: reply.prepay_id,
            app_id: self.merchant.app.clone(),
            time_stamp: timestamp,
            nonce_str: nonce,
            package,
            sign_type: "RSA".into(),
            pay_sign: signature,
        })
    }

    pub(super) async fn verify_payment(
        &self,
        headers: &HeaderMap,
        body: &[u8],
    ) -> Result<VerifiedPayment> {
        self.verify(headers, body).await?;
        let envelope: Notification =
            serde_json::from_slice(body).context("微信支付通知格式无效")?;
        ensure!(
            envelope.event_type == "TRANSACTION.SUCCESS",
            "微信支付通知并非交易成功"
        );
        let plaintext = self.decrypt(envelope.resource)?;
        let payment: Transaction =
            serde_json::from_slice(&plaintext).context("微信到账报文格式无效")?;
        ensure!(
            payment.trade_state == "SUCCESS"
                && payment.trade_type == "JSAPI"
                && payment.mchid == self.merchant.id
                && payment.appid == self.merchant.app
                && payment.amount.currency == "CNY",
            "微信到账状态、币种或商户身份不一致"
        );
        Ok(VerifiedPayment {
            provider: "wechat_direct",
            merchant: payment.mchid,
            app: payment.appid,
            order_no: payment.out_trade_no,
            transaction: payment.transaction_id,
            openid: payment.payer.openid,
            cents: payment.amount.total,
            at: payment.success_time,
        })
    }

    pub(super) async fn query(&self, request: &Request) -> Result<Option<Receipt>> {
        let response = self
            .request(
                Method::GET,
                &["v3", "refund", "domestic", "refunds", &request.refund_no],
                "",
            )
            .await?;
        if response.status == StatusCode::NOT_FOUND {
            // Go SDK 同样从已验证 TLS 的错误响应读取明确缺单码。若渠道提供签名，仍须验证。
            if has_signature_headers(&response.headers) {
                self.verify(&response.headers, &response.body).await?;
            }
            if serde_json::from_slice::<FailureReply>(&response.body)
                .is_ok_and(|reply| reply.code == "RESOURCE_NOT_EXISTS")
            {
                return Ok(None);
            }
        }
        self.refund_receipt(response).await.map(Some)
    }

    pub(super) async fn create(&self, request: &Request) -> Result<Receipt> {
        ensure!(
            !request.transaction_id.is_empty()
                && !request.transaction_id.starts_with("SIM")
                && !request.refund_no.is_empty()
                && request.total_cents > 0
                && (1..=request.total_cents).contains(&request.refund_cents),
            "微信拒绝无效或模拟退款"
        );
        let body = json!({
            "transaction_id": request.transaction_id, "out_refund_no": request.refund_no,
            "amount": {"total":request.total_cents,"refund":request.refund_cents,"currency":"CNY"}
        })
        .to_string();
        let response = self
            .request(
                Method::POST,
                &["v3", "refund", "domestic", "refunds"],
                &body,
            )
            .await?;
        self.refund_receipt(response).await
    }

    async fn refund_receipt(&self, response: Response) -> Result<Receipt> {
        ensure!(
            response.status.is_success(),
            "微信退款响应 HTTP {}",
            response.status
        );
        self.verify(&response.headers, &response.body).await?;
        let reply: RefundReply =
            serde_json::from_slice(&response.body).context("微信退款响应字段不完整")?;
        ensure!(reply.amount.currency == "CNY", "微信退款币种不一致");
        Ok(Receipt {
            original: Request {
                refund_no: reply.out_refund_no,
                transaction_id: reply.transaction_id,
                merchant_order_no: reply.out_trade_no,
                total_cents: reply.amount.total,
                refund_cents: reply.amount.refund,
            },
            refund_id: reply.refund_id,
            status: reply.status,
            success_at: reply.success_time,
        })
    }

    async fn request(&self, method: Method, segments: &[&str], body: &str) -> Result<Response> {
        let serial = {
            let certificates = self.certificates.lock().await;
            certificates
                .slots
                .iter()
                .filter(|(_, certificate)| certificate.active(OffsetDateTime::now_utc()))
                .max_by_key(|(_, certificate)| certificate.expires)
                .map(|(serial, _)| serial.clone())
        };
        self.send(method, segments, body, serial.as_deref()).await
    }

    async fn send(
        &self,
        method: Method,
        segments: &[&str],
        body: &str,
        accept_serial: Option<&str>,
    ) -> Result<Response> {
        let mut url = self.origin.clone();
        url.path_segments_mut()
            .expect("固定微信 API 为分段 URL")
            .pop_if_empty()
            .extend(segments.iter().copied());
        let timestamp = OffsetDateTime::now_utc().unix_timestamp();
        let nonce = nonce()?;
        let signed = format!("{method}\n{}\n{timestamp}\n{nonce}\n{body}\n", url.path());
        let signature = sign(&self.key, signed.as_bytes())?;
        let mut auth = HeaderValue::from_str(&format!(
            "WECHATPAY2-SHA256-RSA2048 mchid=\"{}\",nonce_str=\"{nonce}\",timestamp=\"{timestamp}\",serial_no=\"{}\",signature=\"{signature}\"",
            self.merchant.id, self.merchant.serial,
        )).map_err(|_| anyhow::anyhow!("微信支付认证头无效"))?;
        auth.set_sensitive(true);
        let mut request = self
            .http
            .request(method, url)
            .header("Authorization", auth)
            .header("Accept", "application/json");
        if let Some(serial) = accept_serial {
            request = request.header("Wechatpay-Serial", serial);
        }
        if !body.is_empty() {
            request = request
                .header("Content-Type", "application/json")
                .body(body.to_owned());
        }
        let mut response = request
            .send()
            .await
            .map_err(reqwest::Error::without_url)
            .context("微信支付请求失败")?;
        let status = response.status();
        let headers = response.headers().clone();
        let mut payload = Vec::new();
        while let Some(chunk) = response
            .chunk()
            .await
            .map_err(reqwest::Error::without_url)
            .context("读取微信支付响应")?
        {
            ensure!(
                payload.len() + chunk.len() <= MAX_PAYLOAD,
                "微信支付响应超长"
            );
            payload.extend_from_slice(&chunk);
        }
        Ok(Response {
            status,
            headers,
            body: payload,
        })
    }

    async fn verify(&self, headers: &HeaderMap, body: &[u8]) -> Result<()> {
        let signature = signature_headers(headers)?;
        let mut certificates = self.certificates.lock().await;
        let known = certificates
            .slots
            .get(&signature.serial)
            .is_some_and(|cert| cert.active(signature.at));
        let stale = certificates
            .updated
            .is_none_or(|updated| updated.elapsed() >= CERT_REFRESH);
        if (!known || stale)
            && certificates
                .last_attempt
                .is_none_or(|at| at.elapsed() >= CERT_RETRY)
            && let Err(error) = self
                .refresh(&mut certificates, Some(&signature.serial))
                .await
        {
            if !known {
                return Err(error);
            }
            tracing::warn!("微信平台证书暂未刷新，仍使用有效平台证书");
        }
        verify_with(&certificates.slots, &signature, body)
    }

    async fn refresh(&self, cache: &mut Certificates, wanted: Option<&str>) -> Result<()> {
        cache.last_attempt = Some(Instant::now());
        let response = self
            .send(Method::GET, &["v3", "certificates"], "", None)
            .await?;
        ensure!(
            response.status.is_success(),
            "微信平台证书请求失败，HTTP {}",
            response.status
        );
        let reply: CertificateReply =
            serde_json::from_slice(&response.body).context("微信平台证书响应格式错误")?;
        let mut slots = BTreeMap::new();
        for item in reply.data {
            ensure!(
                item.expire_time > item.effective_time && alpha_digits(&item.serial_no),
                "微信平台证书编号或时间无效"
            );
            let plaintext = self.decrypt(item.encrypt_certificate)?;
            let public = CertificateDer::from_pem_slice(&plaintext)
                .map_err(|_| anyhow::anyhow!("微信平台证书无效"))?;
            EndEntityCert::try_from(&public)
                .map_err(|_| anyhow::anyhow!("微信平台证书无法解析"))?;
            let previous = slots.insert(
                item.serial_no.to_ascii_uppercase(),
                Certificate {
                    public,
                    effective: item.effective_time,
                    expires: item.expire_time,
                },
            );
            ensure!(previous.is_none(), "微信平台证书编号重复");
        }
        if has_signature_headers(&response.headers) {
            let signature = signature_headers(&response.headers)?;
            if slots.contains_key(&signature.serial) {
                verify_with(&slots, &signature, &response.body)?;
            } else {
                verify_with(&cache.slots, &signature, &response.body)?;
            }
        }
        ensure!(
            slots
                .values()
                .any(|cert| cert.active(OffsetDateTime::now_utc())),
            "微信平台暂无有效证书"
        );
        // 下载结果可能暂时遗漏仍用于签旧回执的平台证书。保留至有效期结束。
        for (serial, old) in std::mem::take(&mut cache.slots) {
            if old.expires > OffsetDateTime::now_utc() {
                slots.entry(serial).or_insert(old);
            }
        }
        cache.slots = slots;
        cache.updated = Some(Instant::now());
        ensure!(
            wanted.is_none_or(|serial| cache.slots.contains_key(serial)),
            "微信响应的平台证书未知"
        );
        Ok(())
    }

    fn decrypt(&self, resource: Encrypted) -> Result<Vec<u8>> {
        ensure!(
            resource.algorithm == "AEAD_AES_256_GCM",
            "微信通知使用了未知加密算法"
        );
        let mut bytes = STANDARD
            .decode(resource.ciphertext)
            .context("微信加密报文编码无效")?;
        let nonce = Nonce::try_assume_unique_for_key(resource.nonce.as_bytes())
            .map_err(|_| anyhow::anyhow!("微信加密报文的 nonce 长度错误"))?;
        let plaintext = self
            .aead
            .open_in_place(
                nonce,
                Aad::from(resource.associated_data.as_bytes()),
                &mut bytes,
            )
            .map_err(|_| anyhow::anyhow!("微信加密报文校验失败"))?;
        let len = plaintext.len();
        bytes.truncate(len);
        Ok(bytes)
    }
}

fn merchant_key(path: &Path) -> Result<RsaKeyPair> {
    let pem =
        PrivateKeyDer::from_pem_file(path).map_err(|_| anyhow::anyhow!("无法读取微信商户私钥"))?;
    let result = match &pem {
        PrivateKeyDer::Pkcs8(key) => RsaKeyPair::from_pkcs8(key.secret_pkcs8_der()),
        PrivateKeyDer::Pkcs1(key) => RsaKeyPair::from_der(key.secret_pkcs1_der()),
        _ => anyhow::bail!("微信商户私钥须为 RSA"),
    };
    result.map_err(|_| anyhow::anyhow!("微信商户私钥无效"))
}

fn nonce() -> Result<String> {
    let mut random = [0_u8; 16];
    getrandom::fill(&mut random).map_err(|_| anyhow::anyhow!("微信支付请求随机数不可用"))?;
    Ok(hex::encode(random))
}

fn sign(key: &RsaKeyPair, bytes: &[u8]) -> Result<String> {
    let mut signature = vec![0; key.public_modulus_len()];
    key.sign(
        &RSA_PKCS1_SHA256,
        &SystemRandom::new(),
        bytes,
        &mut signature,
    )
    .map_err(|_| anyhow::anyhow!("微信支付签名失败"))?;
    Ok(STANDARD.encode(signature))
}

fn alpha_digits(value: &str) -> bool {
    !value.is_empty() && value.len() <= 128 && value.bytes().all(|b| b.is_ascii_alphanumeric())
}

const SIGNATURE_HEADERS: [&str; 4] = [
    "Wechatpay-Timestamp",
    "Wechatpay-Nonce",
    "Wechatpay-Serial",
    "Wechatpay-Signature",
];

struct Signature<'a> {
    timestamp: &'a str,
    at: OffsetDateTime,
    nonce: &'a str,
    serial: String,
    signature: Vec<u8>,
}

fn has_signature_headers(headers: &HeaderMap) -> bool {
    // 仅序列号可能来自无签名错误响应。其他任一字段出现时拒绝不完整签名。
    SIGNATURE_HEADERS
        .iter()
        .any(|name| *name != "Wechatpay-Serial" && headers.contains_key(*name))
}

fn signature_headers(headers: &HeaderMap) -> Result<Signature<'_>> {
    let single = |name| -> Result<&str> {
        let mut values = headers.get_all(name).iter();
        let first = values
            .next()
            .context("微信签名头缺失")?
            .to_str()
            .context("微信签名头编码无效")?;
        ensure!(
            values.next().is_none() && !first.is_empty(),
            "微信签名头重复或为空"
        );
        Ok(first)
    };
    let timestamp = single(SIGNATURE_HEADERS[0])?;
    ensure!(
        timestamp.bytes().all(|b| b.is_ascii_digit()),
        "微信签名时间格式错误"
    );
    let epoch = timestamp.parse::<i64>().context("微信签名时间格式错误")?;
    ensure!(
        OffsetDateTime::now_utc().unix_timestamp().abs_diff(epoch) <= CLOCK_WINDOW,
        "微信签名时间不在允许窗口内"
    );
    let at = OffsetDateTime::from_unix_timestamp(epoch).context("微信签名时间越界")?;
    let nonce = single(SIGNATURE_HEADERS[1])?;
    let serial = single(SIGNATURE_HEADERS[2])?;
    let signature = single(SIGNATURE_HEADERS[3])?;
    ensure!(
        nonce.len() <= 128 && alpha_digits(serial) && signature.len() <= 2048,
        "微信签名头长度或格式无效"
    );
    Ok(Signature {
        timestamp,
        at,
        nonce,
        serial: serial.to_ascii_uppercase(),
        signature: STANDARD.decode(signature).context("微信签名编码无效")?,
    })
}

fn verify_with(
    slots: &BTreeMap<String, Certificate>,
    signature: &Signature<'_>,
    body: &[u8],
) -> Result<()> {
    let certificate = slots
        .get(&signature.serial)
        .filter(|cert| cert.active(signature.at))
        .context("微信签名平台证书无效或过期")?;
    let certificate = EndEntityCert::try_from(&certificate.public)
        .map_err(|_| anyhow::anyhow!("微信平台证书无法解析"))?;
    let mut message =
        Vec::with_capacity(signature.timestamp.len() + signature.nonce.len() + body.len() + 3);
    message.extend_from_slice(signature.timestamp.as_bytes());
    message.push(b'\n');
    message.extend_from_slice(signature.nonce.as_bytes());
    message.push(b'\n');
    message.extend_from_slice(body);
    message.push(b'\n');
    certificate
        .verify_signature(
            webpki::aws_lc_rs::RSA_PKCS1_2048_8192_SHA256,
            &message,
            &signature.signature,
        )
        .map_err(|_| anyhow::anyhow!("微信支付响应验签失败"))
}

#[cfg(test)]
mod tests;
