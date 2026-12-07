//! 扫码下单的优惠计算、预占、核销与退回。
//!
//! 金额一律为整数分。折扣只在这里计算，支付意图保存结果，回调按同一公式复核。
//! 锁顺序与活动发券一致：先锁优惠券模板，再锁发放记录。过期释放先锁支付意图，再锁模板和发放记录。

use sqlx::{MySql, QueryBuilder, Row, Transaction};

use super::{Error, payment_now};

/// 报价或核销看到的券面参数。金额单位为分；percent_bp 为折扣比例的百分数乘 100。
struct Template {
    kind: String,
    fixed: Option<i64>,
    percent_bp: Option<i64>,
    threshold: i64,
}

/// 发放记录在模板锁之后的当前行。
struct Grant {
    coupon: u64,
    status: String,
    unexpired: bool,
    reserved_intent: Option<String>,
    used_by: Option<u64>,
    template: Template,
}

/// 核销入参。total 与 discount 单位为分，order_no 是已创建的充电订单号。
pub(super) struct Redemption<'a> {
    pub grant: u64,
    pub user: u64,
    pub payment: u64,
    pub intent: &'a str,
    pub total: i64,
    pub discount: i64,
    pub order_no: &'a str,
}

/// 扫码报价中的一张券。discount_cents、payable_cents 单位为分；不可用时折扣为 0，reason 说明原因。
#[derive(Debug)]
pub(super) struct Quoted {
    pub grant_id: u64,
    pub name: String,
    pub discount_type: String,
    pub discount_cents: i64,
    pub payable_cents: i64,
    pub usable: bool,
    pub reason: String,
}

#[derive(Debug)]
pub(super) enum HoldError {
    Unavailable(String),
    Storage(sqlx::Error),
}

impl From<sqlx::Error> for HoldError {
    fn from(cause: sqlx::Error) -> Self {
        Self::Storage(cause)
    }
}

#[derive(Debug)]
pub(crate) enum RestoreError {
    Conflict,
    Storage(sqlx::Error),
}

impl From<sqlx::Error> for RestoreError {
    fn from(cause: sqlx::Error) -> Self {
        Self::Storage(cause)
    }
}

/// payable_cents 由标价减去已保存折扣得到实付现金。折扣为负、或实付不足 1 分时返回 None。
pub(super) fn payable_cents(total: i64, discount: i64) -> Option<i64> {
    if discount < 0 || total <= discount {
        None
    } else {
        Some(total - discount)
    }
}

/// discount_cents 按券型计算本单折扣，单位为分。
/// total 为套餐标价。percent_bp 来自 discount_percent * 100，表示用户保留支付的比例：
/// 80.00 表示应付约为标价的 80%，四舍五入到分。实付至少 1 分，因此折扣不超过 total - 1。
/// 免时长券首版不折算现金。门槛未达到、算完没有折扣时返回错误文案，不返回 0 折扣。
pub(super) fn discount_cents(
    total: i64,
    kind: &str,
    fixed: Option<i64>,
    percent_bp: Option<i64>,
    threshold: i64,
) -> Result<i64, &'static str> {
    if total < 1 || threshold < 0 {
        return Err("优惠券参数无效");
    }
    if threshold > total {
        return Err("未达到优惠券最低消费");
    }
    let discount = match kind {
        "amount" => {
            let Some(fixed) = fixed.filter(|value| *value > 0) else {
                return Err("优惠券参数无效");
            };
            fixed.min(total - 1)
        }
        "percentage" => {
            let Some(rate) = percent_bp.filter(|rate| (1..10_000).contains(rate)) else {
                return Err("优惠券参数无效");
            };
            let keep = ((i128::from(total) * i128::from(rate) + 5_000) / 10_000) as i64;
            let keep = keep.clamp(1, total);
            total - keep
        }
        "time_free" => return Err("免时长券暂不能在下单时抵扣现金"),
        _ => return Err("优惠券参数无效"),
    };
    if discount <= 0 {
        Err("优惠后没有可抵扣金额")
    } else {
        Ok(discount)
    }
}

