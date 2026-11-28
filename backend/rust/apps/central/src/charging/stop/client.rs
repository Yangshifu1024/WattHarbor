//! 按内部契约提交停机，核对持久命令受理回执。

use backend_infra::service_client::{BusinessError, Client};
use reqwest::{Method, StatusCode};
use serde::{Deserialize, Serialize};

#[derive(Serialize)]
struct Request<'a> {
    order_no: &'a str,
    user_id: u64,
    source: &'a str,
}

#[derive(Deserialize, Serialize)]
pub(crate) struct Acceptance {
    accepted: bool,
    #[serde(default)]
    stopped: bool,
    command_id: String,
    status: String,
}

#[derive(Debug, thiserror::Error)]
pub(crate) enum RequestError {
    #[error("订单无权停机或状态不允许")]
    Conflict,
    #[error("Gateway 拒绝停机")]
    Rejected,
    #[error("Gateway 停机回执无效")]
    Invalid,
    #[error("无法连接停机服务")]
    Transport(#[source] anyhow::Error),
}

pub(crate) async fn request(
    gateway: &Client,
    order_no: &str,
    user_id: u64,
    source: &str,
) -> Result<Acceptance, RequestError> {
    let request = gateway
        .request(
            Method::POST,
            &["api", "v1", "internal", "charge-orders", "stop"],
        )
        .json(&Request {
            order_no,
            user_id,
            source,
        });
    let response = Client::send(request)
        .await
        .map_err(RequestError::Transport)?;
    if response.status() == StatusCode::CONFLICT {
        return Err(RequestError::Conflict);
    }
    if !response.status().is_success() {
        return Err(RequestError::Rejected);
    }
    let accepted: Acceptance = Client::bounded_json(response, StatusCode::ACCEPTED, 16 << 10)
        .await
        .map_err(|error| {
            if error.is::<BusinessError>() {
                RequestError::Rejected
            } else {
                RequestError::Invalid
            }
        })?;
    if !accepted.accepted
        || accepted.stopped
        || accepted.command_id.is_empty()
        || accepted.status.is_empty()
    {
        return Err(RequestError::Invalid);
    }
    Ok(accepted)
}
