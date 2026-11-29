//! 厂商管理接口与已引用适配器的变更保护。

use axum::{
    Extension,
    body::Bytes,
    extract::{
        Path, RawQuery, State,
        rejection::{BytesRejection, PathRejection},
    },
    http::StatusCode,
    response::Response,
};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::{MySql, MySqlConnection, MySqlPool, QueryBuilder, Row};
use time::{OffsetDateTime, PrimitiveDateTime};

use super::{Parameters, RequestId, decode_json, respond, unsigned};

const VENDOR_FIELDS: &str = "SELECT id, vendor_code, vendor_name, adapter_class, CAST(protocol AS CHAR) AS protocol, \
    CAST(status AS CHAR) AS status, enabled_at, created_at, updated_at FROM vendor";
const UNSUPPORTED: &str = "当前网关仅支持 dc589 适配器与 TCP 连接";

#[derive(Serialize)]
struct Vendor {
    id: u64,
    vendor_code: String,
    vendor_name: String,
    adapter_class: String,
    protocol: String,
    status: String,
    #[serde(with = "time::serde::rfc3339::option")]
    enabled_at: Option<OffsetDateTime>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339")]
    updated_at: OffsetDateTime,
}

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct Input {
    vendor_code: String,
    vendor_name: String,
    adapter_class: String,
    protocol: String,
    status: String,
}

struct Filters<'a> {
    page: u32,
    page_size: u32,
    pattern: Option<String>,
    status: Option<&'a str>,
    ids: Vec<u64>,
}

enum VendorError {
    Conflict(&'static str),
    Unsupported,
    Storage(sqlx::Error),
}

impl From<sqlx::Error> for VendorError {
    fn from(error: sqlx::Error) -> Self {
        Self::Storage(error)
    }
}

/// 按筛选、页码和 ID 倒序列出未删除厂商，不返回私有配置。
pub(super) async fn list(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    RawQuery(raw): RawQuery,
) -> Response {
    let params = Parameters::new(raw.as_deref());
    let filters = match filters(&params) {
        Ok(filters) => filters,
        Err(message) => return bad_request(&id, message),
    };
    match list_rows(&pool, &filters).await {
        Ok((items, total)) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"items":items,"total":total,"page":filters.page,"page_size":filters.page_size}),
        ),
        Err(error) => failure(&id, error.into()),
    }
}

/// 查询单个未删除厂商。
pub(super) async fn get(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    let Some(vendor_id) = vendor_id(path) else {
        return bad_request(&id, "厂商 ID 须为正整数");
    };
    let mut query = QueryBuilder::<MySql>::new(VENDOR_FIELDS);
    query
        .push(" WHERE deleted_at IS NULL AND id = ")
        .push_bind(vendor_id)
        .push(" LIMIT 1");
    match query.build().try_map(vendor).fetch_one(&pool).await {
        Ok(row) => respond(&id, StatusCode::OK, 0, "ok", row),
        Err(error) => failure(&id, error.into()),
    }
}