fn judge(total: i64, status: &str, unexpired: bool, template: &Template) -> (bool, i64, String) {
    if !unexpired || status == "expired" {
        return (false, 0, "优惠券已过期".into());
    }
    if status == "used" {
        return (false, 0, "优惠券已使用".into());
    }
    if status == "reserved" {
        return (false, 0, "该券已预占在未完成的支付中".into());
    }
    if status != "unused" {
        return (false, 0, "优惠券不可用".into());
    }
    match discount_cents(
        total,
        &template.kind,
        template.fixed,
        template.percent_bp,
        template.threshold,
    ) {
        Ok(discount) => (true, discount, String::new()),
        Err(reason) => (false, 0, reason.into()),
    }
}

/// release_expired 把已过期的待支付意图改为 expired，并交还由其预占的券。
/// 入参 user 必填；port 同时释放该端口上其他用户的过期预占，报价可不传端口。
/// 出参无业务值。事务由调用方提交。锁顺序为支付意图、优惠券模板、发放记录。
pub(super) async fn release_expired(
    tx: &mut Transaction<'_, MySql>,
    user: u64,
    port: Option<&str>,
) -> Result<(), sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT intent_id, coupon_grant_id FROM charge_payment_intent \
         WHERE status = 'initiated' AND expires_at <= UTC_TIMESTAMP(3) AND (user_id = ",
    );
    query.push_bind(user);
    if let Some(port) = port {
        query.push(" OR port_code = ").push_bind(port);
    }
    query.push(") ORDER BY intent_id");
    let found: Vec<(String, Option<u64>)> = query.build_query_as().fetch_all(&mut **tx).await?;
    if found.is_empty() {
        return Ok(());
    }
    let ids: Vec<String> = found.into_iter().map(|(id, _)| id).collect();
    let mut locked = QueryBuilder::<MySql>::new(
        "SELECT intent_id, coupon_grant_id, CAST(status AS CHAR) AS status, \
         CAST((expires_at <= UTC_TIMESTAMP(3)) AS SIGNED) AS expired FROM charge_payment_intent WHERE intent_id IN (",
    );
    let mut separated = locked.separated(", ");
    for id in &ids {
        separated.push_bind(id);
    }
    separated.push_unseparated(") ORDER BY intent_id FOR UPDATE");
    let rows = locked.build().fetch_all(&mut **tx).await?;
    let mut expired_ids = Vec::new();
    let mut grant_ids = Vec::new();
    for row in &rows {
        let status: String = row.try_get("status")?;
        let expired: i64 = row.try_get("expired")?;
        if status == "initiated" && expired == 1 {
            expired_ids.push(row.try_get::<String, _>("intent_id")?);
            if let Some(grant) = row.try_get::<Option<u64>, _>("coupon_grant_id")? {
                grant_ids.push(grant);
            }
        }
    }
    if expired_ids.is_empty() {
        return Ok(());
    }
    // coupon_grant_id 是发放记录主键。先读出模板编号，再按模板、发放记录的顺序加锁。
    grant_ids.sort_unstable();
    grant_ids.dedup();
    if !grant_ids.is_empty() {
        let mut templates =
            QueryBuilder::<MySql>::new("SELECT DISTINCT coupon_id FROM coupon_grant WHERE id IN (");
        let mut separated = templates.separated(", ");
        for id in &grant_ids {
            separated.push_bind(id);
        }
        separated.push_unseparated(") ORDER BY coupon_id");
        let mut template_ids: Vec<u64> =
            templates.build_query_scalar().fetch_all(&mut **tx).await?;
        template_ids.sort_unstable();
        template_ids.dedup();
        if !template_ids.is_empty() {
            let mut coupons = QueryBuilder::<MySql>::new("SELECT id FROM coupon WHERE id IN (");
            let mut separated = coupons.separated(", ");
            for id in &template_ids {
                separated.push_bind(id);
            }
            separated.push_unseparated(") ORDER BY id FOR UPDATE");
            let _: Vec<u64> = coupons.build_query_scalar().fetch_all(&mut **tx).await?;
        }
        let mut grants = QueryBuilder::<MySql>::new(
            "SELECT id, reserved_intent_id FROM coupon_grant WHERE id IN (",
        );
        let mut separated = grants.separated(", ");
        for id in &grant_ids {
            separated.push_bind(id);
        }
        separated.push_unseparated(") ORDER BY id FOR UPDATE");
        let locked = grants.build().fetch_all(&mut **tx).await?;
        for row in locked {
            let grant: u64 = row.try_get("id")?;
            let reserved: Option<String> = row.try_get("reserved_intent_id")?;
            if reserved
                .as_ref()
                .is_some_and(|intent| expired_ids.contains(intent))
            {
                sqlx::query(
                    "UPDATE coupon_grant SET status = 'unused', reserved_intent_id = NULL \
                     WHERE id = ? AND status = 'reserved' AND reserved_intent_id = ?",
                )
                .bind(grant)
                .bind(reserved)
                .execute(&mut **tx)
                .await?;
            }
        }
    }
    for id in &expired_ids {
        sqlx::query(
            "UPDATE charge_payment_intent SET status = 'expired' \
             WHERE intent_id = ? AND status = 'initiated' AND expires_at <= UTC_TIMESTAMP(3)",
        )
        .bind(id)
        .execute(&mut **tx)
        .await?;
    }
    Ok(())
}

