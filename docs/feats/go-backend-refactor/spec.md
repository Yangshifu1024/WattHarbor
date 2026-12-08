# WattHarbor Go 后端整体重构方案

**状态**：已立项，进入 Phase 0（基础设施与三应用骨架搭建）。  
**决策记录**：[ADR 0006](../../adr/0006-go-backend-laravel-grant-gnet.md) · **索引**：[议题索引](../README.md)

## 背景与现有规模

WattHarbor 现行 Rust 后端共 223 个 `.rs` 文件、约 54,917 行源码，由 [backend/Cargo.toml](../../../backend/Cargo.toml) 交付三个可执行应用与两个共享 crate：

| 模块 | 路径 | 规模 | 职责 |
| --- | --- | --- | --- |
| **Central** | [backend/apps/central](../../../backend/apps/central) | 157 文件 / 38,837 行 | 公开用户与后台 HTTP 接口（`:8080`）、受控内网 HTTP 与指标（`:8081`）、9 类后台扫描/调度器、Goose 迁移器与开发种子 |
| **Gateway** | [backend/apps/gateway](../../../backend/apps/gateway) | 32 文件 / 7,275 行 | DC589/TCP 设备接入（`:9100`）、每板串行命令与连接替换、设备事件/采样/回执持久化、Outbox 发布与受控内网 HTTP（`:8082`） |
| **Simulator** | [backend/apps/simulator](../../../backend/apps/simulator) | 11 文件 / 4,917 行 | DC589 设备端模拟、本地 HTTP 控制（`:9190`）、状态快照恢复、`ratatui` TUI 与联调场景 |
| **protocol-dc589** | [backend/crates/protocol-dc589](../../../backend/crates/protocol-dc589) | 14 文件 / 2,821 行 | DC589 帧与报文纯编解码、Go 字节夹具兼容测试 |
| **backend-infra** | [backend/crates/backend-infra](../../../backend/crates/backend-infra) | 9 文件 / 1,067 行 | MySQL TLS 与隔离级别连接池、Redis Stream、内部 HTTP 客户端、Prometheus 指标、Outbox 与诊断 |

本次整体重构将后端开发语言从 Rust 迁回 **Go（1.27+）**，统一并收敛 Web 框架、RBAC 授权与设备 TCP 网关栈，同时保持外部契约、前端界面（`admin-web` 与 `miniprogram`）、MySQL Schema 及核心并发事务语义完整继承。

---

## 核心技术选型

| 能力域 | 目标选型 | 适用范围与约束 |
| --- | --- | --- |
| **语言与运行时** | Go 1.27+ | 满足 Laravel Go 与 `shipfastlabs/grant` 最低版本要求 |
| **Web 框架** | Laravel Go（`go.laravel.com`） | 同时承载 Central（`:8080` 与 `:8081`）与 Gateway 内网 HTTP（`:8082`）；框架类型仅限路由、中间件、配置与生命周期边界，不渗入核心用例与仓储 |
| **角色权限** | `github.com/shipfastlabs/grant/src/go` | 采用原生代码枚举静态角色方案；`admin_data_scope` 作为独立数据范围过滤层保留 |
| **TCP 设备网关** | `github.com/panjf2000/gnet/v2` | 仅在 Reactor 事件循环做非阻塞拆包；每连接绑定串行 Actor 顺序持久化并调用 `AsyncWrite` 回写 |
| **数据库与迁移** | `go.laravel.com/db` + `go-sql-driver/mysql` | 强制校验 `MYSQL_CA_PATH` 自定义 CA 与主机名（UTC 时区、`clientFoundRows=false`），显式控制事务隔离级别；继续沿用 [backend/migrations](../../../backend/migrations) 的 Goose SQL 与 `goose_db_version` 账本 |
| **Redis 与 Stream** | `github.com/redis/go-redis/v9` | 承接用户/后台会话 Lua 原子轮换与 Outbox Stream 发布 |
| **金融、导出与鉴权** | `shopspring/decimal`、`excelize/v2`、`golang-jwt/jwt/v5`、`pquerna/otp`、`golang.org/x/crypto/bcrypt` | 金额整数分、费率定点十进制、XLSX 导出、JWT/TOTP/Bcrypt 与现有落库格式完全兼容 |
| **可观测性** | `log/slog` + `prometheus/client_golang` | 结构化日志严禁敏感凭据；延续 `wattharbor_*` 与 `gateway_tcp_*` 指标名与标签 |
| **Simulator** | Go CLI + HTTP 控制 + TUI | 同步迁回 Go，移除 Rust 工具链依赖，保留 Windows 编译验收与既有状态快照兼容 |

