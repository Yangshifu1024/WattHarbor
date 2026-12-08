//! Central 的开发示例，保留旧数据的身份、冻结方案与结算回执。

use std::path::PathBuf;

use anyhow::{Context, Result};
use backend_infra::mysql::{self, Isolation, PoolLimits};
use clap::Args;
use serde::Deserialize;
use serde_json::{Value, json};
use sqlx::{MySql, Transaction, types::Json};
use time::{
    Date, Duration, OffsetDateTime, UtcOffset, format_description,
    format_description::well_known::Rfc3339,
};
use uuid::Uuid;

use crate::{
    charging::{
        calculation_number,
        pricing::{self, Meter, Scheme, first_package_spec},
    },
    snowflake,
};

const STATION: &str = "demo_示例站点-望京SOHO";
const DEVICE: &str = "demo_DC589-0001";
const TEMPLATE: &str = "demo_完整充电方案";
const OPENID_PATTERN: &str = "demo!_%";

#[derive(Args)]
pub(crate) struct Config {
    #[arg(
        long,
        env = "DATABASE_URL_CENTRAL",
        hide = true,
        hide_env_values = true
    )]
    database_url: String,
    #[arg(long, env = "MYSQL_CA_PATH")]
    mysql_ca: PathBuf,
    /// 只移除已有示例。
    #[arg(long)]
    clean: bool,
    /// 固定造数时刻以便比较开发数据。
    #[arg(long, env = "BASELINE_NOW")]
    baseline_now: Option<String>,
}

#[derive(Deserialize)]
struct DemoUser {
    openid: String,
    nickname: Option<String>,
    phone: Option<String>,
    gender: String,
    status: String,
    #[serde(default)]
    balance: i64,
    #[serde(default)]
    frozen: i64,
    #[serde(default)]
    faults: u8,
    days_ago: i64,
    login_days: Option<i64>,
    #[serde(default)]
    orders: Vec<DemoOrder>,
}

#[derive(Deserialize)]
struct DemoOrder {
    days_ago: i64,
    business_status: String,
    #[serde(default)]
    payment_status: Option<String>,
    wh: u32,
    cents: i64,
}

