# 镜像发布与生产部署

## 镜像与版本发布

推送 `v<主版本>.<次版本>.<修订版本>` 标签后，GitHub Actions 才构建、联调并发布五个 `linux/amd64` 镜像。标签必须指向 `main` 的历史提交。GHCR 镜像名以 `ghcr.io/yangshifu1024/wattharbor-` 开头，后缀分别为 `central`、`gateway`、`simulator`、`admin-web` 和 `user-h5`。同一批镜像使用发布时的北京时间标签 `YYYYMMDDHHmm`（年、月、日、小时和分钟），整批回拉验证后更新各镜像的 `latest`，并追加同名版本标签。提交 SHA 写入镜像元数据。版本发布页附带该批次的时间标签、提交和 digest。分支推送不发布镜像。[发布工作流](../.github/workflows/publish-images.yml) · [GitHub Releases](https://github.com/Yangshifu1024/WattHarbor/releases)

## 生产部署

生产 Compose 启动 Gateway、Central、Simulator、运营后台和用户 H5。Caddy 在同一域名下提供 `/admin/`、`/h5/`、`/simulator/` 和公开 API。复制 [环境变量模板](../.env.example) 为 `.env`，填写同一次 Actions 发布的五个部署镜像引用，以及凭据与域名。[生产 Compose](../deploy/composer/compose.prod.yaml) · [发布工作流](../.github/workflows/publish-images.yml)

```sh
docker compose --env-file .env -f deploy/composer/compose.prod.yaml config --quiet
docker compose --env-file .env -f deploy/composer/compose.prod.yaml up -d --build --wait
```

首次启动由 `central migrate` 基于 `go.laravel.com/schema` 初始化 `wattharbor` 并登记 `migrations` 版本表。微信直连为 Central 挂载只读商户私钥。

微信直连预支付参数保存后，Central 在一分钟后开始主动查单，每轮最多领取 16 笔。未决订单每两分钟重试，创建满一天后改为每小时重试。查单与通知共用验签后的到账事务，过期充电意图的迟到付款进入退款流程。可通过 Central 的支付查单巡检状态与支付单 ID 定位渠道错误。

## 数据维护与清理

数据库备份与恢复见 [backup.sh](../scripts/db/backup.sh)、[restore.sh](../scripts/db/restore.sh) 及 [运维脚本说明](../scripts/README.md)；历史日志与设备会话由调度器定时分批清理（默认保留 90 天）。

## 微信小程序上线核对

首次发布微信小程序前，须核对主体认证、备案、经营类目、微信直连商户进件、平台证书验签配置和实机验收。
