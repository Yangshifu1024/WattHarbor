# WattHarbor Rust 技术选型

当前使用 **Tokio + Axum + SQLx/MySQL + redis-rs**。Gateway 和 Simulator 共用 DC589 帧编解码，Central 使用现有 HTTP/JSON 和 MySQL 契约承接业务。工作区通过 `Cargo.lock` 固定构建版本。[重构方案](spec.md) · [目标架构](../../adr/0004-rust-gateway-central-deployment.md)

## 通用技术栈

| 场景 | 选型 | 用法与取舍 |
| --- | --- | --- |
| 工具链与构建 | Rust `1.100.0` stable、Edition `2024`、Cargo `resolver = "3"` | 在 `rust-toolchain.toml` 固定工具链，工作区统一声明依赖，在各应用按需启用 feature。提交 `Cargo.lock`，开发和产物使用 `--locked`。[Rust 发布公告](https://blog.rust-lang.org/2026/11/12/Rust-1.100.0/) · [Cargo resolver](https://doc.rust-lang.org/edition-guide/rust-2024/cargo-resolver.html) |
| 异步和停机 | `tokio 1`、`tokio-util 0.7` | 三个应用统一运行时。网络、计时和有界通道用 Tokio。以 `CancellationToken` 通知退出，等待已跟踪任务完成后释放连接池。设备任务、业务任务和监听按生命周期分组。[Tokio TaskTracker](https://docs.rs/tokio-util/latest/tokio_util/task/struct.TaskTracker.html) |
| HTTP 服务 | `axum 0.8`、`tower 0.5`、`tower-http 0.6` | Central 公开及内部 API、Gateway 内部 API、Simulator 本地控制复用同一框架。路由层集中映射鉴权、请求体上限、截止时间、错误、追踪和请求 ID。Axum 提取和路由错误映射为现有公开 JSON 外壳，支付回调单独读取原始请求体。[Axum](https://docs.rs/axum/latest/axum) · [Tower HTTP 追踪](https://docs.rs/tower-http/latest/tower_http/trace/struct.TraceLayer.html) · [Go 响应映射基线](https://github.com/Yangshifu1024/WattHarbor/blob/37d56cbead476cae42dc0251877c723e3ac7625d/backend/internal/platform/httpapi/gin.go) |
| HTTP 客户端 | `reqwest 0.13`、Rustls（AWS-LC） | 分别装配内部 API 和微信客户端，复用连接，显式配置连接及总超时。关闭自动重定向和写请求传输层重试。写操作的查询、重试、退避由用例按原编号控制。[Reqwest feature](https://docs.rs/crate/reqwest/0.13.4/features) · [重试策略](https://docs.rs/reqwest/0.13.4/reqwest/retry/fn.never.html) |
| DTO、错误与配置 | `serde 1`、`serde_json 1`、`thiserror 2`、`anyhow 1`、`std::env` | 公开 DTO、内部 DTO、持久化记录和领域类型各在现有边界转换。用黄金样本锁定 Go 的空值、时间、ID、二进制 Base64 与字段名。领域与协议定义有类型的错误，应用入口追加启动和退出上下文。配置直接读取已注入的环境变量，启动时校验，按现有文件路径读取敏感材料。 |
| 日志和指标 | `tracing 0.1`、`tracing-subscriber 0.3`、`prometheus` | 结构化字段写入 stdout，Prometheus 采集路由模板、有限状态、TCP 连接、任务与 SQLx 池指标。旧抓取路径保留兼容入口，每个应用只需抓取一次。SQLx 池指标使用实际可读的连接和空闲数。[指标实现](../../../backend/rust/crates/backend-infra/src/metrics.rs) · [运维说明](../../operations.md) |

## Gateway 与 Simulator

| 场景 | 选型 | 用法与取舍 |
| --- | --- | --- |
| DC589 和 TCP | `tokio::net`、`tokio_util::codec`、`bytes 1` | 共享库实现纯帧及字段编解码，TCP 层接入 `Decoder`、`Encoder`，支持半包、粘包和 EOF 处理。按现有 `LEN` 验证完整帧最多 257 字节，保留帧错误断开及固件兼容语义。Gateway 使用每连接有界写队列和每设备操作串行化。未来协议按监听端点配置和静态注册装配。[Decoder 契约](https://docs.rs/tokio-util/latest/tokio_util/codec/trait.Decoder.html) · [Go 帧实现](https://github.com/Yangshifu1024/WattHarbor/blob/37d56cbead476cae42dc0251877c723e3ac7625d/backend/internal/protocol/dc589/frame.go) |
| Simulator 交互 | `clap 4`、Ratatui + Crossterm、Axum | Clap 提供 `--protocol`、网络地址、场景和无界面参数。TUI 与本地 HTTP 发送同一套有类型命令到设备状态机，测试可让虚拟时间驱动心跳和故障。Serde 适配旧 JSON，状态文件通过临时文件和替换落盘，以重启和待确认报告恢复测试验证。[Ratatui 终端后端](https://ratatui.rs/concepts/backends) · [Go 状态与控制基线](https://github.com/Yangshifu1024/WattHarbor/blob/37d56cbead476cae42dc0251877c723e3ac7625d/backend/internal/gateway/simulator/dc589/behavior.go) |

## 数据、任务与计费

| 场景 | 选型 | 用法与取舍 |
| --- | --- | --- |
| MySQL | `sqlx 0.9`，明确启用 `mysql`、`runtime-tokio`、`tls-rustls-aws-lc-rs`、`time`、`bigdecimal`、`json` | 用参数绑定和显式投影迁移现有 SQL，审查锁、隔离级别、生成列、唯一键和受影响行数。建连时设定 UTC 与默认隔离级别。需要当前读的事务在既有锁范围内使用显式锁定读取或对应隔离级别。连接上限按 SQLx 池配置，业务和任务在生产同库时复用连接池。构建使用在运行时绑定的查询，SQL 兼容性由 MySQL 8.4 集成门禁验证。[SQLx feature](https://docs.rs/crate/sqlx/0.9.1/features) · [类型映射](https://docs.rs/sqlx/latest/sqlx/mysql/types/index.html) · [现有锁与隔离约定](../../architecture-boundaries.md) |
| MySQL 连接安全 | Rustls，`MySqlSslMode::VerifyIdentity`，指定 MySQL CA | 在开发与部署栈配齐 CA 和与连接主机名匹配的服务证书。SQLx 关闭默认 feature，MySQL 8.4 的 `caching_sha2_password` 走已验证的 TLS。依赖检查验证 `mysql-rsa` 处于关闭状态。用新建账号、数据库重启和证书错误测试覆盖认证全流程。[SQLx MySQL RSA feature 说明](https://github.com/transact-rs/sqlx/blob/main/README.md) · [MySQL TLS 模式](https://docs.rs/sqlx/latest/sqlx/mysql/enum.MySqlSslMode.html) · [RSA 依赖公告](https://rustsec.org/advisories/RUSTSEC-2023-0071.html) |
| 数据迁移 | `central migrate` + SQLx 连接 + 现有 `goose_db_version` | 子命令专门执行仓库当前的 Goose `Up` SQL、单库版本映射和预检，以独占迁移确保只有一个执行者。沿用 Goose 历史作为版本账本。MySQL DDL 失败时停止，核对结构后恢复，只有成功应用的版本进入历史。Rust 子命令已通过空库、恢复副本和故障重放验收并接管。[迁移与单库编排](../../../backend/rust/apps/central/src/migrations.rs) · [SQLx Migrator 契约](https://docs.rs/sqlx/latest/sqlx/migrate/struct.Migrator.html) |
| Redis | `redis 1` 即 redis-rs，Tokio `ConnectionManager`、Lua、Streams | Central 分别维护缓存和 Stream 连接，Gateway 使用独立 Stream 连接。复用现有会话 key、TTL、Lua 轮换和清除语义。Outbox 以 `XADD` 发布，按数据库发布标记恢复，断线导致结果未知时复用事件 ID；Redis 连接重建仅恢复传输能力。[Redis Rust 客户端](https://redis.io/docs/latest/develop/clients/rust) · [ConnectionManager](https://docs.rs/redis/latest/redis/aio/struct.ConnectionManager.html) · [Go 会话脚本基线](https://github.com/Yangshifu1024/WattHarbor/blob/37d56cbead476cae42dc0251877c723e3ac7625d/backend/internal/platform/sessiontoken/token.go) |
| 任务和调度 | Tokio 周期任务、MySQL 持久任务与 Outbox、`time 0.3` | 保留下一执行时间、租约、代际、重试与重启恢复。按 Go 语义处理五/六字段、UTC、日期匹配和 `@every` 等描述式语法，保留 64 字节和时区覆盖校验。使用现有的 `time` 做有界日历搜索。[Rust 执行计划](../../../backend/rust/apps/central/src/schedule/plan.rs) · [Go 调度基线](https://github.com/Yangshifu1024/WattHarbor/blob/37d56cbead476cae42dc0251877c723e3ac7625d/backend/internal/worker/schedule/scheduler.go) |
| 金额和时间 | `i64` 整数分、`bigdecimal 0.4`、`time 0.3` | BigDecimal 支持 MySQL `DECIMAL` 和中间结果精确表示。计费封装显式复现 `shopspring/decimal` 除法保留 16 位小数、半值远离零的规则，电费、服务费分别汇总后转整数分并检查溢出。数据库按 UTC，计费分段和 DC589 依照现有北京时间转换，DTO 时间按现有格式输出。依赖审计发现 `chrono` 被标记为停止维护，协议时间已采用 `time`。[RustSec 公告](https://rustsec.org/advisories/RUSTSEC-2026-0543.html) · [BigDecimal 舍入 API](https://docs.rs/bigdecimal/latest/bigdecimal/struct.BigDecimal.html) · [Go 费用汇总基线](https://github.com/Yangshifu1024/WattHarbor/blob/37d56cbead476cae42dc0251877c723e3ac7625d/backend/internal/domain/charging/cost.go) · [Go 计费分段基线](https://github.com/Yangshifu1024/WattHarbor/blob/37d56cbead476cae42dc0251877c723e3ac7625d/backend/internal/domain/charging/scheme_cost.go) |

## Central 认证、支付和导出

| 场景 | 选型 | 用法与取舍 |
| --- | --- | --- |
| 登录与授权 | `jsonwebtoken 10`（AWS-LC）、`bcrypt`、`totp-rs`、`subtle` | `HS256` 显式限制算法、有效期和用户/管理员 claims，旧新令牌交叉验证。保留旧密码摘要、成本和长度语义，bcrypt 运算放在受限阻塞执行中。固定现有 TOTP 算法、步长和时钟窗口，验证返回的命中时间步仍由 MySQL 事务防重放。服务令牌保留固定时间匹配。[JWT 验证](https://crates.io/crates/jsonwebtoken) · [bcrypt 参数](https://docs.rs/bcrypt/latest/bcrypt/fn.non_truncating_hash.html) · [TOTP](https://docs.rs/totp-rs/latest/totp_rs/) · [当前 JWT](https://github.com/Yangshifu1024/WattHarbor/blob/37d56cbead476cae42dc0251877c723e3ac7625d/backend/internal/platform/auth/jwt.go) · [当前 TOTP](https://github.com/Yangshifu1024/WattHarbor/blob/37d56cbead476cae42dc0251877c723e3ac7625d/backend/internal/platform/auth/totp.go) |
| 微信支付 API v3 | `reqwest`、`aws-lc-rs`、`rustls-webpki` | Central 处理 JSAPI 下单、前端支付参数签名、退款创建和查询、通知与证书轮换。RSA-SHA256 和 AES-256-GCM 复用 AWS-LC，平台证书由 Rustls 的 PEM 和 X.509 支持读取及验签。信任材料按证书序列号和有效期管理。通知先验签、解密和核对交易字段，再幂等入账。[微信支付 API v3](https://pay.wechatpay.cn/doc/v3/merchant/4012081606) · [Rust 渠道](../../../backend/rust/apps/central/src/payment_channel/wechat.rs) |
| 文件导出和前端交付 | 有界 CSV 写入、`rust_xlsxwriter`、`tower-http` 文件服务 | 单份导出上限 50,000 行。保持原列、数据范围、表格公式转义和任务目录，阻塞任务检查取消，下载时核验权限。Node 构建的后台和 H5 放入发布镜像，由 Central 提供静态文件与页面路由，Caddy 处理公开 HTTPS。[导出实现](../../../backend/rust/apps/central/src/admin/exports.rs) · [文件路由](../../../backend/rust/apps/central/src/web.rs) |

## 构建、验证与切换条件

生产镜像使用 Debian 12 bookworm slim 多阶段构建。Rust HTTP 与 MySQL TLS 使用 Rustls，镜像提供系统 CA 和时区数据。发布产物为 `gateway`、`central`、`simulator`，迁移与种子作为 `central` 子命令执行。Linux 验收使用隔离 Compose，模拟器的原生 Windows 验收使用 GitHub Actions。[生产容器构建](../../../deploy/Dockerfile.rust) · [Windows 工作流](../../../.github/workflows/simulator-windows.yml) · [模拟器启动脚本](../../../scripts/dev/simulator.mjs)

工作区门禁采用 `cargo fmt --all -- --check`、`cargo clippy --locked --workspace --all-targets -- -D warnings`、`cargo test --locked --workspace` 和 `cargo build --locked --release --workspace`。依赖启用 `cargo audit`，核对 feature 树和三个发布用 bin target。SQL、锁与迁移测试复用既有 Compose 的 MySQL 8.4 和 Redis 8，使用隔离夹具。异步 HTTP 用 `tower::ServiceExt::oneshot` 验证处理器，并通过真实 TCP 测试跨进程的超时和重启。[开发 Compose](../../../deploy/compose.dev.yaml) · [现有真库测试入口](../../../scripts/db/test-integration.mjs)

| 验证节点 | 通过条件 |
| --- | --- |
| 建工作区后 | 三应用及生产镜像可锁定构建。SQLx 在 MySQL 冷启动后以验证身份的 TLS 接入，证书名或 CA 错误时连接失败。核对 `BIGINT UNSIGNED`、`DECIMAL`、`DATETIME(3)`、JSON、可空列和 `UPDATE` 行数。用独立连接复现 Go 的 `READ COMMITTED`、行锁及唯一键行为，确认其他事务的池会话隔离级别。 |
| Simulator / Gateway 迁移 | DC589 独立 Go 样本逐字节相符，Rust Simulator ↔ Go Gateway 和 Go Simulator ↔ Rust Gateway 通过真实 TCP。覆盖发前/收后断线、迟到回执、写队列满、旧状态恢复及优雅退出。Redis 断线后设备事件 Outbox 可继续发布，并能按事件 ID 核对重复。 |
| Central 迁移 | 以 Go 产生的黄金样本比对计费明细和最终整数分，包含半分、跨费率、最大允许值和缺失证据。验证 JWT、bcrypt、TOTP、Redis 会话与 cron 跨版本兼容。真库测试覆盖设备开通与厂商变更互斥、重复回调、钱包并发与退款额度。 |
| 真实支付和部署切换前 | 用测试密钥及 Go 兼容夹具验证签名成功与拒绝、原始请求体篡改、证书轮换、回调重复、金额/身份不匹配、退款超时查原单，再完成真实商户的下单、通知与退款验收。用旧单库/三库备份演练 `central migrate`，验证 Goose 历史和回滚读写。关键契约通过后，Rust Central 整体接管业务写入和任务。 |

依赖、构建和兼容验证记录见重构方案。真实商户、设备和生产切换按运行手册验收。[实施记录](spec.md#验收门槛) · [运行手册](../../operations.md#上线验收)
