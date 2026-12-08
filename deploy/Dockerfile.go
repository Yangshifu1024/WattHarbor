FROM golang:1.27-bookworm AS backend
WORKDIR /src/backend-go
RUN --mount=type=bind,source=backend-go,target=/src/backend-go \
    --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=secret,id=registry_ca \
    if [ -s /run/secrets/registry_ca ]; then export SSL_CERT_FILE=/run/secrets/registry_ca; fi \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/central ./cmd/central \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/gateway ./cmd/gateway \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/simulator ./cmd/simulator

FROM debian:bookworm-slim AS runtime-base
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates tzdata wget \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --uid 10001 --no-create-home --shell /usr/sbin/nologin wattharbor \
    && install -d -o wattharbor -g wattharbor /var/lib/wattharbor/exports
ENV TZ=Asia/Shanghai
WORKDIR /opt/wattharbor
USER 10001:10001

FROM runtime-base AS runtime
COPY --from=backend /out/ /usr/local/bin/
COPY --chown=10001:10001 backend/migrations/ /opt/wattharbor/migrations/
CMD ["central", "serve"]

FROM runtime-base AS central
COPY --from=backend /out/central /usr/local/bin/central
COPY --chown=10001:10001 backend/migrations/ /opt/wattharbor/migrations/
ENTRYPOINT ["central"]
CMD ["serve"]

FROM runtime-base AS gateway
COPY --from=backend /out/gateway /usr/local/bin/gateway
ENTRYPOINT ["gateway"]

FROM runtime-base AS simulator
COPY --from=backend /out/simulator /usr/local/bin/simulator
ENTRYPOINT ["simulator"]
CMD ["--help"]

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
RUN --mount=type=bind,source=frontend/miniprogram,target=/src \
    --mount=type=cache,target=/root/.npm \
    --mount=type=secret,id=registry_ca \
    cp -r /src/. /app \
    && if [ -s /run/secrets/registry_ca ]; then export NODE_EXTRA_CA_CERTS=/run/secrets/registry_ca; fi \
    && npm ci --no-audit --no-fund --registry=https://registry.npmjs.org/ --replace-registry-host=always \
    && npm test \
    && H5_BASE_PATH=/h5/ npm run build:h5 \
    && rm -rf node_modules

FROM caddy:2 AS frontend-runtime
COPY --chmod=644 deploy/Caddyfile.frontend /etc/caddy/Caddyfile
USER 10001:10001
HEALTHCHECK --interval=5s --timeout=3s --retries=10 \
    CMD wget -Y off -q -O /dev/null "http://127.0.0.1:8080${FRONTEND_PREFIX}/"

FROM frontend-runtime AS admin-web
ENV FRONTEND_PREFIX=/admin
COPY --from=admin-build /app/dist/ /srv/admin/

FROM frontend-runtime AS user-h5
ENV FRONTEND_PREFIX=/h5
COPY --from=h5-build /app/dist/h5/ /srv/h5/
