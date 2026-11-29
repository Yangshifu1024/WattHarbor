//! 后台账号的站点和厂商数据范围。

use sqlx::{Executor, MySql, QueryBuilder, Transaction};

pub(crate) struct DataScope {
    pub unrestricted: bool,
    stations: Vec<u64>,
    vendors: Vec<u64>,
}

impl DataScope {
    pub(crate) async fn read<'a>(
        db: impl Executor<'a, Database = MySql>,
        actor: u64,
    ) -> Result<Self, sqlx::Error> {
        read_rows(
            db,
            actor,
            "SELECT CAST(scope_type AS CHAR), scope_id FROM admin_data_scope WHERE admin_user_id=?",
        )
        .await
    }

    /// 操作在目标锁内复核授权范围，直到同事务保存变更。
    pub(crate) async fn lock(
        tx: &mut Transaction<'_, MySql>,
        actor: u64,
    ) -> Result<Self, sqlx::Error> {
        read_rows(&mut **tx,actor,"SELECT CAST(scope_type AS CHAR), scope_id FROM admin_data_scope WHERE admin_user_id=? FOR SHARE").await
    }

    fn from_rows(rows: Vec<(String, u64)>) -> Self {
        let mut scope = Self {
            unrestricted: rows.is_empty(),
            stations: Vec::new(),
            vendors: Vec::new(),
        };
        for (kind, id) in rows {
            match kind.as_str() {
                "station" => scope.stations.push(id),
                "vendor" => scope.vendors.push(id),
                _ => {}
            }
        }
        scope
    }

    pub(crate) fn allows_station(&self, id: u64) -> bool {
        self.stations.is_empty() || self.stations.contains(&id)
    }

    pub(crate) fn stations(&self, query: &mut QueryBuilder<MySql>, column: &'static str) {
        restrict(query, column, &self.stations);
    }

    pub(crate) fn station_ids(&self) -> &[u64] {
        &self.stations
    }

    pub(crate) fn vendor_ids(&self) -> &[u64] {
        &self.vendors
    }

    pub(crate) fn allows_vendor(&self, id: u64) -> bool {
        self.vendors.is_empty() || self.vendors.contains(&id)
    }

    pub(crate) fn allows_device(&self, station: Option<u64>, vendor: Option<u64>) -> bool {
        (self.stations.is_empty()
            || station.is_some_and(|station| self.stations.contains(&station)))
            && (self.vendors.is_empty()
                || vendor.is_some_and(|vendor| self.vendors.contains(&vendor)))
    }

    pub(crate) fn vendors(&self, query: &mut QueryBuilder<MySql>, column: &'static str) {
        restrict(query, column, &self.vendors);
    }
}

async fn read_rows<'a>(
    db: impl Executor<'a, Database = MySql>,
    actor: u64,
    query: &'static str,
) -> Result<DataScope, sqlx::Error> {
    let rows = sqlx::query_as(query).bind(actor).fetch_all(db).await?;
    Ok(DataScope::from_rows(rows))
}

fn restrict(query: &mut QueryBuilder<MySql>, column: &'static str, allowed: &[u64]) {
    if !allowed.is_empty() {
        query.push(" AND ").push(column).push(" IN (");
        let mut ids = query.separated(", ");
        for id in allowed {
            ids.push_bind(*id);
        }
        ids.push_unseparated(")");
    }
}