/// list_for_checkout 读取用户尚未用掉的券，并给出服务端折扣与不可用原因。
/// total 为本次套餐标价，单位分。调用前应已释放过期预占。不出锁，调用方提交事务。
pub(super) async fn list_for_checkout(
    tx: &mut Transaction<'_, MySql>,
    user: u64,
    total: i64,
) -> Result<Vec<Quoted>, sqlx::Error> {
    let now = payment_now();
    let rows = sqlx::query(
        "SELECT g.id AS grant_id, c.name, CAST(g.status AS CHAR) AS status, g.expired_at > ? AS unexpired, \
         CAST(c.discount_type AS CHAR) AS discount_type, c.discount_value_cents, \
         CAST(c.discount_percent * 100 AS SIGNED) AS percent_bp, c.min_charge_cents \
         FROM coupon_grant g JOIN coupon c ON c.id = g.coupon_id AND c.deleted_at IS NULL AND c.status = 'active' \
         WHERE g.user_id = ? AND g.deleted_at IS NULL AND g.status IN ('unused', 'reserved') \
         AND g.expired_at > ? ORDER BY g.expired_at, g.id LIMIT 100",
    )
    .bind(now)
    .bind(user)
    .bind(now)
    .fetch_all(&mut **tx)
    .await?;
    let mut items = Vec::with_capacity(rows.len());
    for row in rows {
        let template = Template {
            kind: row.try_get("discount_type")?,
            fixed: row.try_get("discount_value_cents")?,
            percent_bp: row.try_get("percent_bp")?,
            threshold: row.try_get("min_charge_cents")?,
        };
        let status: String = row.try_get("status")?;
        let unexpired: bool = row.try_get("unexpired")?;
        let (usable, discount, reason) = judge(total, &status, unexpired, &template);
        let payable = if usable {
            payable_cents(total, discount).unwrap_or(total)
        } else {
            total.max(0)
        };
        items.push(Quoted {
            grant_id: row.try_get("grant_id")?,
            name: row.try_get("name")?,
            discount_type: template.kind,
            discount_cents: discount,
            payable_cents: payable,
            usable,
            reason,
        });
    }
    Ok(items)
}

/// prepare_hold 锁定本人未使用的券并返回将写入意图的折扣，单位为分。
/// 不修改发放记录。调用方插入意图后必须 mark_reserved，并在同一事务提交。
pub(super) async fn prepare_hold(
    tx: &mut Transaction<'_, MySql>,
    user: u64,
    grant: u64,
    total: i64,
) -> Result<i64, HoldError> {
    let grant = lock_grant(tx, grant, user).await?;
    if grant.status != "unused" || !grant.unexpired {
        return Err(HoldError::Unavailable(hold_block_reason(
            &grant.status,
            grant.unexpired,
        )));
    }
    discount_cents(
        total,
        &grant.template.kind,
        grant.template.fixed,
        grant.template.percent_bp,
        grant.template.threshold,
    )
    .map_err(|reason| HoldError::Unavailable(reason.into()))
}

