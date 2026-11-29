//! 管理员刷新、登录挑战和认证限流沿用 Go 的 Redis 键与脚本。

use redis::{AsyncCommands, Script, aio::ConnectionManager};
use serde::{Deserialize, Serialize};

use super::Error;
use crate::session::{self, ExactId, Layout, Rotated};

const ADMIN: Layout = Layout {
    key_prefix: "admin:session:",
    token_prefix: "ART_",
    exact_fields: &["uid", "version"],
};
const MFA_TTL_SECONDS: u64 = 300;
const CHECK_RATE: &str = "local n=redis.call('INCR',KEYS[1]); if n==1 then redis.call('EXPIRE',KEYS[1],60) end; return n";
const COMPARE_DELETE: &str =
    "if redis.call('GET',KEYS[1]) == ARGV[1] then return redis.call('DEL',KEYS[1]) end; return 0";

#[derive(Serialize, Deserialize)]
pub(super) struct Identity {
    pub uid: ExactId,
    #[serde(default)]
    pub version: ExactId,
    #[serde(default)]
    pub username: String,
}

pub(super) struct Challenge {
    pub identity: Identity,
    key: String,
    raw: String,
}

pub(super) async fn check_rate(cache: &ConnectionManager, ip: &str) -> Result<(), Error> {
    let count = count_attempt(cache, &format!("admin:login-rate:{ip}")).await?;
    if count > 5 { Err(Error::Rate) } else { Ok(()) }
}

/// 第一次增加计数时固定六十秒窗口。
pub(super) async fn count_attempt(cache: &ConnectionManager, key: &str) -> Result<u64, Error> {
    Ok(Script::new(CHECK_RATE)
        .key(key)
        .invoke_async(&mut cache.clone())
        .await?)
}

pub(super) async fn create(
    cache: &ConnectionManager,
    identity: &Identity,
) -> Result<(String, String), Error> {
    Ok(ADMIN.create(cache, identity).await?)
}

pub(super) async fn rotate(
    cache: &ConnectionManager,
    token: &str,
) -> Result<Rotated<Identity>, Error> {
    match ADMIN.rotate(cache, token).await {
        Err(session::Error::Invalid) => Err(Error::Credentials),
        result => Ok(result?),
    }
}

pub(super) async fn revoke(cache: &ConnectionManager, token: &str) {
    let _ = ADMIN.revoke(cache, token).await;
}

pub(super) async fn logout(cache: &ConnectionManager, sid: &str) -> Result<(), Error> {
    Ok(ADMIN.remove(cache, sid).await?)
}

pub(super) async fn exists(cache: &ConnectionManager, sid: &str) -> Result<bool, Error> {
    Ok(ADMIN.exists(cache, sid).await?)
}

pub(super) async fn matches(
    cache: &ConnectionManager,
    sid: &str,
    id: u64,
    version: u64,
) -> Result<bool, Error> {
    let record: Option<Identity> = ADMIN.read(cache, sid).await?;
    Ok(record.is_some_and(|record| record.uid.0 == id && record.version.0 == version))
}

pub(super) async fn begin_mfa(
    cache: &ConnectionManager,
    identity: &Identity,
) -> Result<String, Error> {
    let token = session::random::<32>()?;
    let raw = serde_json::to_string(identity)?;
    let _: () = cache
        .clone()
        .set_ex(mfa_key(&token), raw, MFA_TTL_SECONDS)
        .await?;
    Ok(token)
}

pub(super) async fn resolve_mfa(
    cache: &ConnectionManager,
    token: &str,
) -> Result<Challenge, Error> {
    let token = token.trim();
    if token.is_empty() {
        return Err(Error::Challenge);
    }
    let key = mfa_key(token);
    let raw: Option<String> = cache.clone().get(&key).await?;
    let raw = raw.ok_or(Error::Challenge)?;
    let identity: Identity = serde_json::from_str(&raw).map_err(|_| Error::Challenge)?;
    if identity.uid.0 == 0 {
        return Err(Error::Challenge);
    }
    Ok(Challenge { identity, key, raw })
}

/// 在账号事务仍持锁时比较并删除挑战，避免重复或替换后的挑战通过。
pub(super) async fn consume_mfa(
    cache: &ConnectionManager,
    challenge: &Challenge,
) -> Result<(), Error> {
    if compare_delete(cache, &challenge.key, &challenge.raw).await? {
        Ok(())
    } else {
        Err(Error::Challenge)
    }
}

/// 原值仍一致时删除，用于挑战、待确认状态及租锁。
pub(super) async fn compare_delete(
    cache: &ConnectionManager,
    key: &str,
    raw: &str,
) -> Result<bool, Error> {
    let deleted: u64 = Script::new(COMPARE_DELETE)
        .key(key)
        .arg(raw)
        .invoke_async(&mut cache.clone())
        .await?;
    Ok(deleted == 1)
}

fn mfa_key(token: &str) -> String {
    format!("admin:mfa:{token}")
}
