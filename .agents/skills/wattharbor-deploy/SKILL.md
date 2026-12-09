---
name: wattharbor-deploy
description: >-
  Runbook for releasing and deploying WattHarbor to production or demo Linux servers
  via GHCR images, Docker Compose, Caddy, and Lighthouse TAT. Use when the user asks
  to deploy WattHarbor, upgrade the server to the latest released image, release a new
  version tag and roll it out, bootstrap a new server, or restore demo simulators.
---

# WattHarbor 发布与服务器部署指南

本技能沉淀 WattHarbor 在生产/演示服务器（`/opt/wattharbor`，基于 `deploy/composer/compose.prod.yaml` 与 `deploy/caddy/Caddyfile`）上的标准发布、升级、迁移与验收流程。
若通过腾讯云轻量应用服务器执行远程命令、管理防火墙或 DNS 解析，请同时加载并使用 `lighthouse-ops` 技能。

---

## 前置安全与环境红线

1. **禁止打印或传入密钥**：TAT 命令与输出会持久化保留在云端。严禁 `cat .env`、在命令参数中出现数据库密码/`JWT_SECRET`/`SERVICE_TOKEN`/微信密钥，仅允许使用 `grep "^WATTHARBOR_" .env` 核对镜像引用。
2. **禁止破坏性清理数据**：除非用户明确授权，严禁执行 `docker compose down -v`、清空 MySQL/Redis 卷或覆盖已有 `.env` 凭据。
3. **代理环境隔离**：
   - GitHub（`git push` / `gh`）与腾讯云 API（`mcp_oauth_client.py`）网络互不兼容：
   - 执行 `gh` / `git push` 时如本机依赖代理，仅在当条命令显式设置；
   - 执行 `lighthouse-ops` 脚本时必须清空代理变量：`env -u all_proxy -u http_proxy -u https_proxy -u ALL_PROXY -u HTTP_PROXY -u HTTPS_PROXY python3 ...`。
4. **TAT 参数与转义规范**：
   - 调用 `mcp_oauth_client.py call --platform default --tool execute_command` 时，参数严格限定 `Region`、`InstanceId`、`Command`、`SystemType: "Linux"`，单条 `Command ≤ 2048` 字符。
   - 一律用本地 `python3 -c` / heredoc + `json.dumps(...)` 构造 `--args` JSON，禁止在 Shell 字符串中手工转义引号。
   - 若命令超过 ~60 秒返回 `InvocationTaskId`，改用 `describe_command_tasks` 轮询结果，不得重复投递同一变更命令。

---

## 场景 A：使用最新镜像升级现有服务器（最常用）

### 1. 查询目标 Release 摘要与服务器现状
1. 在本地执行 `gh release list --limit 3` 获取最新版本号（如 `vX.Y.Z`），再用 `gh release view <tag> --json body --jq .body` 提取 5 个服务的固定 `@sha256:...` digest：
   - `WATTHARBOR_CENTRAL_IMAGE`
   - `WATTHARBOR_GATEWAY_IMAGE`
   - `WATTHARBOR_ADMIN_WEB_IMAGE`
   - `WATTHARBOR_USER_H5_IMAGE`
   - `WATTHARBOR_SIMULATOR_IMAGE`
2. 在目标服务器只读检查现有 `.env` 中的 `WATTHARBOR_` 行及运行中容器：
   - `grep "^WATTHARBOR_" /opt/wattharbor/.env`
   - `docker ps --format "table {{.Names}}\t{{.Status}}\t{{.Image}}"`

### 2. 跨版本差异检查（关键，不可跳过）
比对服务器当前运行版本 tag 与目标版本 `<tag>` 之间的配置与数据库变更：
```bash
gh api repos/<owner>/<repo>/compare/<current_tag>...<target_tag> \
  --jq '[.files[] | select(.filename | test("^(deploy/|\\.env\\.example|backend/migrations/)")) | .filename]'
```
- **若有新增环境变量**：先与用户确认演示/生产默认值并同步补入 `/opt/wattharbor/.env`。
- **若 `deploy/composer/compose.prod.yaml` 或 `deploy/caddy/Caddyfile` 有变动**：升级前先在服务器备份原文件（`.env.bak.<old>`、`Caddyfile.bak.<old>`、`compose.prod.yaml.bak.<old>`），同步更新 `compose.prod.yaml` 与 `Caddyfile`。
- **若存在旧版独立模拟器容器**（如手动启动的 `wattharbor-simulator-1/2`）且目标版本已纳入 Compose `simulator` 服务：停止并移除旧独立容器避免同板号抢占 `gateway:9100` 冲突。

### 3. 更新镜像摘要并校验配置
在服务器上更新 `.env` 中的 5 个 `WATTHARBOR_*_IMAGE`（不存在则追加，保持 `chmod 600 .env`），并执行语法校验：
```bash
grep "^WATTHARBOR_" /opt/wattharbor/.env
docker compose -f /opt/wattharbor/deploy/composer/compose.prod.yaml --env-file /opt/wattharbor/.env config --quiet
```

