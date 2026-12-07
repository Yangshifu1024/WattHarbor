#!/usr/bin/env bash
# 在一次性 Compose 项目中验证将要发布的五个镜像。
set -euo pipefail
cd "$(dirname "$0")/../.."

image_prefix=${IMAGE_PREFIX:-wattharbor}
image_tag=${IMAGE_TAG:-local}
export WATTHARBOR_CENTRAL_IMAGE="$image_prefix-central:$image_tag"
export WATTHARBOR_GATEWAY_IMAGE="$image_prefix-gateway:$image_tag"
export WATTHARBOR_ADMIN_WEB_IMAGE="$image_prefix-admin-web:$image_tag"
export WATTHARBOR_USER_H5_IMAGE="$image_prefix-user-h5:$image_tag"
simulator="$image_prefix-simulator:$image_tag"
for image in "$WATTHARBOR_CENTRAL_IMAGE" "$WATTHARBOR_GATEWAY_IMAGE" "$simulator" "$WATTHARBOR_ADMIN_WEB_IMAGE" "$WATTHARBOR_USER_H5_IMAGE"; do
    test "$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$image")" = linux/amd64
done

work=$(mktemp -d)
project="wattharbor-smoke-$(openssl rand -hex 6)"
export MYSQL_TLS_DIR="$work/tls" PUBLIC_DOMAIN=http://127.0.0.1
export ADMIN_PROXY_SUBNET=172.31.233.0/24 ADMIN_PROXY_DYNAMIC_RANGE=172.31.233.128/25 CADDY_ADMIN_PROXY_IP=172.31.233.2
export PAYMENT_MODE=simulation LOGIN_MODE=development
compose=(docker compose --env-file .env.example -p "$project" -f deploy/compose.prod.yaml -f "$work/compose.yaml")
cat > "$work/compose.yaml" <<'YAML'
services:
  caddy:
    ports: !override
      - {target: 80, host_ip: 127.0.0.1}
  gateway:
    ports: !reset []
  mysql:
    volumes: !override
      - mysql-socket:/var/run/mysqld
      - ${MYSQL_TLS_DIR}:/run/wattharbor/mysql-tls:ro
    tmpfs: [/var/lib/mysql]
YAML
cleanup() {
    local status=$?
    if (( status != 0 )); then "${compose[@]}" logs --tail 30 >&2 || true; fi
    "${compose[@]}" down --volumes || status=1
    rm -rf "$work"
    exit "$status"
}
trap cleanup EXIT
mkdir "$MYSQL_TLS_DIR"
docker run --rm --network none -v "$MYSQL_TLS_DIR:/tls" \
    -v "$PWD/deploy/mysql/init-dev-tls.sh:/init-tls.sh:ro" --entrypoint sh mysql:8.4 /init-tls.sh
"${compose[@]}" up -d --build --wait --wait-timeout 180

"${compose[@]}" exec -T central wget -qO- http://127.0.0.1:8080/health/ready
"${compose[@]}" exec -T gateway wget -qO- http://127.0.0.1:8082/health/ready
"${compose[@]}" exec -T central sh -ec '
    for url in http://127.0.0.1:8080/metrics http://127.0.0.1:8080/metrics/gateway http://127.0.0.1:8081/metrics/gateway; do
        wget -S -q -O /dev/null "$url" 2>&1 | grep -Eq "^[[:space:]]*HTTP/[0-9.]+ 404([[:space:]]|$)"
    done
    wget -qO- http://127.0.0.1:8081/metrics | grep -Fq "wattharbor_service_info{service=\"central\"}"
'
"${compose[@]}" exec -T gateway sh -ec '
    wget -qO- http://127.0.0.1:8082/metrics | grep -Fq "wattharbor_service_info{service=\"gateway\"}"
'
"${compose[@]}" exec -T mysql sh -ec 'MYSQL_PWD="$MYSQL_PASSWORD" exec mysql -uwattharbor -D wattharbor' <<'SQL'
INSERT INTO vendor (vendor_code, vendor_name, adapter_class) VALUES ('CI_DC589', 'CI DC589', 'dc589');
INSERT INTO device (device_id, vendor_id) VALUES ('5348240514082652', LAST_INSERT_ID());
INSERT INTO device_port (device_id, port_no, port_code) VALUES
    ('5348240514082652', 1, 'CI-1'), ('5348240514082652', 2, 'CI-2');
SQL
docker run --rm --network "${project}_default" "$simulator" \
    --protocol dc589 --gateway gateway:9100 --board-id 5348240514082652 --ports 2 --once

base="http://$("${compose[@]}" port caddy 80)"
for entry in admin h5; do
    curl --fail --silent --show-error --retry 4 "$base/$entry/" > "$work/$entry.html"
    curl --fail --silent --show-error "$base/$entry/orders/fixture" | cmp "$work/$entry.html"
    asset=$(node -e 'const html = require("node:fs").readFileSync(process.argv[1], "utf8"); const path = html.match(/<script[^>]+src="([^" ]+\.js)"/)?.[1]; if (!path?.startsWith(`/${process.argv[2]}/`)) process.exit(1); console.log(path);' "$work/$entry.html" "$entry")
    curl --fail --silent --show-error --output /dev/null --write-out '%{content_type}\n' "$base$asset" | grep -qi javascript
    test "$(curl -sS -o /dev/null -w '%{http_code}' "$base/$entry/not-present.js")" = 404
    curl -sS -D - -o /dev/null "$base/$entry" | tr -d '\r' | grep -Fxi "Location: /$entry/"
    curl -sS -D - -o /dev/null "$base/$entry?check=1" | tr -d '\r' | grep -Fxi "Location: /$entry/?check=1"
done
curl --fail --silent --show-error "$base/api/v1/user/station/nearby?page=1&page_size=20" | jq -e '.code == 0'
test "$(curl -sS -o /dev/null -w '%{http_code}' "$base/api/v1/admin/stations")" = 401
for private in /api/v1/internal/ops/health /metrics /health/ready; do
    test "$(curl -sS -o /dev/null -w '%{http_code}' "$base$private")" = 404
done
printf '\n五个发布镜像通过隔离冒烟测试。\n'