fn hold_block_reason(status: &str, unexpired: bool) -> String {
    if !unexpired || status == "expired" {
        "优惠券已过期".into()
    } else if status == "reserved" {
        "该券已预占在未完成的支付中".into()
    } else if status == "used" {
        "优惠券已使用".into()
    } else {
        "优惠券不可用".into()
    }
}

/// mark_reserved 把已锁定的未使用券改为 reserved，并记下支付意图。
/// intent 为本次 charge_payment_intent.intent_id。影响行数不是 1 时表示券已被别人占用。
pub(super) async fn mark_reserved(
    tx: &mut Transaction<'_, MySql>,
    user: u64,
    grant: u64,
    intent: &str,
) -> Result<(), HoldError> {
    let updated = sqlx::query(
        "UPDATE coupon_grant SET status = 'reserved', reserved_intent_id = ? \
         WHERE id = ? AND user_id = ? AND status = 'unused' AND deleted_at IS NULL",
    )
    .bind(intent)
    .bind(grant)
    .bind(user)
    .execute(&mut **tx)
    .await?;
    if updated.rows_affected() == 1 {
        Ok(())
    } else {
        Err(HoldError::Unavailable("该券已预占在未完成的支付中".into()))
    }
}

/// redeem 在支付成功且订单号已分配后核销预占券。
/// 同一支付单重复调用时，核销记录的券、用户、折扣和订单号必须与首次一致。
/// 折扣与 prepare_hold 使用同一公式；与意图中保存的折扣不一致则整笔回滚。
/// 已在支付窗口内成功预占并完成渠道扣款时，不再因窗口期内模板停用或刚好过有效期而阻断建单。
pub(super) async fn redeem(
    tx: &mut Transaction<'_, MySql>,
    redemption: Redemption<'_>,
) -> Result<(), Error> {
    let grant = lock_grant_for_settlement(tx, redemption.grant, redemption.user)
        .await
        .map_err(|_| Error::Coupon)?;
    if grant.status == "used" && grant.used_by == Some(redemption.payment) {
        return existing_redemption(tx, &grant, &redemption).await;
    }
    if grant.status != "reserved" || grant.reserved_intent.as_deref() != Some(redemption.intent) {
        return Err(Error::Coupon);
    }
    let discount = discount_cents(
        redemption.total,
        &grant.template.kind,
        grant.template.fixed,
        grant.template.percent_bp,
        grant.template.threshold,
    )
    .map_err(|_| Error::Coupon)?;
    if discount != redemption.discount || payable_cents(redemption.total, discount).is_none() {
        return Err(Error::Coupon);
    }
    let now = payment_now();
    let updated = sqlx::query(
        "UPDATE coupon_grant SET status = 'used', reserved_intent_id = NULL, \
         used_payment_order_id = ?, used_at = ? \
         WHERE id = ? AND user_id = ? AND status = 'reserved' AND reserved_intent_id = ?",
    )
    .bind(redemption.payment)
    .bind(now)
    .bind(redemption.grant)
    .bind(redemption.user)
    .bind(redemption.intent)
    .execute(&mut **tx)
    .await?;
    if updated.rows_affected() != 1 {
        return Err(Error::Coupon);
    }
    insert_redemption(tx, grant.coupon, &redemption).await
}

async fn existing_redemption(
    tx: &mut Transaction<'_, MySql>,
    grant: &Grant,
    redemption: &Redemption<'_>,
) -> Result<(), Error> {
    let existing: Option<(u64, u64, i64, String)> = sqlx::query_as(
        "SELECT coupon_id, user_id, discount_cents, order_no FROM coupon_redemption \
         WHERE biz_type = 'charge' AND biz_id = ? FOR UPDATE",
    )
    .bind(redemption.payment)
    .fetch_optional(&mut **tx)
    .await?;
    if existing
        == Some((
            grant.coupon,
            redemption.user,
            redemption.discount,
            redemption.order_no.to_owned(),
        ))
    {
        Ok(())
    } else {
        Err(Error::Coupon)
    }
}