/// 创建厂商，当前发布版本只接受 DC589 和 TCP 的组合。
pub(super) async fn create(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let input = match validate(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    if !input.supported() {
        return bad_request(&id, UNSUPPORTED);
    }
    match create_row(&pool, input).await {
        Ok(row) => respond(&id, StatusCode::OK, 0, "ok", row),
        Err(error) => failure(&id, error.into()),
    }
}

/// 完整更新厂商公开配置，编码不变，已有或历史设备引用保护适配器配置。
pub(super) async fn update(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    path: Result<Path<String>, PathRejection>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let Some(vendor_id) = vendor_id(path) else {
        return bad_request(&id, "厂商 ID 须为正整数");
    };
    let input = match validate(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    match update_row(&pool, vendor_id, input).await {
        Ok(row) => respond(&id, StatusCode::OK, 0, "ok", row),
        Err(error) => failure(&id, error),
    }
}

fn vendor_id(path: Result<Path<String>, PathRejection>) -> Option<u64> {
    path.ok()
        .and_then(|Path(raw)| unsigned(&raw))
        .filter(|id| *id > 0)
}

fn validate(body: Result<Bytes, BytesRejection>) -> Result<Input, &'static str> {
    let mut input: Input = decode_json(body).ok_or("厂商参数无效")?;
    if !(1..=64).contains(&input.vendor_code.len())
        || !input
            .vendor_code
            .bytes()
            .all(|c| c.is_ascii_alphanumeric() || c == b'-' || c == b'_')
    {
        return Err("厂商编码须为 1–64 个字母、数字、下划线或连字符");
    }
    input.vendor_name = input.vendor_name.trim().to_owned();
    if !(1..=128).contains(&input.vendor_name.chars().count()) {
        return Err("厂商名称须为 1–128 个字符");
    }
    if input.vendor_name.chars().any(char::is_control) {
        return Err("厂商名称不能包含控制字符");
    }
    if input.adapter_class.is_empty() || input.adapter_class.chars().count() > 256 {
        return Err("请选择厂商适配器");
    }
    if !matches!(input.protocol.as_str(), "tcp" | "mqtt" | "hybrid") {
        return Err("连接协议无效");
    }
    if !known_status(&input.status) {
        return Err("厂商状态须为 enabled 或 disabled");
    }
    Ok(input)
}

impl Input {
    fn supported(&self) -> bool {
        self.adapter_class == "dc589" && self.protocol == "tcp"
    }
}

fn known_status(status: &str) -> bool {
    matches!(status, "enabled" | "disabled")
}

fn filters<'a>(params: &'a Parameters<'_>) -> Result<Filters<'a>, &'static str> {
    let page = |key, default, max| {
        params.first(key).map_or(Some(default), |value| {
            value.parse::<u32>().ok().filter(|n| (1..=max).contains(n))
        })
    };
    let missing = "分页参数无效：page ≥ 1，page_size 为 1–100";
    let page_size = page("page_size", 20, 100).ok_or(missing)?;
    let page = page("page", 1, 1_000_000).ok_or(missing)?;
    let keyword = params.first("keyword").unwrap_or_default().trim();
    let status = params.first("status").filter(|status| !status.is_empty());
    if keyword.chars().count() > 128 || status.is_some_and(|status| !known_status(status)) {
        return Err("关键词过长或状态无效");
    }
    let mut ids = Vec::new();
    if let Some(text) = params.first("ids") {
        let parts: Vec<_> = text.split(',').collect();
        if parts.len() > 500 {
            return Err("厂商 ID 筛选最多 500 项");
        }
        for part in parts {
            ids.push(
                unsigned(part)
                    .filter(|id| *id > 0)
                    .ok_or("厂商 ID 须为正整数")?,
            );
        }
        ids.sort_unstable();
        ids.dedup();
    }
    let pattern = (!keyword.is_empty()).then(|| {
        format!(
            "%{}%",
            keyword
                .replace('!', "!!")
                .replace('%', "!%")
                .replace('_', "!_")
        )
    });
    Ok(Filters {
        page,
        page_size,
        pattern,
        status,
        ids,
    })
}

async fn list_rows(
    pool: &MySqlPool,
    filters: &Filters<'_>,
) -> Result<(Vec<Vendor>, i64), sqlx::Error> {
    let mut count = QueryBuilder::new("SELECT COUNT(*) FROM vendor");
    filters.attach(&mut count);
    let total = count.build_query_scalar().fetch_one(pool).await?;
    let mut query = QueryBuilder::new(VENDOR_FIELDS);
    filters.attach(&mut query);
    query
        .push(" ORDER BY id DESC LIMIT ")
        .push_bind(filters.page_size)
        .push(" OFFSET ")
        .push_bind((filters.page - 1) * filters.page_size);
    let rows = query.build().try_map(vendor).fetch_all(pool).await?;
    Ok((rows, total))
}

impl Filters<'_> {
    /// 总数和列表沿用同一查询条件。
    fn attach(&self, query: &mut QueryBuilder<MySql>) {
        query.push(" WHERE deleted_at IS NULL");
        if let Some(pattern) = &self.pattern {
            query
                .push(" AND (vendor_code LIKE ")
                .push_bind(pattern)
                .push(" ESCAPE '!' OR vendor_name LIKE ")
                .push_bind(pattern)
                .push(" ESCAPE '!')");
        }
        if let Some(status) = self.status {
            query.push(" AND status = ").push_bind(status);
        }
        if !self.ids.is_empty() {
            query.push(" AND id IN (");
            let mut list = query.separated(", ");
            for id in &self.ids {
                list.push_bind(id);
            }
            query.push(")");
        }
    }
}

