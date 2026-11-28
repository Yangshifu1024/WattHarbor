//! 后台账号的站点和厂商数据范围。

use sqlx::{Executor, MySql, QueryBuilder};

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
        let rows: Vec<(String, u64)> = sqlx::query_as(
            "SELECT CAST(scope_type AS CHAR), scope_id FROM admin_data_scope WHERE admin_user_id = ?",
        )
        .bind(actor)
        .fetch_all(db)
        .await?;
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
        Ok(scope)
    }

    pub(crate) fn stations(&self, query: &mut QueryBuilder<MySql>, column: &'static str) {
        restrict(query, column, &self.stations);
    }

    pub(crate) fn vendor_ids(&self) -> &[u64] {
        &self.vendors
    }

    pub(crate) fn allows_vendor(&self, id: u64) -> bool {
        self.vendors.is_empty() || self.vendors.contains(&id)
    }

    pub(crate) fn vendors(&self, query: &mut QueryBuilder<MySql>, column: &'static str) {
        restrict(query, column, &self.vendors);
    }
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