async fn insert_redemption(
    tx: &mut Transaction<'_, MySql>,
    coupon: u64,
    redemption: &Redemption<'_>,
) -> Result<(), Error> {
    let inserted = sqlx::query(
        "INSERT INTO coupon_redemption (coupon_id, user_id, biz_type, biz_id, discount_cents, order_no) \
         VALUES (?, ?, 'charge', ?, ?, ?)",
    )
    .bind(coupon)
    .bind(redemption.user)
    .bind(redemption.payment)
    .bind(redemption.discount)
    .bind(redemption.order_no)
    .execute(&mut **tx)
    .await;
    match inserted {
        Ok(_) => Ok(()),
        Err(sqlx::Error::Database(error)) if error.is_unique_violation() => {
            let grant = Grant {
                coupon,
                status: "used".into(),
                unexpired: true,
                reserved_intent: None,
                used_by: Some(redemption.payment),
                template: Template {
                    kind: String::new(),
                    fixed: None,
                    percent_bp: None,
                    threshold: 0,
                },
            };
            existing_redemption(tx, &grant, redemption).await
        }
        Err(error) => Err(error.into()),
    }
}

/// release_reservation 在迟到支付未建单时交还预占。意图行须已由调用方锁定。
/// 仅在券仍由当前 intent 预占时释回未使用；若已被提前释放并复用、过期或被其他支付核销，
/// 不阻断当前迟到支付的现金退款；仅在已被同一 payment 核销时返回冲突。
pub(super) async fn release_reservation(
    tx: &mut Transaction<'_, MySql>,
    grant: u64,
    user: u64,
    intent: &str,
    payment: u64,
) -> Result<(), Error> {
    let Some(coupon) = grant_coupon(tx, grant, user).await? else {
        return Ok(());
    };
    if !lock_coupon_any(tx, coupon).await? {
        return Ok(());
    }
    let Some(row) = sqlx::query(
        "SELECT CAST(status AS CHAR) AS status, reserved_intent_id, used_payment_order_id \
         FROM coupon_grant \
         WHERE id = ? AND user_id = ? AND coupon_id = ? AND deleted_at IS NULL FOR UPDATE",
    )
    .bind(grant)
    .bind(user)
    .bind(coupon)
    .fetch_optional(&mut **tx)
    .await?
    else {
        return Ok(());
    };
    let status: String = row.try_get("status")?;
    let reserved: Option<String> = row.try_get("reserved_intent_id")?;
    let used_by: Option<u64> = row.try_get("used_payment_order_id")?;
    if used_by == Some(payment) {
        return Err(Error::Conflict);
    }
    if status != "reserved" || reserved.as_deref() != Some(intent) {
        return Ok(());
    }
    let updated = sqlx::query(
        "UPDATE coupon_grant SET status = 'unused', reserved_intent_id = NULL \
         WHERE id = ? AND user_id = ? AND status = 'reserved' AND reserved_intent_id = ?",
    )
    .bind(grant)
    .bind(user)
    .bind(intent)
    .execute(&mut **tx)
    .await?;
    if updated.rows_affected() == 1 {
        Ok(())
    } else {
        Err(Error::Conflict)
    }
}

