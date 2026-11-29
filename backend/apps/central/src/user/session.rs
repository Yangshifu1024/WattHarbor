//! 用户会话使用 RT_ 令牌和 user:session: 键。

use redis::aio::ConnectionManager;
use serde::{Deserialize, Serialize};

pub(super) use crate::session::Error;
use crate::session::{ExactId, Layout, Rotated};

const USER: Layout = Layout {
    key_prefix: "user:session:",
    token_prefix: "RT_",
    exact_fields: &["uid"],
};

#[derive(Serialize, Deserialize)]
pub(super) struct Identity<'a> {
    uid: ExactId,
    openid: &'a str,
}

#[derive(Deserialize)]
pub(super) struct StoredIdentity {
    pub uid: ExactId,
    pub openid: String,
}

pub(super) async fn create(
    cache: &ConnectionManager,
    id: u64,
    openid: &str,
) -> Result<(String, String), Error> {
    USER.create(
        cache,
        &Identity {
            uid: ExactId(id),
            openid,
        },
    )
    .await
}

pub(super) async fn rotate(
    cache: &ConnectionManager,
    token: &str,
) -> Result<Rotated<StoredIdentity>, Error> {
    let rotated = USER.rotate::<StoredIdentity>(cache, token).await?;
    if rotated.record.uid.0 == 0 {
        return Err(Error::UserId);
    }
    Ok(rotated)
}

pub(super) async fn revoke(cache: &ConnectionManager, token: &str) -> Result<(), Error> {
    USER.revoke(cache, token).await
}

pub(super) async fn exists(cache: &ConnectionManager, sid: &str) -> Result<bool, Error> {
    USER.exists(cache, sid).await
}
