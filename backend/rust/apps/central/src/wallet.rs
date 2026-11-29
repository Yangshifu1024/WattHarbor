//! 钱包余额和流水共用调用方持有的用户钱包行锁。

pub(crate) mod refund;
pub(crate) mod risk;

use sqlx::{MySql, Transaction};

pub struct LockedWallet {
    id: u64,
    user: u64,
    balance: i64,
    frozen: i64,
    status: String,
}

struct Movement<'a> {
    number: &'a str,
    kind: &'a str,
    reference: &'a str,
    reason: &'a str,
}

#[derive(Debug, thiserror::Error)]
pub enum Error {
    #[error("钱包金额超出账本范围")]
    InvalidBalance,
    #[error("钱包持久化失败")]
    Storage(#[from] sqlx::Error),
}

/// 在写会话、订单或支付单前锁钱包，确保同一用户的资金变更串行。
pub async fn lock(tx: &mut Transaction<'_, MySql>, user: u64) -> Result<LockedWallet, sqlx::Error> {
    let (id, balance, frozen, status) = sqlx::query_as(
        "SELECT id, balance_cents, frozen_cents, CAST(status AS CHAR)
         FROM wallet_account WHERE user_id = ? AND deleted_at IS NULL LIMIT 1 FOR UPDATE",
    )
    .bind(user)
    .fetch_one(&mut **tx)
    .await?;
    Ok(LockedWallet {
        id,
        user,
        balance,
        frozen,
        status,
    })
}

impl LockedWallet {
    pub fn id(&self) -> u64 {
        self.id
    }

    pub(crate) fn active(&self) -> bool {
        self.status == "active"
    }

    pub(crate) fn available(&self) -> i64 {
        self.balance.saturating_sub(self.frozen).max(0)
    }

    /// 申请在整笔金额可分摊时才预占，进渠道前账面余额保持原值。
    async fn reserve_refund(
        &mut self,
        tx: &mut Transaction<'_, MySql>,
        cents: i64,
    ) -> Result<(), Error> {
        if cents <= 0 || self.frozen < 0 || cents > self.available() {
            return Err(Error::InvalidBalance);
        }
        let frozen = self
            .frozen
            .checked_add(cents)
            .ok_or(Error::InvalidBalance)?;
        sqlx::query(
            "UPDATE wallet_account SET frozen_cents = ?, version = version + 1 WHERE id = ?",
        )
        .bind(frozen)
        .bind(self.id)
        .execute(&mut **tx)
        .await?;
        self.frozen = frozen;
        Ok(())
    }

    /// 渠道已确认成功时同时冲减预占和余额，确认关闭时只解除预占。
    pub async fn finish_channel_refund(
        &mut self,
        tx: &mut Transaction<'_, MySql>,
        cents: i64,
        succeeded: Option<&str>,
    ) -> Result<(), Error> {
        if cents <= 0 || self.frozen < cents || self.balance < self.frozen {
            return Err(Error::InvalidBalance);
        }
        let balance = self.balance - if succeeded.is_some() { cents } else { 0 };
        let frozen = self.frozen - cents;
        sqlx::query(
            "UPDATE wallet_account SET balance_cents = ?, frozen_cents = ?, version = version + 1 WHERE id = ?",
        ).bind(balance).bind(frozen).bind(self.id).execute(&mut **tx).await?;
        if let Some(refund) = succeeded {
            sqlx::query(
                "INSERT INTO wallet_txn (txn_no, user_id, wallet_account_id, direction, amount_cents, balance_after_cents, biz_type, biz_ref, note, created_month) \
                 VALUES (?, ?, ?, 'out', ?, ?, 'refund', ?, 'provider refund succeeded', UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)",
            ).bind(format!("RF{refund}")).bind(self.user).bind(self.id).bind(cents).bind(balance).bind(refund)
                .execute(&mut **tx).await?;
        }
        self.balance = balance;
        self.frozen = frozen;
        Ok(())
    }

    /// 退回已支付的余额，以稳定退款号记流水。冻结钱包同样可接收退款，冻结金额保持原值。
    pub async fn refund(
        &mut self,
        tx: &mut Transaction<'_, MySql>,
        cents: i64,
        reference: &str,
        reason: &str,
    ) -> Result<(), Error> {
        self.credit(
            tx,
            cents,
            Movement {
                number: reference,
                kind: "refund",
                reference,
                reason,
            },
        )
        .await
    }

    /// 在付款回执事务中记入充值金额，返回本次是否为该用户首次充值入账。
    pub async fn credit_recharge(
        &mut self,
        tx: &mut Transaction<'_, MySql>,
        cents: i64,
        request: &str,
        number: &str,
    ) -> Result<bool, Error> {
        // 调用方已按用户锁定钱包；退款不会抹去充值流水，历史到账也计入首充判定。
        let has_recharged: bool = sqlx::query_scalar(
            "SELECT EXISTS (SELECT 1 FROM wallet_txn WHERE user_id = ? AND biz_type = 'recharge' AND direction = 'in')",
        ).bind(self.user).fetch_one(&mut **tx).await?;
        self.credit(
            tx,
            cents,
            Movement {
                number,
                kind: "recharge",
                reference: request,
                reason: "wechat recharge settled",
            },
        )
        .await?;
        Ok(!has_recharged)
    }

    async fn credit(
        &mut self,
        tx: &mut Transaction<'_, MySql>,
        cents: i64,
        entry: Movement<'_>,
    ) -> Result<(), Error> {
        if cents <= 0 {
            return Err(Error::InvalidBalance);
        }
        self.record(tx, cents, entry).await
    }

    /// 将刷卡扣款和原 CP 流水写在同一笔钱包行锁事务中。
    pub(crate) async fn debit_card(
        &mut self,
        tx: &mut Transaction<'_, MySql>,
        cents: i64,
        reference: &str,
        reason: &str,
    ) -> Result<(), Error> {
        if !self.active() || cents <= 0 || cents > self.available() {
            return Err(Error::InvalidBalance);
        }
        self.record(
            tx,
            -cents,
            Movement {
                number: reference,
                kind: "pay",
                reference,
                reason,
            },
        )
        .await
    }

    async fn record(
        &mut self,
        tx: &mut Transaction<'_, MySql>,
        delta: i64,
        entry: Movement<'_>,
    ) -> Result<(), Error> {
        if self.balance < 0 || self.frozen < 0 || self.frozen > self.balance {
            return Err(Error::InvalidBalance);
        }
        let next = self
            .balance
            .checked_add(delta)
            .ok_or(Error::InvalidBalance)?;
        let amount = delta.checked_abs().ok_or(Error::InvalidBalance)?;
        let direction = if delta > 0 { "in" } else { "out" };
        sqlx::query(
            "UPDATE wallet_account SET balance_cents = ?, version = version + 1 WHERE id = ?",
        )
        .bind(next)
        .bind(self.id)
        .execute(&mut **tx)
        .await?;
        sqlx::query(
            "INSERT INTO wallet_txn (txn_no, user_id, wallet_account_id, direction, amount_cents, balance_after_cents, biz_type, biz_ref, note, created_month) \
             VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)",
        ).bind(entry.number).bind(self.user).bind(self.id).bind(direction).bind(amount).bind(next).bind(entry.kind).bind(entry.reference).bind(entry.reason)
            .execute(&mut **tx).await?;
        self.balance = next;
        Ok(())
    }
}