pub(crate) async fn run(config: Config) -> Result<()> {
    let db = mysql::connect(
        &config.database_url,
        &config.mysql_ca,
        PoolLimits::default(),
        Isolation::ReadCommitted,
    )
    .await?;
    let mut tx = db.begin().await?;
    // 两次造数共用现有序列行锁，防止并发清理刚提交的示例关联。
    sqlx::query("SELECT id FROM snowflake_state WHERE id=1 FOR UPDATE")
        .fetch_one(&mut *tx)
        .await?;
    remove(&mut tx).await.context("删除开发示例")?;
    if config.clean {
        tx.commit().await?;
        println!("示例数据已清理");
        return Ok(());
    }
    let now = fixture_time(config.baseline_now);
    let users: Vec<DemoUser> = serde_json::from_str(include_str!("dev_seed/users.json"))?;
    let site = site(&mut tx).await.context("创建示例站点、设备和方案")?;
    let stamp =
        format_description::parse_borrowed::<2>("[year][month][day][hour][minute][second]")?;
    for (index, user) in users.iter().enumerate() {
        let first = now - Duration::days(user.days_ago);
        let last_login = user.login_days.map(|days| now - Duration::days(days));
        let id = snowflake::next(&mut tx).await?;
        sqlx::query("INSERT INTO user(id,openid,nickname,phone,gender,status,first_seen_at,last_login_at,created_at)
                     VALUES (?,?,?,?,?,?,?,?,?)")
            .bind(id).bind(&user.openid).bind(&user.nickname).bind(&user.phone)
            .bind(&user.gender).bind(&user.status).bind(first).bind(last_login).bind(first)
            .execute(&mut *tx).await?;
        sqlx::query(
            "INSERT INTO wallet_account(user_id,balance_cents,frozen_cents,status,created_at)
                     VALUES (?,?,?,'active',?)",
        )
        .bind(id)
        .bind(user.balance)
        .bind(user.frozen)
        .bind(first)
        .execute(&mut *tx)
        .await?;
        for order in &user.orders {
            let created = now - Duration::days(order.days_ago) - Duration::seconds(index as i64);
            let stamp = created
                .to_offset(UtcOffset::from_hms(8, 0, 0)?)
                .format(&stamp)?;
            let order_no = format!("C{stamp}{DEVICE}01");
            site.order(&mut tx, id, &user.openid, order, created, &order_no)
                .await
                .context("创建示例订单")?;
        }
        for (index, (kind, status)) in [
            ("mechanical", "open"),
            ("communication", "dispatched"),
            ("electrical", "fixed"),
        ]
        .into_iter()
        .take(usize::from(user.faults))
        .enumerate()
        {
            let description = format!("示例报障单 #{}：扫码后无法启动充电", index + 1);
            sqlx::query("INSERT INTO device_fault_report(device_id,user_id,report_source,fault_type,description,status,created_at)
                         VALUES (?,?,'user',?,?,?,?)")
                .bind(DEVICE).bind(id).bind(kind).bind(description).bind(status)
                .bind(first+Duration::days(index as i64+1)).execute(&mut *tx).await?;
        }
    }
    tx.commit().await?;
    let orders = users.iter().map(|user| user.orders.len()).sum::<usize>();
    println!(
        "示例数据写入完成：{} 位充电用户、{orders} 笔订单、1 个站点、1 台设备",
        users.len()
    );
    println!("清理命令：central dev-seed --clean");
    Ok(())
}

fn fixture_time(raw: Option<String>) -> OffsetDateTime {
    if let Some(raw) = raw.as_deref().map(str::trim).filter(|raw| !raw.is_empty()) {
        match OffsetDateTime::parse(raw, &Rfc3339) {
            Ok(value) => return value.to_offset(UtcOffset::UTC),
            Err(error) => eprintln!("BASELINE_NOW 格式无效，已回退到当前时间：{error}"),
        }
    }
    OffsetDateTime::now_utc()
}

async fn remove(tx: &mut Transaction<'_, MySql>) -> sqlx::Result<()> {
    for (query, value) in [
        (
            "DELETE FROM charge_fee_receipt WHERE charge_order_id IN (SELECT id FROM charge_order WHERE device_id=?)",
            DEVICE,
        ),
        (
            "DELETE FROM charge_order_pricing WHERE charge_order_id IN (SELECT id FROM charge_order WHERE device_id=?)",
            DEVICE,
        ),
        (
            "DELETE FROM payment_order WHERE user_id IN (SELECT id FROM user WHERE openid LIKE ? ESCAPE '!')",
            OPENID_PATTERN,
        ),
        (
            "DELETE FROM charge_payment_intent WHERE openid LIKE ? ESCAPE '!'",
            OPENID_PATTERN,
        ),
        ("DELETE FROM device_fault_report WHERE device_id=?", DEVICE),
        ("DELETE FROM charge_order WHERE device_id=?", DEVICE),
        (
            "DELETE FROM coupon_grant WHERE user_id IN (SELECT id FROM user WHERE openid LIKE ? ESCAPE '!')",
            OPENID_PATTERN,
        ),
        (
            "DELETE FROM wallet_account WHERE user_id IN (SELECT id FROM user WHERE openid LIKE ? ESCAPE '!')",
            OPENID_PATTERN,
        ),
        (
            "DELETE FROM user WHERE openid LIKE ? ESCAPE '!'",
            OPENID_PATTERN,
        ),
        (
            "DELETE FROM pricing_rule WHERE station_id IN (SELECT id FROM station WHERE name=?)",
            STATION,
        ),
        ("DELETE FROM pricing_template WHERE name=?", TEMPLATE),
        ("DELETE FROM device_meta WHERE device_id=?", DEVICE),
        ("DELETE FROM station WHERE name=?", STATION),
    ] {
        sqlx::query(query).bind(value).execute(&mut **tx).await?;
    }
    Ok(())
}

struct Site {
    id: u64,
    rule: u64,
}

async fn site(tx: &mut Transaction<'_, MySql>) -> Result<Site> {
    let id = sqlx::query(
        "INSERT INTO station(name,address,longitude,latitude,contact_phone,status)
         VALUES (?,'北京市朝阳区望京SOHO T1 楼 B1',116.48100000,39.99600000,'010-88880000','active')",
    ).bind(STATION).execute(&mut **tx).await?.last_insert_id();
    sqlx::query(
        "INSERT INTO device_meta(device_id,station_id,model,serial_no,status,charge_mode,protocol_adapter)
         VALUES (?,?,'DC589 8路充电桩',?,'enabled','server_energy','dc589')",
    ).bind(DEVICE).bind(id).bind(DEVICE).execute(&mut **tx).await?;
    let scheme = scheme(json!({
        "name":TEMPLATE,"remark":"开发示例，设备能力需实测核验后才能启动",
        "amount":{"algorithm":"server_realtime_power","periods":[{"end_minute":1440,"tiers":[
            {"max_watts":200,"electric_cents":80,"service_cents":40},
            {"max_watts":9990,"electric_cents":160,"service_cents":80}
        ]}]},
        "energy":{"electric_cents":80,"service_cents":20},
        "packages":[{"id":1,"name":"3元金额","mode":"amount","price_cents":300},
            {"id":2,"name":"120分钟","mode":"duration","price_cents":200,"minutes":120},
            {"id":3,"name":"3度","mode":"energy","price_cents":300,"kwh":3}],
        "card":{"package_id":2,"max_minutes":600},
    }))?;
    let snapshot = first_package_spec(&scheme)?;
    let template = sqlx::query(
        "INSERT INTO pricing_template(name,spec_json,display_json,status,version) VALUES (?,?,?,'active',1)",
    ).bind(TEMPLATE).bind(&snapshot).bind(Json(&scheme.display)).execute(&mut **tx).await?.last_insert_id();
    let rule = sqlx::query(
        "INSERT INTO pricing_rule(name,station_id,template_id,spec_json,status,version,channel)
         VALUES (?,?,?,?,'active',1,'default')",
    )
    .bind(TEMPLATE)
    .bind(id)
    .bind(template)
    .bind(snapshot)
    .execute(&mut **tx)
    .await?
    .last_insert_id();
    Ok(Site { id, rule })
}

fn scheme(mut input: Value) -> Result<Scheme> {
    input["display"] = json!({"show_energy":true,"show_power":true,"show_fee_split":true,
                             "fee_split_inline":true,"show_fee_on_end":true,"show_method":true});
    let mut scheme: Scheme = serde_json::from_value(input)?;
    scheme.normalize();
    scheme.validate_input().map_err(anyhow::Error::msg)?;
    Ok(scheme)
}

impl Site {
    async fn order(
        &self,
        tx: &mut Transaction<'_, MySql>,
        user: u64,
        openid: &str,
        order: &DemoOrder,
        created: OffsetDateTime,
        number: &str,
    ) -> Result<()> {
        let ended = (order.business_status == "completed").then_some(created + Duration::hours(1));
        let total = (order.cents > 0).then_some(order.cents);
        let month = Date::from_calendar_date(created.year(), created.month(), 1)?;
        let quantity = format!("{}.{:04}", order.wh / 1000, (order.wh % 1000) * 10);
        let payment_status =
            order
                .payment_status
                .as_deref()
                .unwrap_or(if order.business_status == "cancelled" {
                    "pending"
                } else {
                    "paid"
                });
        let id = sqlx::query(
            "INSERT INTO charge_order(order_no,user_id,device_id,port_no,business_status,payment_status,started_at,ended_at,charged_kwh,
             charged_seconds,electric_cents,service_cents,total_cents,created_month,created_at)
             VALUES (?,?,?,1,?,?,?,?,?,3600,?,?,?, ?,?)",
        ).bind(number).bind(user).bind(DEVICE).bind(&order.business_status).bind(payment_status).bind(created).bind(ended)
         .bind(quantity).bind(total.map(|_|0)).bind(total).bind(total).bind(month).bind(created)
         .execute(&mut **tx).await?.last_insert_id();
        let (price, minutes, paid, refunded, status) = match payment_status {
            "pending" => (200, 60u16, 0, 0, "closed"),
            "partial_refunded" => (
                order.cents * 2,
                120,
                order.cents * 2,
                order.cents,
                "partial_refunded",
            ),
            "refunded" => (
                total.unwrap_or(200),
                60,
                total.unwrap_or(200),
                total.unwrap_or(200),
                "refunded",
            ),
            _ => (total.unwrap_or(200), 60, total.unwrap_or(200), 0, "paid"),
        };
        let merchant = format!("P{}", snowflake::next(tx).await?);
        let payment_id = sqlx::query(
            "INSERT INTO payment_order(order_no,biz_type,biz_id,user_id,pay_method,total_cents,
             paid_cents,refunded_cents,status,created_month) VALUES (?,'charge',?,?,'balance',?,?,?,?,?)",
        ).bind(&merchant).bind(id).bind(user).bind(price).bind(paid).bind(refunded).bind(status)
         .bind(month).execute(&mut **tx).await?.last_insert_id();
        let port = format!("{DEVICE}:1");
        sqlx::query(
            "UPDATE charge_order SET payment_order_id=?,charge_mode=0,charge_quantity=?,port_code=?
                     WHERE id=? AND created_month=?",
        )
        .bind(payment_id)
        .bind(minutes)
        .bind(&port)
        .bind(id)
        .bind(month)
        .execute(&mut **tx)
        .await?;
        let historical = scheme(json!({
            "name":"demo_历史时长方案","packages":[{"id":1,"name":format!("{minutes}分钟"),"mode":"duration",
                                                 "price_cents":price,"minutes":minutes}],
        }))?;
        let rule = json!({"rule_id":self.rule,"station_id":self.id,"version":1,
                          "spec":serde_json::from_str::<Value>(&first_package_spec(&historical)?)?});
        let offer = historical.offers(self.rule, self.id, "")?.remove(0);
        let snapshot = json!({"rule":rule,"offer":offer});
        let intent = Uuid::new_v4().to_string();
        sqlx::query(
            "INSERT INTO charge_payment_intent(intent_id,client_request_id,merchant_order_no,payment_order_id,user_id,
             openid,device_id,port_no,port_code,station_id,pricing_rule_id,pricing_rule_version,pricing_snapshot,
             estimated_kwh,estimated_minutes,electric_cents,service_cents,total_cents,charge_mode,charge_quantity,
             status,expires_at,paid_at,created_at,charge_order_id,offer_id)
             VALUES (?,?,?,?,?,?,?,1,?,?,?,1,?,'0.000',?,0,?,?,0,?,?,?,?,?,?,?)",
        ).bind(&intent).bind(Uuid::new_v4().to_string()).bind(merchant).bind(payment_id).bind(user)
         .bind(openid).bind(DEVICE).bind(&port).bind(self.id).bind(self.rule).bind(Json(&snapshot))
         .bind(minutes).bind(price).bind(price).bind(minutes)
         .bind(if status=="closed" {"closed"} else {"paid"})
         .bind(created+Duration::minutes(15)).bind(created).bind(created).bind(id).bind(offer.id)
         .execute(&mut **tx).await?;
        sqlx::query("INSERT INTO charge_order_pricing(charge_order_id,payment_intent_id,user_id,port_code,pricing_snapshot)
                     VALUES (?,?,?,?,?)")
            .bind(id).bind(&intent).bind(user).bind(port).bind(Json(&snapshot)).execute(&mut **tx).await?;
        if let Some(ended) = ended {
            let meter = Meter {
                started_at: created,
                ended_at: ended,
                charged_wh: order.wh,
                charged_seconds: 3600,
                segments: vec![],
                review_required: false,
            };
            let fee = pricing::price(&historical, &offer, &meter)?;
            let calculation = calculation_number(number, id);
            let mut result = serde_json::to_value(fee)?;
            result["calculation_no"] = json!(calculation);
            result["source"] = json!({"charge_order_id":id,"order_no":number,"user_id":user,
                                      "rule":rule,"offer":offer,"meter":meter});
            sqlx::query("INSERT INTO charge_fee_receipt(charge_order_id,calculation_no,result_json,shortfall_cents)
                         VALUES (?,?,?,0)")
                .bind(id).bind(calculation).bind(Json(result)).execute(&mut **tx).await?;
        }
        Ok(())
    }
}
