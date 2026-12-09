#!/usr/bin/env bash
# 备份单库 wattharbor 为 gzip 归档，并通过 gzip -t 校验完整性。
# 用法：
#   bash scripts/db/backup.sh [output-dir]
#   MYSQL_HOST=... MYSQL_PORT=... MYSQL_USER=... MYSQL_PWD=... bash scripts/db/backup.sh out/
#   MYSQL_CLIENT_CONTAINER=wattharbor-dev-mysql-1 MYSQL_PASSWORD=... bash scripts/db/backup.sh out/
set -euo pipefail

if [ "$#" -gt 1 ]; then
    echo "用法: bash scripts/db/backup.sh [output-dir]" >&2
    exit 2
fi

out_dir="${1:-./backups}"
out_dir="${out_dir%/}"
[ -d "$out_dir" ] || { echo "请先创建输出目录: $out_dir" >&2; exit 1; }

export MYSQL_PWD="${MYSQL_PWD:-${MYSQL_PASSWORD:-}}"
user="${MYSQL_USER:-root}"
schema="wattharbor"
stamp="$(date -u +%Y%m%dT%H%M%SZ)"
archive="$out_dir/wattharbor-$stamp.sql.gz"

mysql_cmd() {
    local tool="$1"
    shift
    if [ -n "${MYSQL_CLIENT_CONTAINER:-}" ]; then
        if [ -z "${MYSQL_HOST:-}" ] && [ -z "${MYSQL_PORT:-}" ]; then
            docker exec -e MYSQL_PWD "$MYSQL_CLIENT_CONTAINER" "$tool" --protocol=SOCKET -u "$user" "$@"
        else
            docker exec -e MYSQL_PWD "$MYSQL_CLIENT_CONTAINER" "$tool" -h "${MYSQL_HOST:-127.0.0.1}" -P "${MYSQL_PORT:-3306}" -u "$user" "$@"
        fi
    else
        command -v "$tool" >/dev/null 2>&1 || { echo "未找到 $tool；可设置 MYSQL_CLIENT_CONTAINER 指向数据库容器" >&2; exit 1; }
        "$tool" -h "${MYSQL_HOST:-127.0.0.1}" -P "${MYSQL_PORT:-3306}" -u "$user" "$@"
    fi
}

found="$(mysql_cmd mysql -N -e "SELECT SCHEMA_NAME FROM information_schema.SCHEMATA WHERE SCHEMA_NAME='$schema'")"
if [ -z "$found" ]; then
    echo "数据库 $schema 不存在，拒绝生成空归档" >&2
    exit 1
fi

{
    printf -- '-- WattHarbor backup %s\n-- schemas: %s\n-- ---- %s ----\nUSE `%s`;\n' "$stamp" "$schema" "$schema" "$schema"
    mysql_cmd mysqldump --single-transaction --routines --triggers --events --set-gtid-purged=OFF --column-statistics=0 --no-tablespaces "$schema"
    printf -- '-- end of backup\n'
} | gzip -9 > "$archive"

gzip -t "$archive"
size="$(wc -c < "$archive" | tr -d '[:space:]')"
if [ "$size" -lt 1024 ]; then
    echo "备份文件过小 (${size} bytes)，拒绝认定成功" >&2
    exit 1
fi

echo "$archive"
echo "verified: ${size} bytes, schemas: $schema"