---

## 架构边界与三域解耦（方案 C）

在部署拓扑上保持 `gateway` 与 `central` 两进程分离（及独立 `simulator` 工具），复用现行 [开发 Compose](../../../deploy/compose.dev.yaml) 与 [生产 Compose](../../../deploy/compose.prod.yaml)；在 Go 代码组织上对原 Central 进行彻底的三域解耦，避免业务面继续耦合：

```text
backend-go/
  cmd/
    central/                 # serve / migrate / dev-seed 入口
    gateway/                 # gnet(:9100) + Laravel Go 内网 HTTP(:8082) + Outbox/停止重试
    simulator/               # --protocol dc589 / --control / --tui / --state-file
  bootstrap/                 # Laravel Go 装配（Central 双端口 / Gateway 内网端口、DB/Redis、grant 注册）
  routes/                    # 按装配面隔离的 Laravel Go 路由注册
  roles/                     # grant 的 Permission 与 Role 枚举定义
  policies/                  # auth.Ability / Policy 与 DataScope 组合守卫
  internal/
    protocol/dc589/          # 零 DB/网络依赖的纯编解码与帧定界
    platform/                # mysql / migrations / redis / httpapi / metrics / diagnostics / outbox / serviceclient
    core/                    # 纯 Go 业务用例、领域规则与仓储（不依赖 Laravel Go HTTP 上下文）
    app/
      management/            # 后台管理接口装配面（JWT/MFA + grant + DataScope + 导出）
      user/                  # C 端用户接口装配面（微信/开发登录 + 用户 JWT + 支付回调）
      central/               # 受控内网接口装配面（X-Service-Token + /metrics + 后台任务）
    gateway/                 # gnet Server、Per-Conn Actor、Registry、命令调度、gateway_db 仓储与内网处理器
    simulator/               # DC589 设备模拟状态机、动态计量、本地控制与 TUI
```

### 强约束
1. `internal/app/management`、`internal/app/user` 与 `internal/app/central` 之间**严禁相互引用**，跨业务能力统一通过 `internal/core` 的窄接口或事务内能力完成，便于未来随时拆分为独立进程入口。
2. **双端口安全隔离**：
   - Central 公开端口（`APP_HTTP_ADDR`，默认 `0.0.0.0:8080`）仅挂载 `/health/live`、`/health/ready` 与 `management`/`user` 公开接口，对 `/metrics` 与 `/api/v1/internal/*` 明确返回 404；
   - Central 内网端口（`CENTRAL_INTERNAL_ADDR`，默认 `127.0.0.1:8081`）挂载 `/health/live`、`/health/ready`、`/metrics` 与 `X-Service-Token` 保护的 `/api/v1/internal/*`；
   - Gateway 设备口（`DC589_ADDR`，默认 `0.0.0.0:9100`）跑 `gnet/v2` TCP；内网端口（`GATEWAY_INTERNAL_ADDR`，默认 `127.0.0.1:8082`）跑 Laravel Go，仅暴露健康检查、指标与内部契约。

---

## 角色权限与网关并发设计

### 1. `shipfastlabs/grant` 静态角色方案
- 对照 [central_db 初始化迁移](../../../backend/migrations/central_db/0001_init.sql) 的种子角色与现役权限字典（过滤已退役权限），在 `roles/` 包以 Go 字符串类型定义全部现役 `Permission` 常量与四个内置 `Role`（`customer_admin`、`customer_ops`、`customer_cs`、`customer_finance`）。
- 角色分配关系存储于 `role_assignments`，业务鉴权通过 `grant.For(ctx, adminID).Authorize(...)` 与 Laravel `auth.Policy` 结合 `admin_user.auth_version` 实时校验；后台运营数据范围过滤（`admin_data_scope` 中的站点与厂商范围约束，定义见 [central_db 初始化迁移](../../../backend/migrations/central_db/0001_init.sql)）继续作为独立只读/加锁过滤层组合生效。
- 财务双人复核（退款审核、发票审核、计量复核、钱包风控解冻）保持操作人分离与实时 `customer_finance` 角色权限校验。
- 后台前端 `Roles.tsx` 在 Phase 3 同步收敛为只读角色与权限矩阵展示，不再提供运行时动态创建/修改/删除角色表单。

