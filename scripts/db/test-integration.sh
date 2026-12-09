#!/usr/bin/env bash
# 启动隔离的临时 MySQL(tmpfs) 与 Redis，迁移单库 wattharbor 后执行 Go 真库及长订单集成测试。
set -euo pipefail

root="$(cd "$(dirname "$0")/../.." && pwd)"
project="wattharbor-integration-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
work="$(mktemp -d)"
override="$work/compose.yaml"
compose=(docker compose -p "$project" -f "$root/deploy/composer/compose.dev.yaml" -f "$override")

cleanup() {
    local status=$?
    "${compose[@]}" down --volumes >/dev/null 2>&1 || true
    rm -rf "$work"
    exit "$status"
}
trap cleanup EXIT

cat > "$override" <<'YAML'
services:
  mysql:
    volumes: !override []
    tmpfs: [/var/lib/mysql, /var/run/mysqld]
    ports: !override
      - {target: 3306, host_ip: 127.0.0.1}
  redis-cache:
    ports: !override
      - {target: 6379, host_ip: 127.0.0.1}
YAML

"${compose[@]}" up -d --wait mysql redis-cache
mysql_addr="$("${compose[@]}" port mysql 3306)"
redis_addr="$("${compose[@]}" port redis-cache 6379)"

export TEST_MYSQL_URL="mysql://wattharbor:wattharbor_dev@${mysql_addr}/wattharbor"
export TEST_REDIS_URL="redis://${redis_addr}/0"

(cd "$root/backend" && DATABASE_URL="$TEST_MYSQL_URL" go run ./cmd/central migrate)
(cd "$root" && make test-integration)
