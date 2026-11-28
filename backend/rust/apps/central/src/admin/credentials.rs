//! 后台密码校验及六位 TOTP 时间步。

use std::sync::Arc;

use subtle::ConstantTimeEq;
use time::OffsetDateTime;
use tokio::sync::Semaphore;
use totp_rs::{Algorithm, Secret, TOTP};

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
    let secret = secret.trim().replace(' ', "").to_ascii_uppercase();
    if !secret
        .bytes()
        .all(|byte| matches!(byte, b'A'..=b'Z' | b'2'..=b'7'))
    {
        return None;
    }
    let key = Secret::Encoded(secret)
        .to_bytes()
        .ok()
        .filter(|key| !key.is_empty())?;
    let generator = TOTP::new_unchecked(Algorithm::SHA1, 6, 1, 30, key);
    let current = now.unix_timestamp() / 30;
    let mut matched = None;
    for candidate in (current - 1)..=(current + 1) {
        let seconds = u64::try_from(candidate * 30).ok()?;
        let expected = generator.generate(seconds);
        if bool::from(expected.as_bytes().ct_eq(code.as_bytes())) {
            matched = Some(candidate);
        }
    }
    matched
}
