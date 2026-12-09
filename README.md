# WattHarbor · 电港

WattHarbor（电港）是单客户独立部署的二轮车充电运营平台，支持扫码充电、钱包与在线卡、计费退款及运营管理。后端使用 Go（Laravel Go、shipfastlabs/grant、gnet/v2），运营后台与用户 H5 使用 React，微信小程序使用纯原生代码，设备通过 DC589/TCP 接入。

## 功能概览

| 业务 | 当前能力 |
| --- | --- |
| 扫码充电 | 匿名识别设备与端口、查询套餐，支付前登录；付款确认后启动、查看订单采样与预估费用、主动停止 |
| 方案与计费 | 站点默认方案、设备整体覆盖；金额、固定时长、固定电量套餐；下单冻结价格，按有效计量结算 |
| 在线卡 | 运营绑定、用户挂失与解绑；刷卡扣钱包、同卡重刷购买时长、未用差额退回钱包 |
| 钱包与退款 | 充值到账、余额与流水、原充值来源退款、频次风控、审核及独立解冻 |
| 设备与站点 | 厂商、站点、设备开通与运营状态；DC589 指令、心跳、采样、历史曲线和故障记录 |
| 运营与财务 | 订单与账单、计量复核、人工退款双人审核、发票申请审核、公告、优惠券及数据导出 |
| 异步恢复 | 持久启动任务、设备结果同步、自动停止、计费与退款派发、Outbox 发布及幂等回执 |

这些能力按当前代码归纳；真实支付、实机与外部平台的接入边界见[当前边界](docs/architecture.md#当前边界)。

## 文档导航

| 文档 | 内容 |
| --- | --- |
| [系统架构与业务约定](docs/architecture.md) | 应用拓扑、后端目录分层、接口与业务约定及当前能力边界 |
| [核心业务流程](docs/business-flows.md) | 方案发布、扫码充电、支付启动、停机计费、退款、在线卡、钱包与异步恢复流程图 |
| [开发、联调与验证指南](docs/development.md) | 工具链、模拟器联调、真库集成测试、前端构建与 CI 触发规则 |
| [镜像发布与生产部署](docs/deployment.md) | GHCR 镜像发布、生产 Compose 部署、数据备份清理与小程序上线清单 |
| [DC589 协议规范](docs/protocols/dc589.md) | 充电桩 TCP 帧格式、指令与参数定义 |
| [运维与测试脚本](scripts/README.md) | 数据库备份恢复、隔离真库测试与发布镜像冒烟脚本 |
| [仓库开发约定](AGENTS.md) | 架构守卫、编码规范、数据安全与 Git 提交规范 |

## 仓库结构

- `backend/`：Go 工作区交付 Gateway、Central 与 Simulator；数据库迁移（`go.laravel.com/schema`）在 `backend/migrations/`。
- `frontend/admin-web/`、`frontend/user-h5/`、`frontend/miniprogram/`：运营后台（React）、用户端 H5（React）与原生微信小程序。
- `deploy/`：Compose 编排（`composer/`）、镜像构建定义（`docker/`）及 `caddy/` 配置。
- `docs/`、`scripts/` 与 [Makefile](Makefile)：架构/流程/协议与运维文档、数据库与发布脚本及统一任务入口。

## 本地运行

开发栈需要运行 Linux 容器的 Docker、Compose v2 和 Node.js 24。以下命令从仓库根目录执行：

```sh
make dev-up
# 等待服务就绪后准备厂商、站点、两台设备和测试方案
cd backend && go run ./cmd/central dev-prepare
```

| 入口 | 本地地址 |
| --- | --- |
| 运营后台 | http://127.0.0.1:5173/admin/ |
| 用户 H5 | http://127.0.0.1:5174/ |
| Central HTTP | `127.0.0.1:8080`（用户、后台、支付回调、健康检查） |
| DC589/TCP | `127.0.0.1:9100` |
| MySQL | `127.0.0.1:3306` |
| Redis Cache / Stream | `127.0.0.1:6379` / `6380` |

开发后台默认账号为 `admin / ChangeMe!Admin2026`，H5 测试账号为 `tester-1`，使用开发登录与模拟支付并保留已有数据。启动模拟器联调见 [模拟器联调](docs/development.md#模拟器联调)，容器重建与引导凭据说明见 [开发栈与数据准备](docs/development.md#开发栈与数据准备)。

## 开发与验证

常用后端验证与构建命令（依赖 Go 1.27、`golangci-lint` v2、`govulncheck` 与 Docker）：

```sh
make check
make vuln
make build-all
# 启动隔离的 MySQL 和 Redis，迁移 wattharbor 单库并执行集成测试
bash scripts/db/test-integration.sh
```

前端命令在对应目录执行：

| 目录 | 安装 / 开发 | 检查 / 构建 |
| --- | --- | --- |
| `frontend/admin-web` | `npm ci`、`npm run dev` | `npm test`、`npm run lint`、`npm run build` |
| `frontend/user-h5` | `npm ci`、`npm run dev` | `npm test`、`npm run lint`、`npm run build` |
| `frontend/miniprogram` | 零依赖，微信开发者工具直接打开 | `npm test`、`npm run check` |

工具链细节、小程序本地配置、真库测试参数及 CI 分目录触发规则见 [开发、联调与验证指南](docs/development.md)。

生产部署与镜像发布见 [镜像发布与生产部署](docs/deployment.md)。商业授权以签订合同为准。