### 4. 拉取镜像与滚动更新
```bash
cd /opt/wattharbor && \
docker compose -f deploy/composer/compose.prod.yaml --env-file .env pull --quiet && \
docker compose -f deploy/composer/compose.prod.yaml --env-file .env up -d --wait && \
docker compose -f deploy/composer/compose.prod.yaml --env-file .env ps
```
> 注：`migrate` 与 `provision-runtime` 会在 `central` 启动前自动完成迁移与运行时账号校准，无需手动删库。

### 5. 恢复模拟器联调桩（若重建或升级了 `simulator`）
1. 探测就绪：`docker exec wattharbor-monolith-simulator-1 wget -qO- http://127.0.0.1:9190/health/ready`
2. 导入预设联调桩并全部启动（仅当需要默认 2 台演示桩时）：
   - `POST https://<domain>/simulator/api/simulators/preset/dev`（Body: `{"gateway":"gateway:9100"}`）
   - `POST https://<domain>/simulator/api/simulators/start-all`
3. 查询 `GET https://<domain>/simulator/api/simulators`，确认 `running: true`、`online: true`、`registered: true`、`time_synced: true`、`heartbeat_confirmed: true`。

---

## 场景 B：先发布新版本再部署

1. 确保本地验证已按仓库 `AGENTS.md` 全部通过，工作区改动已提交至 `main`。
2. 推送 `main` 并打附注标签（不得重复打已存在 tag）：
   ```bash
   git push origin main
   git tag -a vX.Y.Z -m "Release vX.Y.Z"
   git push origin vX.Y.Z
   ```
3. 等待发布工作流完成并确认退出码为 0：
   ```bash
   run_id=$(gh run list --workflow=publish-images.yml --limit 5 --json databaseId,headBranch --jq '.[] | select(.headBranch=="vX.Y.Z") | .databaseId' | head -n1)
   gh run watch "$run_id" --exit-status
   ```
4. 工作流完成后，直接按 **场景 A** 执行服务器部署。

---

## 场景 C：全新服务器首次初始化清单

1. **云资源与端口**（借助 `lighthouse-ops`）：
   - 防火墙放行 `22`、`80`、`443`；**不要对外放行 `9100`、`3306`、`6379`、`8081`、`8082`**（除非明确需真实外部硬件桩直连 Gateway TCP 9100）。
   - 解析域名的 `A` 记录至公网 IP。
2. **目录与配置准备**（`/opt/wattharbor`）：
   - 同步 `deploy/composer/compose.prod.yaml`、`deploy/caddy/Caddyfile` 及 `scripts/db/{backup,restore}.sh`。
   - 基于 `.env.example` 生成 `.env`（`chmod 600`），所有密码与密钥使用本地 `openssl rand` 随机生成，切勿沿用模板占位值。
   - **非微信演示模式必填项**：
     - `PUBLIC_DOMAIN=<域名>`
     - `LOGIN_MODE=development`
     - `PAYMENT_MODE=simulation`
     - `WECHAT_APPID=local-simulation`（避免模拟支付确认校验空 appid 报 503）
     - `ADMIN_BOOTSTRAP_USER=admin` 及强口令 `ADMIN_BOOTSTRAP_PASSWORD`
3. 按 **场景 A 第 3~5 步** 首次拉起整栈并创建默认联调桩。

---

## 统一验收与回滚

### 验收清单
1. **容器态**：`docker compose -f deploy/composer/compose.prod.yaml --env-file .env ps` 中 `central`、`gateway`、`admin-web`、`user-h5`、`simulator`、`mysql`、`cache`、`stream` 均显示 `healthy`，`caddy` 正常 `Up`。
2. **内网探活**（Caddy 按隔离策略不暴露 `/health/ready` 到公网）：
   - `docker exec wattharbor-monolith-central-1 wget -qO- http://127.0.0.1:8080/health/ready` → `ok`
   - `docker exec wattharbor-monolith-simulator-1 wget -qO- http://127.0.0.1:9190/health/ready` → `{"status":"ok"}`
3. **公网 HTTPS 入口**：
   - `https://<domain>/api/v1/user/ping`、`https://<domain>/h5/`、`https://<domain>/admin/`、`https://<domain>/simulator/` 均返回 `HTTP 200`。
   - 新上线鉴权路由可用未登录探活返回 `401` 验证路由已生效。

### 快速回滚
- 若仅需回退镜像与配置（未发生不可逆 DDL）：还原备份文件 `cp -a .env.bak.<old> .env`（及对应 `compose.prod.yaml.bak.<old>` / `Caddyfile.bak.<old>`），重新执行 `docker compose -f deploy/composer/compose.prod.yaml --env-file .env up -d --wait`。
