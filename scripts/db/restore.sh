#!/usr/bin/env bash
# 恢复 backup.sh 生成的 wattharbor 压缩备份；须显式设置 RESTORE_CONFIRM="wattharbor"。
# 用法：
#   RESTORE_CONFIRM="wattharbor" bash scripts/db/restore.sh backups/wattharbor-20260929T000000Z.sql.gz
set -euo pipefail

archive="${1:-}"
if [ -z "$archive" ] || [ "$#" -ne 1 ]; then
    echo '用法: RESTORE_CONFIRM="wattharbor" bash scripts/db/restore.sh <archive.sql.gz>' >&2
    exit 2
fi
[ -f "$archive" ] || { echo "归档文件不存在: $archive" >&2; exit 1; }
case "$archive" in
    *.sql.gz) ;;
    *) echo "归档文件必须以 .sql.gz 结尾: $archive" >&2; exit 1 ;;
esac

root="$(cd "$(dirname "$0")/../.." && pwd)"
export MYSQL_PWD="${MYSQL_PWD:-${MYSQL_PASSWORD:-}}"
user="${MYSQL_USER:-root}"

mysql_cmd() {
    if [ -n "${MYSQL_CLIENT_CONTAINER:-}" ]; then
        local tty_flag="-i"
        if [ -z "${MYSQL_HOST:-}" ] && [ -z "${MYSQL_PORT:-}" ]; then
            docker exec "$tty_flag" -e MYSQL_PWD "$MYSQL_CLIENT_CONTAINER" mysql --protocol=SOCKET -u "$user" "$@"
        else
            docker exec "$tty_flag" -e MYSQL_PWD "$MYSQL_CLIENT_CONTAINER" mysql -h "${MYSQL_HOST:-127.0.0.1}" -P "${MYSQL_PORT:-3306}" -u "$user" "$@"
        fi
    else
        command -v mysql >/dev/null 2>&1 || { echo "未找到 mysql 客户端；可设置 MYSQL_CLIENT_CONTAINER 指向数据库容器" >&2; exit 1; }
        mysql -h "${MYSQL_HOST:-127.0.0.1}" -P "${MYSQL_PORT:-3306}" -u "$user" "$@"
    fi
}

targets="$(gzip -dc "$archive" | head -n 20 | sed -n 's/^-- schemas: //p' | head -n 1 | xargs || true)"
if [ "$targets" != "wattharbor" ]; then
    echo "归档头部未声明支持的单库布局 (期望 wattharbor): ${targets:-<empty>}" >&2
    exit 1
fi
confirm="$(printf '%s' "${RESTORE_CONFIRM:-}" | xargs || true)"
if [ "$confirm" != "wattharbor" ]; then
    echo '拒绝在未确认情况下恢复数据库。' >&2
    echo '请设置 RESTORE_CONFIRM="wattharbor" 后重试（此操作将删除并重建 wattharbor）。' >&2
    exit 1
fi

mysql_cmd -N -e 'DROP DATABASE IF EXISTS `wattharbor`; CREATE DATABASE `wattharbor` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;'
gzip -dc "$archive" | mysql_cmd

if command -v go >/dev/null 2>&1 && [ -n "${DATABASE_URL:-}" ]; then
    echo "正在重放未应用的 central migrate 迁移..." >&2
    (cd "$root/backend" && go run ./cmd/central migrate)
else
    echo "跳过迁移重放：重启 Gateway 与 Central 前请先执行 central migrate。" >&2
fi

table_count="$(mysql_cmd -N -e "SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA='wattharbor'")"
echo "restored wattharbor: ${table_count} tables"
echo ""
echo "核对恢复数据与迁移版本后，重启 Gateway 与 Central："
echo "  docker compose -f deploy/composer/compose.<dev|prod>.yaml restart gateway central"