async fn create_row(pool: &MySqlPool, input: Input) -> Result<Vendor, sqlx::Error> {
    let mut tx = pool.begin().await?;
    let new_id = sqlx::query("INSERT INTO vendor (vendor_code, vendor_name, adapter_class, protocol, status, enabled_at) \
        VALUES (?, ?, ?, ?, ?, IF(?, UTC_TIMESTAMP(3), NULL))")
        .bind(input.vendor_code).bind(input.vendor_name).bind(input.adapter_class).bind(input.protocol)
        .bind(&input.status).bind(input.status == "enabled").execute(&mut *tx).await?.last_insert_id();
    let row = lock_vendor(&mut tx, new_id).await?;
    tx.commit().await?;
    Ok(row)
}

async fn update_row(pool: &MySqlPool, id: u64, input: Input) -> Result<Vendor, VendorError> {
    let mut tx = pool.begin().await?;
    let original = lock_vendor(&mut tx, id).await?;
    if original.vendor_code != input.vendor_code {
        return Err(VendorError::Conflict("厂商编码创建后不可修改"));
    }
    if original.adapter_class != input.adapter_class || original.protocol != input.protocol {
        // 和设备开通在同一厂商行上串行，历史软删除设备同样构成引用。
        let references: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM device WHERE vendor_id = ?")
            .bind(id)
            .fetch_one(&mut *tx)
            .await?;
        if references > 0 {
            return Err(VendorError::Conflict(
                "厂商已有设备，适配器和连接协议不可修改",
            ));
        }
        if !input.supported() {
            return Err(VendorError::Unsupported);
        }
    }
    sqlx::query("UPDATE vendor SET vendor_name = ?, adapter_class = ?, protocol = ?, status = ?, updated_at = UTC_TIMESTAMP(3), \
        enabled_at = IF(?, UTC_TIMESTAMP(3), enabled_at) WHERE id = ? AND deleted_at IS NULL")
        .bind(input.vendor_name).bind(input.adapter_class).bind(input.protocol).bind(&input.status)
        .bind(input.status == "enabled" && original.status != "enabled").bind(id).execute(&mut *tx).await?;
    let row = lock_vendor(&mut tx, id).await?;
    tx.commit().await?;
    Ok(row)
}

async fn lock_vendor(tx: &mut MySqlConnection, id: u64) -> Result<Vendor, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new(VENDOR_FIELDS);
    query
        .push(" WHERE deleted_at IS NULL AND id = ")
        .push_bind(id)
        .push(" LIMIT 1 FOR UPDATE");
    query.build().try_map(vendor).fetch_one(tx).await
}

fn vendor(row: sqlx::mysql::MySqlRow) -> Result<Vendor, sqlx::Error> {
    Ok(Vendor {
        id: row.try_get("id")?,
        vendor_code: row.try_get("vendor_code")?,
        vendor_name: row.try_get("vendor_name")?,
        adapter_class: row.try_get("adapter_class")?,
        protocol: row.try_get("protocol")?,
        status: row.try_get("status")?,
        enabled_at: row
            .try_get::<Option<PrimitiveDateTime>, _>("enabled_at")?
            .map(PrimitiveDateTime::assume_utc),
        created_at: row
            .try_get::<PrimitiveDateTime, _>("created_at")?
            .assume_utc(),
        updated_at: row
            .try_get::<PrimitiveDateTime, _>("updated_at")?
            .assume_utc(),
    })
}

fn bad_request(id: &RequestId, message: &str) -> Response {
    respond(id, StatusCode::BAD_REQUEST, 1005, message, Value::Null)
}

fn failure(id: &RequestId, error: VendorError) -> Response {
    match error {
        VendorError::Conflict(message) => {
            respond(id, StatusCode::CONFLICT, 2009, message, Value::Null)
        }
        VendorError::Unsupported => bad_request(id, UNSUPPORTED),
        VendorError::Storage(sqlx::Error::RowNotFound) => {
            respond(id, StatusCode::NOT_FOUND, 1004, "厂商不存在", Value::Null)
        }
        VendorError::Storage(error)
            if error
                .as_database_error()
                .is_some_and(|error| error.is_unique_violation()) =>
        {
            respond(
                id,
                StatusCode::CONFLICT,
                2009,
                "厂商编码已存在",
                Value::Null,
            )
        }
        VendorError::Storage(error) => {
            tracing::warn!(%error, "厂商数据操作失败");
            respond(
                id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "厂商管理暂时不可用",
                Value::Null,
            )
        }
    }
}