/// restore_full_refund 在启动失败且将退回全部实付现金时，把已核销的券退回未使用。
/// 入参 order_no 必须与核销记录一致。出参 true 表示本次退回了一张券。没有用券时返回 false。
/// 调用方已锁定订单和支付。本函数接着锁模板（不因模板停用或软删而阻断退现金）与发放记录，并删除对应核销行。
pub(crate) async fn restore_full_refund(
    tx: &mut Transaction<'_, MySql>,
    payment: u64,
    user: u64,
    order_no: &str,
) -> Result<bool, RestoreError> {
    let found: Option<(u64, u64)> = sqlx::query_as(
        "SELECT id, coupon_id FROM coupon_grant \
         WHERE used_payment_order_id = ? AND user_id = ? AND deleted_at IS NULL",
    )
    .bind(payment)
    .bind(user)
    .fetch_optional(&mut **tx)
    .await?;
    let Some((grant, coupon)) = found else {
        return Ok(false);
    };
    if !lock_coupon_any(tx, coupon).await? {
        return Err(RestoreError::Conflict);
    }
    let status: String = sqlx::query_scalar(
        "SELECT CAST(status AS CHAR) FROM coupon_grant \
         WHERE id = ? AND user_id = ? AND coupon_id = ? AND used_payment_order_id = ? \
         AND deleted_at IS NULL FOR UPDATE",
    )
    .bind(grant)
    .bind(user)
    .bind(coupon)
    .bind(payment)
    .fetch_optional(&mut **tx)
    .await?
    .ok_or(RestoreError::Conflict)?;
    if status != "used" {
        return Err(RestoreError::Conflict);
    }
    let removed = sqlx::query(
        "DELETE FROM coupon_redemption WHERE biz_type = 'charge' AND biz_id = ? \
         AND coupon_id = ? AND user_id = ? AND order_no = ?",
    )
    .bind(payment)
    .bind(coupon)
    .bind(user)
    .bind(order_no)
    .execute(&mut **tx)
    .await?;
    if removed.rows_affected() != 1 {
        return Err(RestoreError::Conflict);
    }
    let updated = sqlx::query(
        "UPDATE coupon_grant SET status = 'unused', reserved_intent_id = NULL, \
         used_payment_order_id = NULL, used_at = NULL \
         WHERE id = ? AND user_id = ? AND status = 'used' AND used_payment_order_id = ?",
    )
    .bind(grant)
    .bind(user)
    .bind(payment)
    .execute(&mut **tx)
    .await?;
    if updated.rows_affected() == 1 {
        Ok(true)
    } else {
        Err(RestoreError::Conflict)
    }
}

async fn lock_grant(
    tx: &mut Transaction<'_, MySql>,
    grant: u64,
    user: u64,
) -> Result<Grant, HoldError> {
    lock_grant_inner(tx, grant, user, true).await
}

async fn lock_grant_for_settlement(
    tx: &mut Transaction<'_, MySql>,
    grant: u64,
    user: u64,
) -> Result<Grant, HoldError> {
    lock_grant_inner(tx, grant, user, false).await
}

async fn lock_grant_inner(
    tx: &mut Transaction<'_, MySql>,
    grant: u64,
    user: u64,
    require_active_template: bool,
) -> Result<Grant, HoldError> {
    let coupon = grant_coupon(tx, grant, user)
        .await?
        .ok_or_else(|| HoldError::Unavailable("优惠券不存在或已失效".into()))?;
    let locked = if require_active_template {
        lock_coupon(tx, coupon).await
    } else {
        lock_coupon_any(tx, coupon).await
    };
    match locked {
        Ok(true) => {}
        Ok(false) => return Err(HoldError::Unavailable("优惠券不存在或已失效".into())),
        Err(error) => return Err(HoldError::Storage(error)),
    }
    let now = payment_now();
    let sql = if require_active_template {
        "SELECT g.coupon_id, CAST(g.status AS CHAR) AS status, g.expired_at > ? AS unexpired, \
         g.reserved_intent_id, g.used_payment_order_id, CAST(c.discount_type AS CHAR) AS discount_type, \
         c.discount_value_cents, CAST(c.discount_percent * 100 AS SIGNED) AS percent_bp, \
         c.min_charge_cents \
         FROM coupon_grant g JOIN coupon c ON c.id = g.coupon_id AND c.deleted_at IS NULL AND c.status = 'active' \
         WHERE g.id = ? AND g.user_id = ? AND g.coupon_id = ? AND g.deleted_at IS NULL FOR UPDATE"
    } else {
        "SELECT g.coupon_id, CAST(g.status AS CHAR) AS status, g.expired_at > ? AS unexpired, \
         g.reserved_intent_id, g.used_payment_order_id, CAST(c.discount_type AS CHAR) AS discount_type, \
         c.discount_value_cents, CAST(c.discount_percent * 100 AS SIGNED) AS percent_bp, \
         c.min_charge_cents \
         FROM coupon_grant g JOIN coupon c ON c.id = g.coupon_id \
         WHERE g.id = ? AND g.user_id = ? AND g.coupon_id = ? AND g.deleted_at IS NULL FOR UPDATE"
    };
    sqlx::query(sql)
        .bind(now)
        .bind(grant)
        .bind(user)
        .bind(coupon)
        .try_map(|row: sqlx::mysql::MySqlRow| {
            Ok(Grant {
                coupon: row.try_get("coupon_id")?,
                status: row.try_get("status")?,
                unexpired: row.try_get("unexpired")?,
                reserved_intent: row.try_get("reserved_intent_id")?,
                used_by: row.try_get("used_payment_order_id")?,
                template: Template {
                    kind: row.try_get("discount_type")?,
                    fixed: row.try_get("discount_value_cents")?,
                    percent_bp: row.try_get("percent_bp")?,
                    threshold: row.try_get("min_charge_cents")?,
                },
            })
        })
        .fetch_optional(&mut **tx)
        .await?
        .ok_or_else(|| HoldError::Unavailable("优惠券不存在或已失效".into()))
}

