# Go 后端多进程编译（一次构建 central、gateway、simulator 三个静态可执行文件）。
FROM golang:1.27-bookworm AS backend
WORKDIR /src/backend
RUN --mount=type=bind,source=backend,target=/src/backend \
    --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=secret,id=registry_ca \
    if [ -s /run/secrets/registry_ca ]; then export SSL_CERT_FILE=/run/secrets/registry_ca; fi \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/central ./cmd/central \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/gateway ./cmd/gateway \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/simulator ./cmd/simulator

# 非 root 运行底座：包含证书、亚洲/上海时区、wget 就绪探针及导出目录。
FROM debian:bookworm-slim AS runtime-base
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates tzdata wget \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --uid 10001 --no-create-home --shell /usr/sbin/nologin wattharbor \
    && install -d -o wattharbor -g wattharbor /var/lib/wattharbor/exports
ENV TZ=Asia/Shanghai
WORKDIR /opt/wattharbor
USER 10001:10001

# 开发栈聚合镜像（供 deploy/composer/compose.dev.yaml 的 migrate、gateway、central 复用）。
FROM runtime-base AS runtime
COPY --from=backend /out/ /usr/local/bin/
CMD ["central", "serve"]

# 生产发布目标：central / gateway / simulator。
FROM runtime-base AS central
COPY --from=backend /out/central /usr/local/bin/central
ENTRYPOINT ["central"]
CMD ["serve"]

FROM runtime-base AS gateway
COPY --from=backend /out/gateway /usr/local/bin/gateway
ENTRYPOINT ["gateway"]

FROM runtime-base AS simulator
COPY --from=backend /out/simulator /usr/local/bin/simulator
EXPOSE 9190
HEALTHCHECK --interval=5s --timeout=3s --retries=10 \
    CMD wget -Y off -q -O /dev/null http://127.0.0.1:9190/health/ready
ENTRYPOINT ["simulator"]

# 前端静态资源构建（运营后台 admin-web 与用户端 user-h5）。
FROM node:24-bookworm-slim AS admin-build
WORKDIR /app
RUN --mount=type=bind,source=frontend/admin-web,target=/src \
    --mount=type=cache,target=/root/.npm \
    --mount=type=secret,id=registry_ca \
    cp -r /src/. /app \
    && if [ -s /run/secrets/registry_ca ]; then export NODE_EXTRA_CA_CERTS=/run/secrets/registry_ca; fi \
    && npm ci --no-audit --no-fund --registry=https://registry.npmjs.org/ --replace-registry-host=always \
    && npm test \
    && npm run build \
    && rm -rf node_modules

FROM node:24-bookworm-slim AS h5-build
WORKDIR /app
RUN --mount=type=bind,source=frontend/user-h5,target=/src \
    --mount=type=cache,target=/root/.npm \
    --mount=type=secret,id=registry_ca \
    cp -r /src/. /app \
    && if [ -s /run/secrets/registry_ca ]; then export NODE_EXTRA_CA_CERTS=/run/secrets/registry_ca; fi \
    && npm ci --no-audit --no-fund --registry=https://registry.npmjs.org/ --replace-registry-host=always \
    && npm test \
    && H5_BASE_PATH=/h5/ npm run build \
    && rm -rf node_modules

# 前端容器静态运行底座（由边缘 Caddy 按前缀反代到内部 :8080）。
FROM caddy:2 AS frontend-runtime
COPY --chmod=644 deploy/caddy/Caddyfile.frontend /etc/caddy/Caddyfile
USER 10001:10001
HEALTHCHECK --interval=5s --timeout=3s --retries=10 \
    CMD wget -Y off -q -O /dev/null "http://127.0.0.1:8080${FRONTEND_PREFIX}/"

FROM frontend-runtime AS admin-web
ENV FRONTEND_PREFIX=/admin
COPY --from=admin-build /app/dist/ /srv/admin/

FROM frontend-runtime AS user-h5
ENV FRONTEND_PREFIX=/h5
COPY --from=h5-build /app/dist/ /srv/h5/
