# 开发、联调与验证指南

## 工具链与依赖

- 本地容器开发栈需要运行 Linux 容器的 Docker、Compose v2 和 Node.js 24。
- 宿主机后端检查和构建使用 Go 1.27（以 [backend/go.mod](../backend/go.mod) 为准）和 `golangci-lint` v2（可通过 `brew install golangci-lint` 安装）。
- 依赖漏洞扫描 `make vuln` 需要 `govulncheck`（可通过 `go install golang.org/x/vuln/cmd/govulncheck@latest` 安装）。
- 开发 Compose 和真库集成测试依赖 Docker；Node.js 24 仅用于前端开发与构建。

## 开发栈与数据准备

以下命令从仓库根目录执行：

```sh
make dev-up
# 等待服务就绪后准备厂商、站点、两台设备和测试方案
cd backend && go run ./cmd/central dev-prepare
```

也可直接使用 `docker compose -f deploy/composer/compose.dev.yaml up -d --build --wait --remove-orphans`。首次启动会安装前端依赖、编译后端并初始化空库；启动和数据准备均保留已有数据及配置。

开发后台默认账号为 `admin / ChangeMe!Admin2026`，H5 测试账号为 `tester-1`。后台引导只在账号表为空时执行。准备脚本读取当前进程的 `ADMIN_BOOTSTRAP_USER`、`ADMIN_BOOTSTRAP_PASSWORD`，不自动加载 `.env`；已有账号改密后须传入有效凭证。

开发栈使用开发登录和模拟支付，模拟支付仍走订单、设备、结算和退款流程。修改后端源码后重新构建应用容器：

```sh
docker compose -f deploy/composer/compose.dev.yaml up -d --build --wait gateway central
```

查看全部任务可运行 `make help`。`make clean` 清理 `bin/`，`make dev-down` 停止容器并保留开发数据卷。

## 模拟器联调

准备设备后，使用 `backend/go.mod` 指定的 Go 工具链。以下命令分别在两个终端运行（先确保仓库根下存在 `.tmp/` 目录）：

```sh
mkdir -p .tmp
cd backend && go run ./cmd/simulator --board-id 5348240514082652 --ports 2 --control 127.0.0.1:9190 --state-file ../.tmp/simulator-1-5348240514082652.json --tui
cd backend && go run ./cmd/simulator --board-id 5348240514082653 --ports 2 --control 127.0.0.1:9191 --state-file ../.tmp/simulator-2-5348240514082653.json --tui
```

两个实例对应设备 `5348240514082652`、`5348240514082653`，控制端口为 `9190`、`9191`，状态保存在各自的 `.tmp/` 文件。模拟器只连接已开通设备；端口数须与后台一致。

联调顺序：确认设备在线 → 用户选择端口和套餐 → 模拟付款 → 调整功率或刷卡 → 停止充电 → 核对计量、账单、退款及钱包流水。TUI 用 `m` 打开菜单、`Tab` 切页、`q` 退出；无界面 HTTP 控制和参数见 [Go 模拟器](../backend/internal/simulator/dc589/) 与 `./bin/simulator --help`。

## 后端检查、构建与测试

```sh
make check
make vuln
make build-all
# 启动隔离的 MySQL 和 Redis，迁移 wattharbor 单库并执行集成测试
bash scripts/db/test-integration.sh
```

默认门禁 `make check` 依次执行 Go 格式检查（`gofmt` / `goimports`）、静态分析（`go vet` 与 `golangci-lint`，内置 `staticcheck`）与竞态测试（`go test -race`），由持续集成兜底校验。构建产物为 `bin/gateway`、`bin/central`、`bin/simulator`（Windows 产物带 `.exe`），可运行 `make build SERVICE=central` 单独构建。

真库脚本启动隔离的 MySQL 和 Redis，执行 `wattharbor` 单库迁移、Gateway 持久化、Central 调度与长订单结算用例。微信签名夹具需要 Python 3 和 `cryptography`。自备连接可按 `make help` 的用法运行 `make test-integration`。DC589 契约测试（`make test-contract`）使用历史 Go 实现生成的字节和状态夹具。更多脚本细节见 [scripts 说明](../scripts/README.md)。

## 前端开发与构建

以下命令在各自前端目录执行：

| 目录 | 安装 / 开发 | 检查 / 构建 |
| --- | --- | --- |
| `frontend/admin-web` | `npm ci`、`npm run dev` | `npm test`、`npm run lint`、`npm run build` |
| `frontend/user-h5` | `npm ci`、`npm run dev` | `npm test`、`npm run lint`、`npm run build` |
| `frontend/miniprogram` | 零依赖，微信开发者工具直接打开 | `npm test`、`npm run check` |

产物为 `frontend/admin-web/dist`、`frontend/user-h5/dist`；微信小程序为纯原生代码，微信开发者工具直接导入 `frontend/miniprogram`（按 `project.config.json` 的 `miniprogramRoot: "miniprogram/"` 加载）并配置真实 AppID，本地覆盖可复制 [config.local.example.js](../frontend/miniprogram/miniprogram/config.local.example.js) 为 `config.local.js`。按改动范围执行默认门禁、真库测试和前端验证。

## 持续集成与依赖更新

拉取请求和推送到 `main` 只运行持续集成，不发布镜像。各工作流按改动目录独立触发：

- 只改 `backend/**`、`Makefile` 或 `scripts/**`：运行后端门禁、契约测试与三程序编译（[后端持续集成](../.github/workflows/ci-backend.yml)）。
- 只改 `frontend/admin-web/**`：运行运营后台测试、lint 与构建（[运营后台持续集成](../.github/workflows/ci-admin-web.yml)）。
- 只改 `frontend/user-h5/**`：运行用户 H5 测试、lint 与构建（[用户 H5 持续集成](../.github/workflows/ci-user-h5.yml)）。
- 只改 `frontend/miniprogram/**`：运行原生小程序测试与完整性校验（[小程序持续集成](../.github/workflows/ci-miniprogram.yml)）。
- 仅修改文档等其余文件时，不启动上述工作流。

Dependabot 每周检查 Go 模块（`go.mod`）、`admin-web` 与 `user-h5` 的 npm 依赖、GitHub Actions 和部署镜像。Go 版本和 Node.js 大版本升级时同步调整对应的构建配置。[Dependabot 配置](../.github/dependabot.yml)
