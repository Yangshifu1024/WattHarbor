//! 后台、H5 与原后台接口描述的部署入口。

use std::path::PathBuf;

use anyhow::{Context, Result};
use axum::{
    Router,
    extract::{OriginalUri, Request},
    http::{StatusCode, header},
    middleware::{self, Next},
    response::{IntoResponse, Redirect, Response},
    routing::get,
};
use tower_http::services::{ServeDir, ServeFile};

const ADMIN_OPENAPI: &str = include_str!("../../../../internal/http/auth/admin.openapi.json");

pub(crate) fn router(root: Option<PathBuf>) -> Result<Router> {
    let mut routes = Router::new()
        .route("/", get(|| async { Redirect::temporary("/admin/") }))
        .route(
            "/api/docs/admin.openapi.json",
            get(|| async {
                (
                    [(header::CONTENT_TYPE, "application/json; charset=utf-8")],
                    ADMIN_OPENAPI,
                )
            }),
        );
    if let Some(root) = root.filter(|root| !root.as_os_str().is_empty()) {
        let mut frontend = Router::new();
        for (prefix, folder) in [("/admin", "admin"), ("/h5", "h5")] {
            let dir = root.join(folder);
            let index = dir.join("index.html");
            anyhow::ensure!(
                index
                    .metadata()
                    .with_context(|| format!("读取 {folder} 首页"))?
                    .is_file(),
                "{folder} 首页不是文件"
            );
            frontend =
                frontend.nest_service(prefix, ServeDir::new(&dir).fallback(ServeFile::new(index)));
        }
        routes = routes.merge(frontend.layer(middleware::from_fn(append_slash)));
    }
    Ok(routes)
}

async fn append_slash(OriginalUri(uri): OriginalUri, request: Request, next: Next) -> Response {
    if matches!(request.method().as_str(), "GET" | "HEAD") && matches!(uri.path(), "/admin" | "/h5")
    {
        let mut location = format!("{}/", uri.path());
        if let Some(query) = uri.query() {
            location.push('?');
            location.push_str(query);
        }
        return (
            StatusCode::MOVED_PERMANENTLY,
            [(header::LOCATION, location)],
        )
            .into_response();
    }
    next.run(request).await
}
