//! 使用隔离的 HTTPS 平台夹具核对签名、证书轮换和原退款号。

use std::{
    fs,
    process::{Child, Command},
};

use aws_lc_rs::signature::{KeyPair, RSA_PKCS1_2048_8192_SHA256, UnparsedPublicKey};
use tempfile::TempDir;

use super::*;

fn refund(number: &str) -> Request {
    Request {
        refund_no: number.into(),
        merchant_order_no: "P10001".into(),
        transaction_id: "420000000001".into(),
        total_cents: 300,
        refund_cents: 118,
    }
}

struct Mock {
    child: Child,
    dir: TempDir,
}

impl Mock {
    async fn start() -> Result<(Self, Url)> {
        let dir = tempfile::tempdir()?;
        let fixture = Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/fixtures/wechat_refund.py");
        let child = Command::new("python3")
            .arg(fixture)
            .env("WH_WECHAT_LOCAL", dir.path())
            .spawn()
            .context("启动微信 HTTPS 夹具")?;
        let mut mock = Self { child, dir };
        for _ in 0..100 {
            if let Ok(port) = fs::read_to_string(mock.dir.path().join("port")) {
                return Ok((
                    mock,
                    Url::parse(&format!("https://127.0.0.1:{}/", port.trim()))?,
                ));
            }
            ensure!(mock.child.try_wait()?.is_none(), "微信 HTTPS 夹具提前退出");
            tokio::time::sleep(Duration::from_millis(30)).await;
        }
        anyhow::bail!("微信 HTTPS 夹具启动超时")
    }
}

impl Drop for Mock {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

#[tokio::test]
#[ignore = "需要 python3 与 cryptography，使用回环地址上的临时 TLS 夹具"]
async fn signed_refund_transport() -> Result<()> {
    let (mock, endpoint) = Mock::start().await?;
    let ca = fs::read(mock.dir.path().join("ca.pem"))?;
    let http = reqwest::Client::builder()
        .tls_certs_only([reqwest::Certificate::from_pem(&ca)?])
        .https_only(true)
        .no_proxy()
        .redirect(reqwest::redirect::Policy::none())
        .retry(reqwest::retry::never())
        .timeout(Duration::from_secs(3))
        .build()?;
    let client = Wechat::configured(
        Merchant {
            id: "90001".into(),
            app: "wxmock".into(),
            serial: "A100".into(),
            notify: Url::parse("https://merchant.example/api/v1/public/payments/wechat/callback")?,
        },
        b"0123456789abcdef0123456789abcdef",
        &mock.dir.path().join("merchant-key.pem"),
        endpoint,
        http,
    )?;
    {
        let mut cache = client.certificates.lock().await;
        client.refresh(&mut cache, None).await?;
        assert!(cache.slots.contains_key("1ABC"));
    }
    assert!(client.query(&refund("MISSING")).await?.is_none());
    let request = refund("MISSING");
    let created = client.create(&request).await?;
    assert!(created.original == request);
    assert_eq!(created.status, "PROCESSING");
    let query = client
        .query(&refund("READY"))
        .await?
        .context("应查询到原渠道单")?;
    assert_eq!(query.status, "SUCCESS");
    assert_eq!(query.refund_id, "wx-ready");
    assert!(query.success_at.is_some());

    let prepaid = client
        .prepay(&PrepayRequest {
            order_no: "P10001",
            openid: "test-payer",
            cents: 300,
            expires_at: OffsetDateTime::now_utc() + time::Duration::minutes(30),
        })
        .await?;
    assert_eq!(prepaid.prepay_id, "prepay-mock-300");
    assert_eq!(prepaid.sign_type, "RSA");
    let client_message = format!(
        "wxmock\n{}\n{}\nprepay_id=prepay-mock-300\n",
        prepaid.time_stamp, prepaid.nonce_str
    );
    UnparsedPublicKey::new(
        &RSA_PKCS1_2048_8192_SHA256,
        client.key.public_key().as_ref(),
    )
    .verify(
        client_message.as_bytes(),
        &STANDARD.decode(prepaid.pay_sign)?,
    )
    .expect("小程序支付签名须覆盖完整字段");

    let verifier = &client;
    let notify = |scenario: &'static str| async move {
        verifier
            .send(
                Method::GET,
                &["v3", "local-test", "notify", scenario],
                "",
                Some("1ABC"),
            )
            .await
    };
    let notification = notify("valid").await?;
    let paid = client
        .verify_payment(&notification.headers, &notification.body)
        .await?;
    assert_eq!(paid.order_no, "P10001");
    assert_eq!(paid.transaction, "420000000001");
    assert_eq!(paid.openid, "test-payer");
    assert_eq!(paid.cents, 300);
    for scenario in [
        "wrong-merchant",
        "wrong-app",
        "wrong-state",
        "wrong-currency",
        "wrong-tag",
        "unsigned",
    ] {
        let notification = notify(scenario).await?;
        assert!(
            client
                .verify_payment(&notification.headers, &notification.body)
                .await
                .is_err(),
            "{scenario}"
        );
    }

    for invalid in [
        "TAMPER", "UNSIGNED", "STALE", "DOUBLE", "UNCLEAR", "CURRENCY",
    ] {
        assert!(client.query(&refund(invalid)).await.is_err(), "{invalid}");
    }
    {
        let mut certificates = client.certificates.lock().await;
        certificates.last_attempt = None;
    }
    let rotated = client
        .query(&refund("ROTATE"))
        .await?
        .context("应以轮换证书验证渠道响应")?;
    assert_eq!(rotated.status, "ABNORMAL");
    let cache = client.certificates.lock().await;
    assert!(cache.slots.contains_key("1ABC"));
    assert!(cache.slots.contains_key("2DEF"));
    Ok(())
}