async fn grant_coupon(
    tx: &mut Transaction<'_, MySql>,
    grant: u64,
    user: u64,
) -> Result<Option<u64>, sqlx::Error> {
    sqlx::query_scalar(
        "SELECT coupon_id FROM coupon_grant WHERE id = ? AND user_id = ? AND deleted_at IS NULL",
    )
    .bind(grant)
    .bind(user)
    .fetch_optional(&mut **tx)
    .await
}

async fn lock_coupon(tx: &mut Transaction<'_, MySql>, coupon: u64) -> Result<bool, sqlx::Error> {
    let locked: Option<u64> = sqlx::query_scalar(
        "SELECT id FROM coupon WHERE id = ? AND deleted_at IS NULL AND status = 'active' FOR UPDATE",
    )
    .bind(coupon)
    .fetch_optional(&mut **tx)
    .await?;
    Ok(locked.is_some())
}

async fn lock_coupon_any(
    tx: &mut Transaction<'_, MySql>,
    coupon: u64,
) -> Result<bool, sqlx::Error> {
    let locked: Option<u64> = sqlx::query_scalar("SELECT id FROM coupon WHERE id = ? FOR UPDATE")
        .bind(coupon)
        .fetch_optional(&mut **tx)
        .await?;
    Ok(locked.is_some())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn amount_and_percentage_discounts_leave_at_least_one_cent() {
        assert_eq!(discount_cents(1_000, "amount", Some(300), None, 0), Ok(300));
        assert_eq!(
            discount_cents(1_000, "amount", Some(5_000), None, 0),
            Ok(999)
        );
        assert_eq!(
            discount_cents(1_000, "amount", Some(300), None, 2_000),
            Err("未达到优惠券最低消费")
        );
        assert_eq!(
            discount_cents(1_000, "percentage", None, Some(8_000), 0),
            Ok(200)
        );
        assert_eq!(
            discount_cents(1, "amount", Some(50), None, 0),
            Err("优惠后没有可抵扣金额")
        );
        assert_eq!(
            discount_cents(1_000, "time_free", None, None, 0),
            Err("免时长券暂不能在下单时抵扣现金")
        );
        assert_eq!(payable_cents(1_000, 999), Some(1));
        assert_eq!(payable_cents(1_000, 1_000), None);
    }

    #[test]
    fn percentage_rounds_half_up_before_keeping_one_cent() {
        // 10 分的 33.33% 保留额：(10 * 3333 + 5000) / 10000 = 3，折扣 7 分。
        assert_eq!(
            discount_cents(10, "percentage", None, Some(3_333), 0),
            Ok(7)
        );
    }
}
