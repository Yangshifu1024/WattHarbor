//! 两个运行进程共用的 Prometheus 请求和连接池指标。

use std::{fmt::Write, sync::Arc, time::Instant};

use axum::{
    extract::{MatchedPath, Request, State},
    http::{Method, StatusCode, header},
    middleware::Next,
    response::{IntoResponse, Response},
};
use prometheus::{
    GaugeVec, HistogramOpts, HistogramVec, IntCounterVec, Opts, Registry, TextEncoder,
};
use sqlx::MySqlPool;

pub const CONTENT_TYPE: &str = "text/plain; version=0.0.4; charset=utf-8";

type PoolGauge = (GaugeVec, fn(&MySqlPool) -> f64);

#[derive(Clone)]
pub struct Metrics(Arc<Collector>);

struct Collector {
    registry: Registry,
    requests: IntCounterVec,
    duration: HistogramVec,
    service: &'static str,
    started: Instant,
    pools: Vec<(&'static str, MySqlPool)>,
    connections: [PoolGauge; 4],
}

impl Metrics {
    /// 使用部署拓扑的固定库名作为标签。
    pub fn new(
        service: &'static str,
        pools: Vec<(&'static str, MySqlPool)>,
    ) -> anyhow::Result<Self> {
        let registry = Registry::new();
        let requests = IntCounterVec::new(
            Opts::new("wattharbor_http_requests_total", "Handled HTTP requests."),
            &["method", "route", "status"],
        )?;
        let duration = HistogramVec::new(
            HistogramOpts::new(
                "wattharbor_http_request_duration_seconds",
                "HTTP request latency in seconds.",
            )
            .buckets(vec![
                0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0, 10.0,
            ]),
            &["method", "route"],
        )?;
        registry.register(Box::new(requests.clone()))?;
        registry.register(Box::new(duration.clone()))?;
        let gauge = |name, help| GaugeVec::new(Opts::new(name, help), &["service", "schema"]);
        let connections: [PoolGauge; 4] = [
            (
                gauge(
                    "wattharbor_db_open_connections",
                    "Number of open SQL connections.",
                )?,
                |pool: &MySqlPool| f64::from(pool.size()),
            ),
            (
                gauge(
                    "wattharbor_db_in_use_connections",
                    "Number of SQL connections in use.",
                )?,
                |pool: &MySqlPool| (pool.size() as usize).saturating_sub(pool.num_idle()) as f64,
            ),
            (
                gauge(
                    "wattharbor_db_idle_connections",
                    "Number of idle SQL connections.",
                )?,
                |pool: &MySqlPool| pool.num_idle() as f64,
            ),
            (
                gauge(
                    "wattharbor_db_max_open_connections",
                    "Configured SQL connection limit.",
                )?,
                |pool: &MySqlPool| f64::from(pool.options().get_max_connections()),
            ),
        ];
        for (gauge, _) in &connections {
            registry.register(Box::new(gauge.clone()))?;
        }
        Ok(Self(Arc::new(Collector {
            registry,
            requests,
            duration,
            service,
            started: Instant::now(),
            pools,
            connections,
        })))
    }

    /// 在响应状态已知后采样，未匹配路径使用一个固定标签。
    pub async fn observe(State(metrics): State<Self>, request: Request, next: Next) -> Response {
        let method = match *request.method() {
            Method::GET => "GET",
            Method::POST => "POST",
            Method::PUT => "PUT",
            Method::DELETE => "DELETE",
            Method::PATCH => "PATCH",
            Method::HEAD => "HEAD",
            Method::OPTIONS => "OPTIONS",
            _ => "other",
        };
        let route = request
            .extensions()
            .get::<MatchedPath>()
            .map_or_else(|| "unmatched".to_owned(), |path| route_label(path.as_str()));
        let then = Instant::now();
        let response = next.run(request).await;
        metrics
            .0
            .requests
            .with_label_values(&[method, &route, response.status().as_str()])
            .inc();
        metrics
            .0
            .duration
            .with_label_values(&[method, &route])
            .observe(then.elapsed().as_secs_f64());
        response
    }

    pub fn response(&self, extra: &str) -> Response {
        match self.render(extra) {
            Ok(text) => ([(header::CONTENT_TYPE, CONTENT_TYPE)], text).into_response(),
            Err(error) => {
                tracing::warn!(%error,"监控指标无法编码");
                StatusCode::SERVICE_UNAVAILABLE.into_response()
            }
        }
    }

    fn render(&self, extra: &str) -> anyhow::Result<String> {
        let inner = &self.0;
        for (schema, pool) in &inner.pools {
            for (metric, value) in &inner.connections {
                metric
                    .with_label_values(&[inner.service, schema])
                    .set(value(pool));
            }
        }
        let mut text = TextEncoder::new().encode_to_string(&inner.registry.gather())?;
        let service = inner.service;
        let uptime = inner.started.elapsed().as_secs_f64();
        let version = env!("CARGO_PKG_VERSION");
        writeln!(
            text,
            "# TYPE wattharbor_service_info gauge\nwattharbor_service_info{{service=\"{service}\"}} 1"
        )?;
        writeln!(
            text,
            "# TYPE wattharbor_build_info gauge\nwattharbor_build_info{{service=\"{service}\",runtime=\"rust\",version=\"{version}\"}} 1"
        )?;
        writeln!(
            text,
            "# TYPE wattharbor_uptime_seconds counter\nwattharbor_uptime_seconds{{service=\"{service}\"}} {uptime}"
        )?;
        text.push_str(extra);
        Ok(text)
    }
}

fn route_label(path: &str) -> String {
    // 保留原 Gin 指标的 :param 路由标签，避免替换仪表盘筛选和记录规则。
    let mut label = String::with_capacity(path.len());
    for (index, segment) in path.split('/').enumerate() {
        if index > 0 {
            label.push('/')
        }
        if let Some(param) = segment
            .strip_prefix('{')
            .and_then(|segment| segment.strip_suffix('}'))
        {
            if !param.starts_with('*') {
                label.push(':')
            }
            label.push_str(param);
        } else {
            label.push_str(segment);
        }
    }
    label
}