### 2. `gnet/v2` 设备网关并发模型
1. **Event-Loop 非阻塞拆包**：`OnTraffic` 仅读取缓冲区并用 `dc589.FramedLength` 切分完整帧后拷贝字节并 `Discard`，严禁在 Reactor 线程内访问 MySQL、Redis 或持长锁。
2. **Per-Connection 串行 Actor**：每条 TCP 连接在 `OnOpen` 通过 `ConnectionLimit` 准入后绑定固定容量的有界帧队列与单个消费 goroutine，确保同一设备连接严格按接收顺序完成“持久化事务提交 → `AsyncWrite` 发送协议 ACK”，同时保留每板 `operation` 互斥临界区。
3. **超时、替换与审计**：`OnTick` 周期核对 30 秒注册超时与三倍心跳周期读超时；同板号重新注册时按新 `sessionID` 替换旧连接并异步关闭旧连接；`OnClose` 按 `sessionID` 精确注销并在独立 5 秒超时内写入 `device_session` 审计记录。

---

## 同仓并行演进路线图

1. **Phase 0（当前阶段）**：落盘方案与 ADR；将仓库任务入口由 `tasks.mjs` 替换为 [Makefile](../../../Makefile)（保留 Rust 现行门禁并增加 `go-*` 并行目标）；在 `backend-go/` 搭建平台基础设施（`mysql`、`migrations`、`redis`、`httpapi`、`metrics`、`diagnostics`、`outbox`、`serviceclient`）、`roles` 静态权限定义以及 `central`/`gateway`/`simulator` 三应用双端口骨架与离线单元测试。
2. **Phase 1（DC589 协议 + Simulator）**：移植 `internal/protocol/dc589` 并复用现行 Go 字节夹具逐字节比对；完成 Go `simulator` 状态机、本地控制与 TUI，对接现有 Rust Gateway/Central 跑通 E2E 场景与 Windows 编译验收。
3. **Phase 2（`gnet` Gateway + Laravel Go 内网 HTTP）**：迁移 Gateway TCP 会话、命令/回执、过程采样、Outbox 与 `:8082` 内部接口；对接 Rust Central 进行交叉联调，并在 Linux Docker 环境完成真库与 `performance_schema` 并发锁验收。
4. **Phase 3（Central 核心业务分批迁移）**：按“身份会话与权限 → 主数据与方案配置 → 支付钱包与在线卡 → 充电生命周期计费与退款 → 定时任务与导出”五批次迁移至 `internal/core` 与 `internal/app/{management,user,central}`，同步更新 `Roles.tsx` 并逐批运行真库集成与并发测试。
5. **Phase 4（全量切换与 Rust 清退）**：切换 `deploy/` Dockerfile/Compose、[Makefile](../../../Makefile) 默认目标、CI 工作流与 `AGENTS.md`，更新规则检查后移除旧 Rust 代码并验证全链路交付。

---

## 风险与防护

- **Laravel Go / `grant` pre-1.0 变动风险**：锁定 `go.mod` 版本，并将 `go.laravel.com` API 隔离在 `bootstrap/`、`routes/`、`policies/` 与处理器入口；核心用例与仓储只依赖标准 `context.Context`、`database/sql` 与纯 Go DTO。
- **MySQL 精度与时间陷阱**：连接字符串统一强制 `parseTime=true&loc=UTC` 与会话 `UTC`；费率与电量小数严格以字符串/定点十进制传入 `shopspring/decimal`；仅迁移连接开启 `multiStatements=true`，业务连接池保持关闭。
- **跨系统 event-loop 差异**：macOS（`kqueue`）与生产 Linux（`epoll`）在 `gnet` 上的行为差异必须以 Docker Compose Linux 容器集成测试作为最终验收准绳。
