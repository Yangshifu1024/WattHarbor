//! 后台密码校验及六位 TOTP 时间步。

use std::sync::Arc;

use subtle::ConstantTimeEq;
use time::OffsetDateTime;
use tokio::sync::Semaphore;
use totp_rs::{Algorithm, Builder, Secret, Totp};

use super::Error;

#[derive(Clone)]
pub(super) struct Passwords(Arc<Semaphore>);

impl Default for Passwords {
    fn default() -> Self {
        let parallel = std::thread::available_parallelism()
            .map_or(1, usize::from)
            .min(8);
        Self(Arc::new(Semaphore::new(parallel)))
    }
}

impl Passwords {
    /// 限制阻塞池内的 bcrypt 并发。HTTP 取消后，已提交的哈希任务仍持有许可直至结束。
    pub(super) async fn verify(&self, password: String, hash: String) -> Result<bool, Error> {
        let permit = self
            .0
            .clone()
            .acquire_owned()
            .await
            .map_err(|_| Error::Blocking)?;
        tokio::task::spawn_blocking(move || {
            let _permit = permit;
            bcrypt::verify(password, &hash).unwrap_or(false)
        })
        .await
        .map_err(|_| Error::Blocking)
    }

    pub(super) async fn hash(&self, password: String) -> Result<String, Error> {
        let permit = self
            .0
            .clone()
            .acquire_owned()
            .await
            .map_err(|_| Error::Blocking)?;
        tokio::task::spawn_blocking(move || {
            let _permit = permit;
            if password.len() > 72 {
                return Err(Error::Credentials);
            }
            // Go 接受 72 字节，bcrypt crate 的 non_truncating_hash 在 72 字节时也拒绝。
            bcrypt::hash(password, bcrypt::DEFAULT_COST).map_err(|_| Error::Blocking)
        })
        .await
        .map_err(|_| Error::Blocking)?
    }
}

/// 接受前后各一时间步，逐个定时比较；碰撞时返回命中的最大步。
pub(super) fn totp_step(secret: &str, code: &str, now: OffsetDateTime) -> Option<i64> {
    let code = code.trim();
    if code.len() != 6 || !code.bytes().all(|byte| byte.is_ascii_digit()) {
        return None;
    }
    let generator = totp_generator(secret)?;
    let current = now.unix_timestamp() / 30;
    let mut matched = None;
    for candidate in (current - 1)..=(current + 1) {
        let seconds = u64::try_from(candidate * 30).ok()?;
        let expected = generator.generate(seconds).to_string();
        if bool::from(expected.as_bytes().ct_eq(code.as_bytes())) {
            matched = Some(candidate);
        }
    }
    matched
}

pub(super) fn new_totp_secret() -> Result<String, Error> {
    let mut bytes = [0; 20];
    getrandom::fill(&mut bytes).map_err(|_| Error::SettingsUnavailable)?;
    Ok(Secret::from(bytes).to_base32())
}

pub(super) fn totp_code(secret: &str, now: OffsetDateTime) -> Option<String> {
    let seconds = u64::try_from(now.unix_timestamp()).ok()?;
    Some(totp_generator(secret)?.generate(seconds).to_string())
}

fn totp_generator(secret: &str) -> Option<Totp> {
    let secret = secret.trim().replace(' ', "").to_ascii_uppercase();
    if !secret
        .bytes()
        .all(|byte| matches!(byte, b'A'..=b'Z' | b'2'..=b'7'))
    {
        return None;
    }
    let key = Secret::try_from_base32(&secret)
        .ok()
        .filter(|key| !key.as_bytes().is_empty())?;
    Some(
        Builder::new()
            .with_algorithm(Algorithm::SHA1)
            .with_digits(6)
            .with_skew(1)
            .with_step_duration(30)
            .with_secret(key)
            .build_noncompliant(),
    )
}

pub(super) fn otp_uri(username: &str, secret: &str) -> Result<String, Error> {
    let mut uri = reqwest::Url::parse("otpauth://totp").map_err(|_| Error::SettingsUnavailable)?;
    uri.set_path(&format!("/WattHarbor:{username}"));
    uri.query_pairs_mut()
        .append_pair("algorithm", "SHA1")
        .append_pair("digits", "6")
        .append_pair("issuer", "WattHarbor")
        .append_pair("period", "30")
        .append_pair("secret", secret);
    Ok(uri.to_string())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn totp_matches_rfc6238_vector_and_skew_window() {
        // RFC 6238 SHA1 测试密钥 "12345678901234567890" 的 Base32 编码，t = 59 时应为 287082。
        let rfc_secret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ";
        let at_59 = OffsetDateTime::from_unix_timestamp(59).expect("valid timestamp");
        assert_eq!(totp_code(rfc_secret, at_59).as_deref(), Some("287082"));
        assert_eq!(totp_step(rfc_secret, "287082", at_59), Some(1));

        let at_89 = OffsetDateTime::from_unix_timestamp(89).expect("valid timestamp");
        assert_eq!(totp_step(rfc_secret, "287082", at_89), Some(1));
        assert_eq!(totp_step(rfc_secret, "000000", at_59), None);

        let generated = new_totp_secret().expect("generate totp secret");
        assert_eq!(generated.len(), 32);
        let code = totp_code(&generated, at_59).expect("generate code for new secret");
        assert_eq!(totp_step(&generated, &code, at_59), Some(1));
    }
}
