# scripts 运维与测试脚本说明

本目录仅保留依赖宿主机 Shell、Docker 或 MySQL 客户端的数据库运维、隔离集成测试及镜像发布冒烟脚本；联调数据准备（`central dev-prepare`）、运行账号授权（`central provision-runtime`）与月分区维护（`central maintain-partitions`）已收归 `backend/cmd/central` 子命令。

## 脚本一览

| 脚本 | 用途 | 触发方 |
| --- | --- | --- |
| [db/backup.sh](db/backup.sh) | 将单库 `wattharbor` 导出为 `.sql.gz` 压缩归档并做 `gzip -t` 完整性校验 | 运维手工 / 定时备份 |
| [db/restore.sh](db/restore.sh) | 强确认后重建 `wattharbor` 单库并导入备份，按需重放 Goose 迁移 | 运维恢复 / 演练 |
| [db/test-integration.sh](db/test-integration.sh) | 拉起隔离临时 MySQL（`tmpfs`）与 Redis，执行迁移并跑 Go 真库集成测试 | 本地 / 真库验收 |
| [ops/smoke-images.sh](ops/smoke-images.sh) | 在隔离 Compose 中对五个即将发布的 `linux/amd64` 镜像做联调冒烟验证 | [publish-images.yml](../.github/workflows/publish-images.yml) |

## 用法与环境说明

### 1. 数据库备份：[db/backup.sh](db/backup.sh)

导出前会校验 `wattharbor` 库存在，写入 `-- schemas: wattharbor` 头部与 `USE` 语句，执行 `gzip -t` 解压校验并要求归档体积至少 1024 字节。

```sh
# 宿主机直连 MySQL（输出目录须已存在，默认 ./backups）
MYSQL_HOST=127.0.0.1 MYSQL_PORT=3306 MYSQL_USER=root MYSQL_PWD=... bash scripts/db/backup.sh out/

# 通过正在运行的 MySQL 容器执行（走容器内 socket，兼容 MYSQL_PASSWORD）
MYSQL_CLIENT_CONTAINER=wattharbor-dev-mysql-1 MYSQL_PASSWORD=... bash scripts/db/backup.sh out/
```

### 2. 数据库恢复：[db/restore.sh](db/restore.sh)

恢复前会校验 `.sql.gz` 头部声明为 `wattharbor`，并强制要求设置 `RESTORE_CONFIRM="wattharbor"`，确认后会 `DROP` 并重建 `wattharbor` 后导入数据；若宿主机有 `go` 且设置了 `DATABASE_URL`，会自动执行 `central migrate` 重放未应用的迁移。

```sh
RESTORE_CONFIRM="wattharbor" MYSQL_CLIENT_CONTAINER=wattharbor-dev-mysql-1 MYSQL_PASSWORD=... \
  bash scripts/db/restore.sh backups/wattharbor-20260929T000000Z.sql.gz
```

### 3. 隔离真库集成测试：[db/test-integration.sh](db/test-integration.sh)

使用随机 Compose 项目名、`tmpfs` MySQL 与随机回环端口启动隔离实例，不影响现有开发栈数据；迁移后设置 `TEST_MYSQL_URL` 与 `TEST_REDIS_URL` 并执行 `make test-integration`（覆盖 Go 真库并发测试及长订单结算集成测试），退出时自动清理临时容器、数据卷与目录。

```sh
bash scripts/db/test-integration.sh
```

### 4. 发布镜像冒烟测试：[ops/smoke-images.sh](ops/smoke-images.sh)

在 `v*` 标签发布流水线构建出五个 `linux/amd64` 镜像后调用，拉起隔离生产 Compose 栈，依次验证 Central/Gateway `/health/ready`、内网 `/metrics` 隔离、Simulator DC589 一次注册、Caddy 对 `/admin/` 与 `/h5/` 的静态资源与 SPA 路由、以及未授权和内部接口返回 401/404。

## 语法检查

修改任意脚本后可执行以下命令确认语法无误：

```sh
bash -n scripts/db/*.sh scripts/ops/*.sh
```
