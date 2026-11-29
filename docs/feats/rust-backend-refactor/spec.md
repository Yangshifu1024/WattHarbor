# WattHarbor Rust 后端重构方案

**状态**　Rust 重构已实施，隔离环境的功能验收通过。发布产物为 `gateway`、`central`、`simulator`。生产编排运行 Gateway 和 Central，Simulator 按需运行。真实微信商户、DC589 实机及生产切换留在上线验收。[架构决策](../../adr/0004-rust-gateway-central-deployment.md) · [技术选型](technology-stack.md) · [全量功能验证](#全量功能验证)

## 当前实现与目标边界

重构前，Go 入口 `wattharbor` 在一个进程内运行 `user`、`admin`、`central`、`gateway`、`worker`，通过进程内 HTTP 调用内部处理器。设备使用 DC589/TCP，模拟器入口为 `simulator-dc589`。生产默认 MySQL `wattharbor` 单库，开发默认同一 MySQL 实例三库。旧版 Caddy 公网白名单指向单体 HTTP 8080，DC589 设备连接 TCP 9100。[现有装配](https://github.com/Yangshifu1024/WattHarbor/blob/a7a2ff87586ea47532cf71a06b65aef3961e5019/backend/internal/application/monolith/app.go) · [现行生产 Compose](../../../deploy/compose.prod.yaml) · [现行开发 Compose](../../../deploy/compose.dev.yaml)

| 应用 | 职责 | 从 Go 迁入的主要部分 |
| --- | --- | --- |
| **Gateway** (`gateway`) | 设备注册和接入校验、会话和在线状态、协议解析、采样与设备事件、设备侧端口占用、命令记录/下发/回执、停止重试、设备事件 Outbox 发布。通过内部接口提供采样、在线状态和运行证据 | `gateway`、`protocol`，以及 `worker` 中的设备 Outbox 发布 |
| **Central** (`central`) | 用户/管理/公开 API、认证与权限、站点/厂商/设备运营、套餐、订单、钱包和卡券、支付、计量结算、退款、审核、告警、导出。负责充电业务授权、付款后启动、回执同步、自动停止判定、计费退款扫描、调度和业务 Outbox | `user`、`admin`、`central`，以及其余 `worker` 任务 |
| **Simulator** (`simulator`) | 扮演设备，通过 TCP 接入 Gateway。保留无界面运行、本地控制 API、TUI、测试场景及重启恢复。首个协议为 `dc589` | `cmd/simulator-dc589`、`gateway/simulator/dc589`、对应开发脚本 |

```mermaid
flowchart LR
    Client["后台 / H5 / 小程序 / 支付回调"] --> Caddy -->|"HTTP 8080"| Central
    Device["DC589 实机"] <-->|"TCP 9100"| Gateway
    Simulator <-->|"设备协议"| Gateway
    Central <-->|"内网 HTTP/JSON · 授权、命令、证据与回执"| Gateway
    Central --> MySQL[("MySQL · 业务及任务表、厂商表")]
    Gateway --> DeviceDB[("同一 MySQL 实例 · 接入及设备表")]
    Central --> Cache[("Redis Cache")]
    Central --> Stream[("Redis Stream")]
    Gateway --> Stream
```

## 进程接口与恢复

- **公开接口**。Central 沿用 `/api/v1/user/*`、`/api/v1/admin/*`、`/api/v1/public/*` 和现有后台/H5 路径及部署交付方式。通过实际路由、错误码和契约测试核对请求行为、JSON 字段、空值、时间、单位和大整数 ID 字符串。Caddy 将现有公开白名单切到 Central，支付回调 URL 保持可用。[Caddy 配置](../../../deploy/Caddyfile) · [用户路由](../../../backend/rust/apps/central/src/user/mod.rs) · [后台路由](../../../backend/rust/apps/central/src/admin/mod.rs)
- **内部接口**。复用 `/api/v1/internal/*` 的 HTTP/JSON、`X-Service-Token` 和错误语义。Central 拉取待处理启动结果、结束、卡事件及故障，派发启动、停止和补偿，读取采样及设备状态。Gateway 下发前实时向 Central 查询订单授权。两边的内部接口只绑定内网，使用受控连接和请求截止时间。Central 内的调度任务直接调用所属用例，可通过同一适配层保留过渡期内部路由。写请求在超时后用原业务 ID 查询或重试，按契约区分明确拒绝和结果未知。[原 Central 内部契约](https://github.com/Yangshifu1024/WattHarbor/tree/37d56cbead476cae42dc0251877c723e3ac7625d/backend/internal/contracts/central) · [原 Gateway 内部契约](https://github.com/Yangshifu1024/WattHarbor/tree/37d56cbead476cae42dc0251877c723e3ac7625d/backend/internal/contracts/gateway)
- **命令和回执**。Gateway 先持久化命令和发送尝试，再通过当前设备会话下发。保留每设备操作串行化、设备/端口/命令会话匹配，以及设备事件提交后才发协议 ACK。Central 以原编号接收并幂等保存业务回执。结束流程沿用冻结首次投递计量证据、Central 提交结束回执与计费任务、Gateway 按原订单释放占用、标记事件已处理的顺序。断线或迟到回执时保留占用及补偿路径，由权威回执推进状态。[业务契约](../../business-contracts.md#支付启动与结束) · [原结束结果同步](https://github.com/Yangshifu1024/WattHarbor/blob/37d56cbead476cae42dc0251877c723e3ac7625d/backend/internal/worker/charge/end_sync.go)
- **恢复与就绪**。拆除共享进程内唤醒后，以持久任务定时扫描兜底，低延迟唤醒可在验证延迟后再纳入。两应用分别提供 `/health/live`、`/health/ready` 和内部指标。Gateway 就绪检查监听和设备数据库，Central 检查本地依赖、任务运行及与 Gateway 的同步能力，避免双向就绪等待。Central 短时不可用时，Gateway 仍可处理可独立持久化的设备上报，需实时授权的命令按原契约失败或待恢复。停机先退出就绪并停止接收新请求和连接，再收敛会话、任务及数据库连接。记录重连量、同步积压、未知命令、任务龄和 Outbox 发布延迟。[当前启动与停机](https://github.com/Yangshifu1024/WattHarbor/blob/a7a2ff87586ea47532cf71a06b65aef3961e5019/backend/internal/application/monolith/app.go)

## 数据归属与兼容

| 数据 | 写入归属与迁移方式 |
| --- | --- |
| 订单、支付、钱包、退款、结算、运营配置、权限与任务 | Central。沿用 `central_db` 及 `worker_db` 对应表和事务，保留订单/支付/钱包的锁、快照、审计、唯一键、幂等凭据与 Outbox。开发三库下 Central 使用业务与任务库连接，生产继续使用原单库。 |
| 运行设备、接入端口、命令、会话、计量原始记录、投递和重试 | Gateway。Central 经内部接口取证据和请求状态变更。`active_port_charge` 是 Central 的业务占用，`device_port` 是 Gateway 的设备侧占用，由既有授权、回执及释放流程衔接。 |
| 厂商表 `vendor` | 管理用例与唯一写入方迁入 Central，表先留在现有物理位置。当前厂商适配器变更需排他锁并检查已有设备，设备开通对同一厂商行取共享锁。Central 的专用仓储在同一 MySQL 事务中保留锁和设备引用检查，Gateway 保留接入所需的厂商读取。以并发真库测试验证厂商变更与设备开通的原有结果。 |
| Outbox 与 Redis | Gateway 发布设备 Outbox，Central 发布用户和后台 Outbox。保留单库 `gateway_event_outbox` 与三库 `gateway_db.event_outbox` 映射，以及 Redis Stream 名称、字段、稳定事件 ID 和业务回执去重。切换前移交各自发布任务，避免两个版本同时领取同一来源。 |

沿用 MySQL 初始化 SQL、Goose 版本历史和现有数据卷。Rust 期由 `central migrate` 承接一次性迁移，复现三库路径、单库合并顺序和历史版本识别，以空库、从现库备份恢复两类演练验收。独立迁移账号执行 DDL，运行账号按表授权并验证锁定读取所需权限。迁移窗口不合库、不重命名表，不引入旧版本无法读取的落库格式。种子功能可放在 `central dev-seed` 子命令，运维和测试继续由现有脚本驱动。[单库迁移](https://github.com/Yangshifu1024/WattHarbor/blob/a7a2ff87586ea47532cf71a06b65aef3961e5019/backend/cmd/migrate/unified.go) · [运行账号](../../operations.md#迁移与运行账号) · [原厂商和开通事务](https://github.com/Yangshifu1024/WattHarbor/blob/37d56cbead476cae42dc0251877c723e3ac7625d/backend/internal/gateway/repo/provision_repo.go)

以 Go 产生的样本检验 Rust 落库编码和反向读取，覆盖历史 `device_event` 事件 JSON 和 `EnergyMilliKWh` 字段（实际单位 Wh）、二进制载荷、冻结请求、命令和订单编号、Redis 会话以及模拟器状态文件。金额用整数分，费率按定点十进制和原舍入规则，量测字段标明 Wh/kWh、秒和 0.1 W；数据库时间按 UTC 解析，业务日界和 DC589 本地时间沿用北京时间。离线与缺失功率保留缺失语义。历史证据不足沿用人工复核。[原协议事件字段](https://github.com/Yangshifu1024/WattHarbor/blob/37d56cbead476cae42dc0251877c723e3ac7625d/backend/internal/protocol/adapter.go) · [业务计量规则](../../business-contracts.md#方案与计量)

## Rust 工作区和协议扩展

Cargo 工作区位于 `backend/rust/`，数据库迁移在 `backend/migrations/`。旧 Go 实现及测试通过 Git 历史查阅。固定样本和隔离联调继续验证兼容性。按技术选型固定工具链与依赖，构建三个应用。[版本基线、依赖归属和验证安排](technology-stack.md)

```text
backend/rust/
  Cargo.toml
  apps/gateway/           # TCP 会话、接入仓储、内部 API
  apps/central/           # HTTP、业务用例、仓储、后台任务、维护子命令
  apps/simulator/         # 场景、设备状态、本地控制、TUI
  crates/backend-infra/   # MySQL、Redis、HTTP 客户端、指标和任务观测
  crates/protocol-dc589/  # DC589 帧与字段编码/解码
```

Gateway 当前监听 DC589，接入时校验设备所属厂商配置的协议。Simulator 通过 `simulator --protocol dc589` 选择设备端驱动，省略参数时默认 `dc589`。两端共用纯编解码库，各自实现平台侧与设备侧状态机。Central 使用内部命令和事件 DTO，并复用卡余额的单位换算和故障码解释。新增协议时增加编解码和平台侧接入适配器，并注册 Simulator 的协议子入口。使用独立 Go 字节样本与真实 TCP 交叉联调来检验共用编解码库，避免两端以同一种错误方式解析却通过联调。[DC589 规范](../../protocols/dc589.md) · [现有模拟器](https://github.com/Yangshifu1024/WattHarbor/blob/a7a2ff87586ea47532cf71a06b65aef3961e5019/backend/cmd/simulator-dc589/main.go)

Simulator 首轮覆盖现有 `by-energy`、`by-time`、`stop-on-command`、`reject-start`、`fault`、`silent`、`reconnect` 场景，保留 loopback `GET /state` 和 `POST /events`、调功率、插拔、刷卡/移卡、查余额和重连。`scripts/dev/simulator.mjs --number 1|2` 继续管理实例，支持从旧 JSON 恢复进行中的充电和待确认报告。交叉验收完成前保留旧程序作为联调基线。[模拟器操作](../../operations.md#模拟器操作)

### 首批实施记录

`backend/rust/` 已固定 Rust 1.100.0 工具链并生成 `Cargo.lock`。共享库实现 DC589 帧校验、可选 TCP 分帧和接入报文 A0/A1、A4–A7、A8/A9。测试比对 Go 生成的字节样本，覆盖 BCD、XOR、长度边界、半包和粘包。[Cargo 工作区](../../../backend/rust/Cargo.toml) · [协议测试](../../../backend/rust/crates/protocol-dc589/tests/go_wire.rs)

开发栈就绪并通过 `node scripts/dev/prepare.mjs` 开通设备后，在 `backend/rust/` 运行以下命令，等待 Go Gateway 确认注册、校时和空闲心跳。板号和端口须匹配后台配置，同一板号只运行一个实例。

```sh
cargo run --locked -p simulator -- --protocol dc589 --gateway 127.0.0.1:9100 --board-id 5348240514082652 --ports 2 --once
```

实测 Go 开发栈收到校时、心跳设置应答和双端口空闲心跳，MySQL 中看到对应事件与已结束的设备会话。未开通板号返回失败。省略 `--once` 时模拟器持续发送空闲心跳。对端主动关闭 TCP 后，release 产物会重新注册，收到 SIGTERM 后顺利退出。[Rust 模拟器入口](../../../backend/rust/apps/simulator/src/main.rs)

阶段 0 已通过现有 Go 默认检查和序列化契约测试。Cargo 工作区与 DC589 接入覆盖阶段 1、2 的部分验收，已通过格式、Clippy、测试、release 构建和依赖审计。后续交叉联调仍以现有 Go 实现为基线。

### 充电链路实施记录

Simulator 支持 `by-time`、`by-energy`、`stop-on-command` 和 `reject-start`。前两项按 B7 的授权模式决定时间或电量额度。充电期间上报 A4 计量，B8 和 BA 回显各自命令会话号。BB 以零会话号和原订单号上报最终计量。同一进程重连后逐字节重发未确认的 BB。等待 BC 超过 15 秒时重连，收到匹配端口的成功确认后允许该端口接收新订单。[指令编解码](../../../backend/rust/crates/protocol-dc589/src/charge.rs) · [充电状态](../../../backend/rust/apps/simulator/src/dc589/charging.rs) · [TCP 重连测试](../../../backend/rust/apps/simulator/tests/tcp_charging.rs)

开发栈就绪后，在 `backend/rust/` 运行模拟器。以下示例以固定 250 W 等待平台远程停止，省略 `--power` 则使用 150 W。

```sh
cargo run --locked -p simulator -- --protocol dc589 --board-id 5348240514082652 --ports 2 --scenario stop-on-command --power 2500
```

Go 开发栈的 S1 通过，时长套餐订单完成并结算 1 分，当次联调记录了平台 `duration_exhausted` 截止。单元测试独立验证时长和电量自然结束。S3 通过，启动回执为拒绝，支付单全额退回 100 分且释放端口占用。S2 使用启动时固定 250 W 代替运行中调功率，沿用脚本的其他流程和断言。用户停止后产生 6 段带功率的计量，结算 2 分并退回差额 98 分。以上使用模拟支付与开发设备。[现有联调场景](../../operations.md#全链路场景验收)

### 本地控制与动态计量实施记录

模拟器默认在 `127.0.0.1:9190` 提供 `GET /state` 和 `POST /events`。`--control` 接受 IPv4 或 IPv6 环回地址，设为空字符串时关闭监听。`--once` 只运行接入验证。状态返回在线标记、端口配置、活动充电和心跳周期。事件支持 `state`、`power`、`plug`、`unplug` 和 `heartbeat`。[Rust 控制接口](../../../backend/rust/apps/simulator/src/dc589/control.rs)

```sh
cargo run --locked -p simulator -- --scenario stop-on-command --control 127.0.0.1:9190
```

在另一个终端调整 1 号端口到 250 W，或模拟拔出后重新插入。

```sh
curl -fsS http://127.0.0.1:9190/state
curl -fsS -H 'Content-Type: application/json' -d '{"type":"power","port":1,"power_deciwatts":2500}' http://127.0.0.1:9190/events
curl -fsS -H 'Content-Type: application/json' -d '{"type":"unplug","port":1}' http://127.0.0.1:9190/events
curl -fsS -H 'Content-Type: application/json' -d '{"type":"plug","port":1}' http://127.0.0.1:9190/events
```

控制事件与 TCP 指令在同一个设备循环中处理。修改功率或插拔前先累计旧功率区间，保留亚秒能量，编码报文时再按协议输出整数 Wh。拔出时 A4 明确上报零功率，配置功率留供重新插入。连接退避期间仍可查询状态和修改物理端口，重新注册后继续上报同一进程里的订单。[动态计量](../../../backend/rust/apps/simulator/src/dc589/charging.rs)

现有联调脚本的 S2、S5、S7 已通过。S2 在充电中调到 250 W，MySQL 同时保留 150 W 和 250 W 的 A4 样本，停止后结算 2 分、退回 98 分。S5 拔出后写入 0 W 样本，平台自动停机，结算 0 分并全额退回 100 分。S7 在 Go 单体中断期间保留进行中的订单，恢复后同一模拟器进程重新注册并继续写采样，用户停机只登记一条结束回执。S7 使用 `docker compose up --no-recreate --wait` 启动原容器并等待就绪。[联调脚本](../../../scripts/dev/e2e/scenarios.mjs)

### 进程重启与旧状态导入实施记录

使用 `--state-file` 启用状态保存，路径所在目录需已存在。重启时传入同一路径即可恢复设备身份、端口配置、进行中的订单、累计电量和待确认的 BB 结束帧。通过相邻的 `.lock` 文件防止多个进程同时写入。进行中约每秒保存一次，回复启动、停止及首次发送结束帧前先写入检查点。收到 BC 确认后删除对应待发记录。停机时长计入订单已用时间，停机期间的功率不计入累计电量。[状态文件实现](../../../backend/rust/apps/simulator/src/dc589/charging/state.rs)

从 Go 切换时，先关闭 Go 模拟器。首次启动传入新路径和原 Go 快照，板号及端口数须匹配。导入只读取 Go 文件，此后的启动直接使用 Rust 状态文件。

```sh
cargo run --locked -p simulator -- --scenario stop-on-command \
  --state-file /tmp/wattharbor-dc589-rust.json \
  --import-go-state /path/to/go-dc589-state.json
```

使用 Go 生成的快照校验了跨版本计量与 BB 字节。TCP 测试分别在 B8 应答后和 BB 确认前强制结束进程，验证活动订单恢复、逐字节重发 BB、确认后移除，以及保存失败时在发送 B8 前退出。[TCP 恢复测试](../../../backend/rust/apps/simulator/tests/tcp_charging.rs) · [Go 快照样本](../../../backend/rust/apps/simulator/tests/fixtures/go_dc589_snapshot.json)

Go 开发栈联调使用模拟支付。充电时将功率调至 250 W，强制结束 Rust 模拟器进程并用同一状态文件启动。Go Gateway 继续为同一订单写入 250 W 采样，用户停止后生成一条结束回执，计费任务完成，端口占用释放，模拟器将已确认的 BB 从状态文件移除。

### 传感器和端口故障实施记录

本地 `POST /events` 支持以下操作。状态接口返回当前温度、电压、烟感、高温阈值和各端口的故障码。

| 操作 | 示例请求 | 设备行为 |
| --- | --- | --- |
| 温度 | `{"type":"temperature","temperature_c":80}` | 范围 −50 至 205 °C。达到默认 80 °C 阈值时上报高温 C0，低于阈值时通过 A4 上报恢复。 |
| 电压 | `{"type":"voltage","voltage_v":231}` | 单位 V。更新 A4 及后续 C0 的读数。 |
| 烟感 | `{"type":"smoke","code":1}` | 非零触发烟感 C0，零清除。烟感状态在 A4 中优先于高温。 |
| 端口故障 | `{"type":"fault","port":1,"code":3}` | 3 表示输出故障，4 表示粘连，0 清除。故障端口的实时功率为零，B7 返回端口故障。B9 仍可结束活动订单并上报 BB。 |

设置状态后发送扩展 A4。启用状态文件时，先保存待发的 C0，再发送报文。整机和每个端口各按顺序发送，收到匹配的 C1 后保存确认结果，再发送队列中的下一条。断线、确认超时或进程重启后重发原始帧。[本地控制](../../../backend/rust/apps/simulator/src/dc589/control.rs) · [故障报文](../../../backend/rust/crates/protocol-dc589/src/fault.rs)

Go 快照可导入温度、电压、烟感、高温阈值、端口故障以及待确认的 BB 和 C0。旧版 Rust 快照中的新增字段使用默认值。与 Go 生成的样本比对了 A4、C0、C1 字节，TCP 测试强制结束进程，验证未确认的 C0 逐字节重发、同端口确认顺序及故障恢复后的输出功率。[报文测试](../../../backend/rust/crates/protocol-dc589/tests/go_wire.rs) · [TCP 恢复测试](../../../backend/rust/apps/simulator/tests/tcp_charging.rs)

Go 开发栈实测将高温、烟感和端口输出故障三种事件写入 MySQL，C0 原始载荷均保留 80 °C 和 231 V 读数。模拟器收到 C1 后清空待确认队列，清除故障后 Go Gateway 收到整机及端口恢复的 A4。

### 在线卡实施记录

本地 `POST /events` 支持刷卡、移卡和异步余额查询，卡号取非零的 32 位无符号整数。

| 操作 | 示例请求 | 设备行为 |
| --- | --- | --- |
| 刷卡 | `{"type":"card","port":2,"card":17564161}` | 首次贴卡发送 B6。持续贴着同一卡时只返回当前状态，换卡前需先移卡。平台通过 B7 授权启动，或通过 BD 返回余额不足或无效卡。 |
| 移卡 | `{"type":"remove-card","port":2}` | 清除本地贴卡状态，使下一次贴卡产生新的 B6。进行中的订单继续运行。 |
| 查余额 | `{"type":"balance","card":17564161}` | 发送 D0。收到 D1 后，通过 `GET /state` 的 `cards` 查看最新结果。 |

`GET /state` 的 `ports[端口].present_card` 表示当前贴卡，零表示无卡。`cards[卡号]` 保留最近一条 D1 或 BD 的 `valid`、`balance_tenths` 和 `denied`。余额单位为 0.1 元。余额不足时 BD 仍可返回有效卡。B6 申报本地配置金额，实际授权及计费沿用平台业务流程。[控制接口](../../../backend/rust/apps/simulator/src/dc589/control.rs) · [在线卡报文](../../../backend/rust/crates/protocol-dc589/src/cards.rs)

启用状态文件时，B6 发送前保存贴卡状态，重启恢复贴卡和卡状态缓存。B6 可能触发扣款，每次贴卡只尝试发送一次。若发送结果未知，先查询平台订单状态，再决定是否移卡重刷。旧 Go 快照可导入贴卡、卡状态缓存及本地刷卡金额。TCP 测试覆盖 B6/D0、BD/D1、进程重启去重，以及在线卡 B7 启动后 BB 保留消费类型与卡号。[状态文件](../../../backend/rust/apps/simulator/src/dc589/charging/state.rs) · [TCP 测试](../../../backend/rust/apps/simulator/tests/tcp_charging.rs)

Go 开发栈使用未登记的测试卡。持续贴卡和强制重启后只记录一次刷卡事件，移卡重刷才记录第二次。两次刷卡和一次余额查询均完成平台投递，模拟器分别收到 BD 和 D1。有效卡授权和启停使用 TCP 测试夹具验证。

### 设备参数读写实施记录

Rust 模拟器沿用 Go 的 33 字节五档参数表。C3 按固件校验顺序返回 C4 错误码。启用状态文件时，先保存参数再回送成功。C5 兼容标准零值载荷及空载荷，C6 回显最后接受的原始字节，包括音量、面板密码和 0.1 W 精度。E0 查询或设置移除检测功率，单位为 0.1 W。E1 回显请求会话，非法设置返回 `0xFFF1`。[报文实现](../../../backend/rust/crates/protocol-dc589/src/config.rs)

本地 `GET /state` 返回 Go 兼容的 `config` 视图及 `remove_power_deciwatts`。将编辑后的完整 `config` 随 `{"type":"config","config":…}` 发送到 `POST /events` 可应用模拟板参数。B6 和温度上报使用当前本地扣费金额和高温阈值。旧固件联调可用 `{"type":"request-config"}` 手动发送 C7，当前 Go Gateway 跳过这条请求。[本地控制](../../../backend/rust/apps/simulator/src/dc589/control.rs)

启用状态文件后，参数表和移除检测阈值随其他设备状态一起保存。导入 Go 快照时优先读取原始参数字节，旧 Rust 快照沿用保存的高温阈值和卡金额补齐表。测试比对 Go 生成的帧，覆盖接受与拒绝、参数逐字节读回，以及强制结束模拟器后的恢复。[状态文件](../../../backend/rust/apps/simulator/src/dc589/charging/state.rs) · [TCP 测试](../../../backend/rust/apps/simulator/tests/tcp_charging.rs)

Go 开发栈联调通过本地 TCP 转发注入测试命令，Go Gateway 将 C4 成功、C4 高温阈值越界、C6 参数及 E1 功率应答写入 MySQL。强制重启模拟器后仍可逐字节读回同一参数表，E0 查询返回已保存的 12.5 W 阈值。

### 分档与停机检测实施记录

普通时长和电量订单按峰值功率及当前参数表升档，并用新旧档位比例折算剩余时长或电量。C2 报告升档前后档位、剩余整分钟和当前功率，使用 Go Gateway 能解析的报文顺序。BB 携带实际已应用的档位。平台计费和长充模式保持原档位。[分档实现](../../../backend/rust/apps/simulator/src/dc589/charging/tuning.rs) · [Go 字节兼容测试](../../../backend/rust/crates/protocol-dc589/tests/go_wire.rs)

普通订单和平台计费订单遇到拔出，或有效功率持续不高于 E0 移除阈值，达到 `RemoveSeconds` 后主动上报结束，原因码为 1。启用 `StopWhenFull` 时，持续高于零且不高于 `FloatDeciWatts` 达到 `FloatSeconds` 会以原因码 2 结束。长充模式跳过这两项检测。`stop-on-command` 场景继续执行设备检测，授权额度用尽时等待平台命令。功率或插接恢复时结束相应连续检测区间，变更检测规则时从变更时刻重新计时。[停机检测实现](../../../backend/rust/apps/simulator/src/dc589/charging.rs)

状态文件保存已应用档位及连续检测时长，Go 快照的档位和秒数也可导入。进程停机期间暂停检测计时，重启后继续累计。测试覆盖时长和电量折算、长充豁免、低功率与拔出、浮充条件中断，以及快照恢复后继续计时。[状态文件](../../../backend/rust/apps/simulator/src/dc589/charging/state.rs) · [TCP 测试](../../../backend/rust/apps/simulator/tests/tcp_charging.rs)

Go 开发栈使用模拟支付创建订单，并将模拟板的拔出检测设为 5 秒。拔出后设备主动发送原因码 1 的 BB，平台保存一条结束回执，完成计费并释放端口占用。

### 场景与连接控制实施记录

Rust 模拟器补齐 `fault`、`silent` 和 `reconnect` 场景。故障场景默认起充后 5 秒模拟端口故障，先保存 C0 与原因码 3 的 BB，再上报。静默场景完成注册和首次 A8 后保持静默，供网关验证读超时。主动重连场景默认在线 3 秒后断开，再等待 3 秒重新注册，充电记录在连接间保留。可用 `--fault-after-seconds` 和 `--reconnect-after-seconds` 调整计时。[设备会话](../../../backend/rust/apps/simulator/src/dc589.rs)

控制接口的 `request-time` 可重新请求平台时间，`disconnect` 主动断线并保留充电。控制操作 `restart` 和平台 A2 复位会结束当前充电，保存并发送 BB 后重新注册。TCP 测试验证了故障场景的持久化、静默场景的线缆行为，以及主动重连与复位对同一订单的不同结果。[TCP 测试](../../../backend/rust/apps/simulator/tests/tcp_charging.rs)

Go 开发栈 S8 通过。模拟器在 5 秒连接和 5 秒退避的设置下反复重新注册，平台保留同一订单，最终由用户停机并完成计费，没有触发零功率误停。[S8 验收脚本](../../../scripts/dev/e2e/scenarios.mjs)

### 端口查询实施记录

B0 接收完整和精简两种查询。B1 与 A4 共用状态和计量编码，完整回复每帧最多携带十条活动计量，并保留全板活动端口总数。B2 返回 36 字节 B3，活动端口附带原订单、计量、消费类型与档位，未开通端口返回状态码 `0xff`。两类回复都回显请求会话号。[板级编码](../../../backend/rust/crates/protocol-dc589/src/connection.rs) · [单端口编码](../../../backend/rust/crates/protocol-dc589/src/port.rs)

协议测试比对 B3 规范样本并校验 B1 分片，TCP 测试覆盖活动、空闲与不存在的端口，以及精简回复的字段边界。[TCP 测试](../../../backend/rust/apps/simulator/tests/tcp_charging.rs)

### 本地启动实施记录

`POST /events` 的 `local-start` 模拟投币、离线卡及免费按键，消费类型为 0、1 和 4。填写端口及消费类型，离线卡可附卡号。额度为零时读取板配置，时间模式使用分钟，电量模式使用 0.01 kWh。B4 按 Go 格式带全零设备订单号、本地金额和秒精度启动时间，后续 BB 保留消费方式和卡号。[本地启动报文](../../../backend/rust/crates/protocol-dc589/src/port.rs)

启用状态文件时，发送前持久化活动订单和原始 B4。重连会重发相同字节，匹配端口的 B5 成功确认后才移除。旧 Go 快照支持导入本地活动订单和单端口待确认 B4。当前 Go Gateway 仍跳过 B4，兼容报文、强制重启重发及错误确认使用真实 TCP 测试夹具验证。[TCP 测试](../../../backend/rust/apps/simulator/tests/tcp_charging.rs)

### 终端与开发脚本实施记录

Rust Simulator 的 `--tui` 提供端口、卡片、参数、待确认报告与日志视图。使用 `Tab` 切页，`m` 打开操作菜单，方向键选择，`Enter` 打开事件草稿并再次提交，`Esc` 返回，`q` 退出。事件草稿沿用本地 HTTP 的 JSON 字段，支持粘贴和 `Ctrl+U` 清空。终端与 HTTP 控制并行使用同一设备队列，退出或信号取消时恢复终端。[终端实现](../../../backend/rust/apps/simulator/src/dc589/terminal.rs)

现有脚本增加 `node scripts/dev/simulator.mjs --rust --number 1`。它根据终端是否可用选择交互模式，按实例使用原有控制端口及独立 Rust 状态文件，首次运行可导入对应 Go 状态。[启动脚本](../../../scripts/dev/simulator.mjs)

Linux 伪终端测试验证切页、打开菜单、粘贴并提交调功率事件，通过 HTTP 核对结果并确认退出后终端模式已恢复。以无界面方式启动 2 号实例，验证控制端口及独立状态文件。Windows GNU 目标通过编译检查。

### Go 远端 Gateway 模式实施记录

同时设置 `GATEWAY_REMOTE_URL` 和 `CENTRAL_INTERNAL_ADDR` 后，现有 Go 应用将 Gateway 内部请求发往配置的 HTTP(S) 地址，并在独立内网端口提供带服务令牌的 Central 内部接口。Go 应用停止装配设备 TCP 服务与设备 Outbox 发布任务，公开接口继续由原入口提供。两个变量均为空时沿用原装配方式。[进程与路由装配](https://github.com/Yangshifu1024/WattHarbor/blob/a7a2ff87586ea47532cf71a06b65aef3961e5019/backend/internal/application/monolith/app.go) · [内部调用](https://github.com/Yangshifu1024/WattHarbor/blob/a7a2ff87586ea47532cf71a06b65aef3961e5019/backend/internal/application/monolith/remote_gateway.go)

在开发 Compose 中以 HTTP 测试服务作为独立 Gateway，验证了实际轮询、服务令牌、公开接口隔离、指标抓取和设备 TCP 端口关闭。停止测试服务后，公开入口的就绪检查返回 503，存活检查仍返回 200。该联调覆盖过渡模式的进程边界。

### DC589 平台侧接入报文实施记录

共享协议库新增平台侧 A0 和 A4 解析，保留板号前导零、厂商十六进制模块与 SIM 标识、固件原始字节以及 A4 分片信息。短心跳不含遥测，扩展心跳缺少的端口计量保持缺失。A1、A5、A6 和 A9 编码沿用 Go 的帧格式、应答会话号和北京时间，A7 区分确认成功、设备拒绝和报文错误。[平台侧编解码](../../../backend/rust/crates/protocol-dc589/src/platform.rs)

Go 字节夹具覆盖 A0、A1、A4、A5、A6、A7 和 A9，并检查多帧遥测以及板号、端口范围、秒数和截断校验。有无 TCP feature 的协议测试均通过。[兼容测试](../../../backend/rust/crates/protocol-dc589/tests/go_wire.rs)

### Rust 数据连接实施记录

共享连接库使用 SQLx 0.9.1 和 redis-rs 1.8.3。MySQL 连接必须提供 CA 文件，校验服务端证书和主机名。连接池在新建会话时设置 UTC，并按用途配置 `REPEATABLE READ` 或 `READ COMMITTED`。Redis 使用可重连的共享连接句柄。[连接库](../../../backend/rust/crates/backend-infra/src/lib.rs)

使用隔离的开发 Compose 服务验证 MySQL 8.4 和 Redis 8。MySQL 使用新初始化账号验证 TLS，重启后再次连接成功，错误主机和错误 CA 均被拒绝。验证了 `BIGINT UNSIGNED` 最大值、十进制精度、毫秒时间、JSON、空值和更新行数。Redis 测试断开指定连接后确认自动重连，并通过 Lua 读写 Stream。运行真库用例时，从 `backend/rust/` 执行 `cargo test --locked -p backend-infra --test mysql_redis -- --ignored`，配置 `TEST_MYSQL_URL`、`TEST_MYSQL_CA`、`TEST_MYSQL_WRONG_HOST_URL`、`TEST_MYSQL_WRONG_CA` 和 `TEST_REDIS_URL`。[真库测试](../../../backend/rust/crates/backend-infra/tests/mysql_redis.rs)

### Rust Gateway 设备接入实施记录

独立 `gateway` 使用 `DATABASE_URL_GATEWAY`、`MYSQL_CA_PATH` 和 `REDIS_STREAM_URL`。`DC589_ADDR` 默认 `0.0.0.0:9100`，受控内网的 `GATEWAY_INTERNAL_ADDR` 默认 `127.0.0.1:8082`。HTTP 提供存活、就绪与连接指标。设备并发数由 `DEVICE_MAX_CONNECTIONS` 限制，注册必须匹配已启用的设备、厂商和 DC589 适配器。同一板号重新注册时替换旧连接，退出时保存会话审计。[进程入口](../../../backend/rust/apps/gateway/src/main.rs) · [设备会话](../../../backend/rust/apps/gateway/src/device.rs)

注册、心跳和校时通过真实 TCP 与 MySQL 验证。Go 和 Rust 模拟器均收到注册、校时及心跳应答。验收覆盖容量拒绝、坏帧断开、同板连接替换、60 秒与 15 秒周期切换，以及 Redis 停止时的就绪降级和恢复。事件与 Outbox 在同一事务写入，端口报告时间按新采样推进，保留充电占用。已迁移的测试库可用 `cargo test --locked -p gateway -- --ignored` 复跑真库用例，配置 `TEST_MYSQL_URL` 和 `TEST_MYSQL_CA`。[存储及测试](../../../backend/rust/apps/gateway/src/repo.rs)

### Gateway 设备 Outbox 发布实施记录

Gateway 每秒领取至多 100 条到期记录。MySQL 事务在 `READ COMMITTED` 下用 `FOR UPDATE SKIP LOCKED` 领取，按原有 `event_id`、`source` 和 `payload` 字段发布到 Redis。写入成功后记录发布时间，遇到超时或连接中断则持久化退避。Redis 已收到而 MySQL 未提交时，重试沿用同一 `event_id`，供下游去重。[发布任务](../../../backend/rust/apps/gateway/src/outbox.rs)

两个 Gateway 进程同时连入同一套真实 MySQL 和 Redis，核对同一心跳只有一条 Stream 记录及现有 Go 信封字段。Redis 停止期间，Gateway 仍可确认已入库的心跳。恢复 Redis 后，失败记录按原事件标识发布，数据库保留重试次数并清除上一次错误。

### Gateway 充电过程采样实施记录

A4 的实际计量在设备事件事务内关联到设备及端口的当前订单。仅记录匹配端口主键、已启动确认且确认时间早于或等于采样时间的读数。按现有单位写入时长、mWh 和 0.1 W，并保存同次心跳的信号、端口状态和传感器值。分片缺失的端口不会生成采样。[采样入库](../../../backend/rust/apps/gateway/src/repo/process.rs)

真实 TCP 测试核对了采样的订单归属、功率、温度、时间和电量转换。MySQL 测试覆盖重复入库、尚未确认、确认时间较晚、端口归属变化和缺失计量。

### Gateway 充电过程查询实施记录

`GET /api/v1/internal/charge-orders/{order_no}/process` 使用与 Go Central 相同的 `SERVICE_TOKEN`，按已有订单、设备、端口和采样 ID 筛选。保留原请求编号、错误信封、无数据分页语义、整数 ID 和可空传感器字段，返回现有 W 与 kWh 单位。[服务端鉴权](../../../backend/rust/apps/gateway/src/http_api.rs) · [接口](../../../backend/rust/apps/gateway/src/http_api/process.rs)

用真实 TCP 心跳生成数据后，通过 HTTP 验证服务令牌、输入错误、旧响应格式、分页游标、数值单位及订单归属筛选。

### Gateway 计量证据查询实施记录

单端口及批量接口复用服务令牌，按现有七天窗口及心跳事件 ID 查询计量证据。每个端口最多读取 10080 条，批量请求最多 20 项并按输入顺序返回。只输出目标端口计量，缺少读数的心跳仍在序列中，供自动停机逻辑中断连续窗口。[计量证据接口](../../../backend/rust/apps/gateway/src/http_api/evidence.rs)

真实 MySQL 和 HTTP 测试覆盖 Go 格式与 Rust 生成的心跳、同帧其他端口隔离、真实零功率与缺失读数、批量请求限制以及 10080 条分页续读。

### Gateway 充电曲线实施记录

充电曲线按订单、设备、端口和时间窗查询，支持原始点、最新点、15 分钟及小时分桶、历史摘要。桶内累计电量使用末笔读数，摘要保留 Go 的十进制字符串格式。最新曲线读库失败或无结果时，回退到同一订单两分钟内已提交的采样。[曲线接口](../../../backend/rust/apps/gateway/src/http_api/curve.rs) · [最近采样](../../../backend/rust/apps/gateway/src/repo/snapshots.rs)

真实 MySQL 和 HTTP 验证覆盖分桶、空传感器字段、末笔电量、订单匹配、摘要精度以及读库失败时的最新点回退。

### Gateway 扫码与设备摘要实施记录

扫码先解析端口二维码，再查询设备下的端口。扫码与设备摘要共用在线时间窗和端口可用性判定，仅空闲、在线且没有订单占用的端口计为可用。设备摘要保留空信号、空上报时间及未知端口读数，并区分协议状态与业务状态。[扫码与状态接口](../../../backend/rust/apps/gateway/src/http_api/status.rs)

真实 MySQL 和 HTTP 验证覆盖扫码优先级、厂商禁用、离线、订单占用、零状态、未知状态和批量设备限制。

### Gateway 会话维护实施记录

会话接口查询最后活动超过 15 分钟的未关闭记录，单次处理上限为 500 条。清理按自增 ID 和开始月份更新，提交前再次判断记录是否开放，避免覆盖并发正常结束。数据库记录的清理与实际 TCP 生命周期独立。[设备会话维护接口](../../../backend/rust/apps/gateway/src/http_api/sessions.rs)

真实 MySQL 和 HTTP 验证了跨分区相同自增 ID、并发清理只计一次、正常结束保留原原因，以及清理期间真实设备连接继续校时。

### Gateway 故障上报及同步实施记录

Gateway 接收 C0 后，将原始故障码、端口及报文写入设备事件和 Outbox，提交成功再发送 C1。连续收到相同故障时按接收时间分别登记。内部接口提供未处理告警、原始 JSON、处理标记及严格晚于故障水印的最新心跳。[故障接口](../../../backend/rust/apps/gateway/src/http_api/faults.rs)

真实 TCP、MySQL 和 HTTP 验证覆盖厂商扩展码、回显会话、连续同码故障、无后续心跳、严格比较故障水印和并发幂等标记。

### Gateway 启停回执实施记录

Gateway 在设备事件与 Outbox 事务内处理 B8 和 BA，按设备、端口及已登记的命令会话匹配。启动成功更新匹配订单的端口占用。用户停止确认更新独立停止命令，补偿停止确认仅释放对应订单的端口。无匹配回执保留为事件，重复回执沿用原事件键。[回执存储](../../../backend/rust/apps/gateway/src/repo/receipts.rs)

真实 TCP 与 MySQL 验证覆盖启动成功及拒绝、用户停机、补偿成功及拒绝、重复及迟到回执。发生换单冲突时，事务回滚且保留新订单占用。

### Gateway 结束上报及结算计量窗口实施记录

BB 结束报告校验 BCD 订单号、北京时间及计量字段，提交设备事件和 Outbox 后再发送 BC。重复报文沿用事件键，本地消费报告也保留。结算事件列表只读平台及在线卡结束事件，计量查询以启动确认时间、结束时间和结束事件 ID 限定心跳范围。[结束事件与计量接口](../../../backend/rust/apps/gateway/src/http_api/end_events.rs)

Go 字节夹具验证了跨午夜的时间和计量。真实 TCP、MySQL 和 HTTP 验证覆盖结束重放、消费类型筛选、结算证据边界和结算前的端口占用。

### Gateway 结算投递与端口释放实施记录

结束投递冻结保留首次请求及完整整数。重试可以重算计量分段，其他身份或金额字段变化返回冲突。端口释放锁定端口并检查当前订单，允许重放已释放结果。事件处理标记及对应的投递退避清理同事务提交。[结算投递接口](../../../backend/rust/apps/gateway/src/http_api/settlement.rs)

真实 MySQL 和并发 HTTP 测试覆盖首次冻结的主键冲突、无损大整数、金额冲突、换单保护、重复释放和处理标记幂等。

### Gateway 启动结果同步与投递退避实施记录

Gateway 提供启动结果列表、按订单查询及上报标记。首次投递和到期重试共同排序，保留空回执字段。启动和结束同步失败按类别退避，需核实的记录每小时重查。先锁源记录再更新退避，迟到失败不会恢复已经完成的投递。[启动结果及退避接口](../../../backend/rust/apps/gateway/src/http_api/sync.rs)

真实 MySQL 并发验证覆盖到期重试、上报幂等、指数退避、人工复核、待处理记录保留，以及完成标记与迟到失败竞争时清除退避。

### Gateway 已支付启动下发实施记录

Gateway 经 `CENTRAL_INTERNAL_URL` 和服务令牌复查订单授权，先保存端口占用、命令 UUID 及启动和补偿会话，再发送 B7。设备离线时命令保持待下发。重试核对原授权并复用命令。每台设备串行处理命令及端口释放，TCP 写队列有上限，发送结果未知时进入停止补偿。[启动命令](../../../backend/rust/apps/gateway/src/commands/start.rs) · [内部授权](../../../backend/rust/apps/gateway/src/central.rs) · [设备写队列](../../../backend/rust/apps/gateway/src/device/registry.rs)

用 HTTP 授权测试服务及真实 MySQL 验证拒绝授权、身份不符、离线恢复、并发启动与端口冲突。真实 Rust Simulator 收到 B7 并回报 B8。Go 字节夹具覆盖平台发出的 B7、B9。

### Gateway 用户停机及重发实施记录

首次停机核对 Central 用户授权及原启动命令、设备、端口和订单占用，提交停止命令后才发送 B9。重复停机沿用原命令及会话。每五秒扫描到期任务，在线及占用过滤位于批量限制前，发送前再次核对占用和重发时限。[用户停机](../../../backend/rust/apps/gateway/src/commands/stop.rs)

真实 MySQL 和 TCP 测试覆盖原用户校验、离线恢复、同会话重发和端口换单。使用授权测试服务和真实 Rust Simulator 验证了 B7/B8、B9/BA、BB/BC。

### Gateway 启动撤回与补偿实施记录

补偿请求核对订单和启动命令，待下发的启动直接撤回。已发送启动进入补偿停止状态，离线时保留原会话，下次恢复后重发。重试先处理启动补偿，再处理用户停机，发送前仍须匹配原订单的端口占用。[补偿命令](../../../backend/rust/apps/gateway/src/commands/compensation.rs)

真实 MySQL 和 TCP 验证覆盖待发撤回、离线恢复、失败后同会话重发、完成后的占用释放及换单保护。

### Gateway 厂商管理实施记录

厂商内部接口保留分页、状态、关键词、ID 范围、创建与更新。编码创建后固定，已有设备或历史设备引用时保护适配器和连接协议。厂商状态变更更新启用时间，历史适配器记录仍可读取及编辑其他公开字段。[厂商接口](../../../backend/rust/apps/gateway/src/http_api/vendors.rs)

真实 MySQL 和 HTTP 验证覆盖唯一键竞争、转义关键词、分页去重、启用时刻及历史设备引用。

### Gateway 设备批量开通实施记录

设备开通在同一事务登记厂商、首次请求、设备及全部端口。重试核对首次请求及已保存的归属，保留订单外的设备运行状态。厂商配置与设备开通在同一行上互斥，现有 DC589 上限仍为 20 端口。[批量开通接口](../../../backend/rust/apps/gateway/src/http_api/provision.rs)

真实 MySQL 和 HTTP 验证覆盖整批回滚、并发重放、最大无符号站点 ID、端口编号和二维码。通过 `performance_schema` 确认开通等待厂商锁，厂商禁用提交后开通被拒绝。

### Gateway 在线卡实施记录

Gateway 接收 B6 和 D0，为每次接收分配事件 UUID，并在设备事件、卡事件投递和 Outbox 同一个事务登记。投递接口保存首次回复，重试复用该回复。通过登记的设备连接发送 BD 或 D1，保持卡号、余额单位及原报文会话。[平台卡协议](../../../backend/rust/crates/protocol-dc589/src/platform/cards.rs) · [卡事件接口](../../../backend/rust/apps/gateway/src/http_api/cards.rs)

Go 字节夹具和真实 TCP、MySQL、HTTP 验证覆盖重复刷卡独立接收、无效零卡号、并发冻结、退避、回复续送及离线错误。

### Gateway 配置回执与分档上报实施记录

Gateway 保存 A3 远程控制结果、A7/C4/C6/E1 配置回执及 C2 分档上报。畸形配置回执仍保留原始报文和旧版诊断码，设备连接可继续使用。相同 C2 报文在不同接收时刻保留独立事件，沿用剩余时间以秒、功率以分瓦入库。[协议解析](../../../backend/rust/crates/protocol-dc589/src/platform/notices.rs)

Go 字节夹具、Rust 工作区测试和真实 TCP/MySQL 验证覆盖配置拒绝、畸形回执后的校时、C2 的两个独立事件及其 Outbox。

### Gateway 运维及混合栈联调记录

Gateway 启动时及每小时清理 30 天以前已完成或缺源的同步退避，单轮最多 500 条。事务先锁源记录，再重查退避更新时间。受服务令牌保护的诊断路由输出待确认启停命令和三个扫描任务的状态。真实 MySQL 验证覆盖完成、缺源、近期、在途记录及单轮上限，HTTP 验证覆盖鉴权和最早发送时间。[维护任务](../../../backend/rust/apps/gateway/src/ops.rs) · [数据清理](../../../backend/rust/apps/gateway/src/repo/sync_history.rs)

开发 Compose 的 Go Central、Rust Gateway 和 Rust Simulator 通过 S2、S5、S8。S2 预付 100 分、实收 2 分、退 98 分，七段计量均有功率。S5 零功率持续一分钟触发自动停机，实收零分并全额退款。S8 充电期间反复断线重连，订单持续充电直至用户主动停机并完成结算。上述场景使用模拟支付。

### Central 迁移命令实施记录

`central migrate --schema all` 默认处理开发环境的三个库，也支持指定一个库。`--schema unified` 保持旧入口的单库顺序，只在装配 Gateway SQL 时映射设备 Outbox 表名。迁移复用仓库的 Goose SQL、数据库环境变量和版本记录，要求使用 `MYSQL_CA_PATH` 验证 MySQL。新旧入口共享 MySQL 会话锁，Rust 在执行 DDL 前登记负版本，执行成功后才确认该版本。若中断，两个入口都会停止。先核对实际结构和备份，再决定恢复方式。[Rust 迁移命令](../../../backend/rust/apps/central/src/migrations.rs) · [Go 迁移入口](https://github.com/Yangshifu1024/WattHarbor/blob/a7a2ff87586ea47532cf71a06b65aef3961e5019/backend/cmd/migrate/main.go)

隔离 MySQL 8.4 验证了空库三库与单库、新旧双向接管、现有 Goose 备份恢复、并发互斥、证书错误、错库、无账本非空库和未知版本拒绝。Go 与 Rust 创建的单库对比列、注释及索引一致。用重复发票数据触发 DDL 失败后，两边均拒绝再次迁移，原数据保留。Central 的业务服务待迁移。

### Gateway 单库运行实施记录

独立 Gateway 沿用 `DATABASE_URL_GATEWAY`。启用 `APP_UNIFIED_DATABASE` 后，设备事件事务和 Redis 发布器共用 `gateway_event_outbox`。启动时核对数据库表布局，错误模式在绑定设备端口前退出。[Outbox 实现](../../../backend/rust/apps/gateway/src/outbox.rs)

在从 Go 备份恢复的 MySQL 单库上，使用无 DDL 权限的运行账号和 Rust Simulator 验证了注册、校时、心跳、设备事件发布及 Redis 临时拒绝后的重试。中央 Outbox 的待发布记录始终保持原状。三库开发模式的 MySQL 测试也通过。

### Central 用户会话实施记录

`central serve` 使用独立的公开和内网监听端口，通过 TLS 连接 Central MySQL，通过 Redis 保存会话。公开端口已接入用户登录、刷新、注销和个人资料。微信登录按固定 HTTPS 接口交换 code，开发模式保留 `dev:` 命名空间。开户与零余额钱包同事务保存，与 Go 共用 OpenID 加锁表和 Snowflake 状态。HS256、七天绝对会话期限、刷新摘要及历史注销沿用原契约。[Central 运行入口](../../../backend/rust/apps/central/src/server.rs) · [用户会话接口](../../../backend/rust/apps/central/src/user/mod.rs)

在同一真实 MySQL 和 Redis 上，Go 和 Rust 交叉校验 JWT、刷新和注销，并比对个人资料。并发新账号请求只创建一个用户和钱包，旧 Redis 整数用户 ID 在并发轮换后完整保留，唯一一次刷新成功且期限未延长。冻结、过期、无效签名和公开路由隔离均已验证。微信真实登录及其余业务接口待验收。

### Central 用户昵称实施记录

本人昵称接口保留严格 JSON 请求、64 个 Unicode 字符上限和去除首尾空白的规则。更新在启用用户行上加锁，与冻结操作串行。同值重复请求成功。Go/Rust 响应对比及真实 MySQL 锁等待验证通过，冻结先提交时，待写请求返回账号已冻结，原昵称保留。[昵称接口](../../../backend/rust/apps/central/src/user/nickname.rs)

### Central 手机号授权实施记录

本人绑定和解绑沿用大陆手机号格式、掩码及 SQL `NULL`。开发模式接受明文号码，微信模式只接受授权 code，并从渠道响应读取 `purePhoneNumber`。微信访问凭据在进程内复用，渠道拒绝旧凭据时要求重新授权。MySQL 唯一键仲裁并发绑定。[手机号接口](../../../backend/rust/apps/central/src/user/phone.rs) · [微信授权客户端](../../../backend/rust/apps/central/src/user/wechat.rs)

真实 MySQL 上通过 Go/Rust 竞争同号、重复绑定、掩码、解绑及重新归属测试。以本地渠道夹具验证了微信请求和响应字段、并发复用访问凭据及过期后停止重放。真实微信授权仍待验收。

### Central 后台登录实施记录

后台账号登录、登录二次验证、刷新、当前账号、注销和改密沿用 Go 的 JWT 与 Redis 格式。角色与权限实时读取，账号版本变化立即使旧会话失效。bcrypt 在有并发上限的阻塞任务中执行。登录失败、锁定及成功审计与账号状态同事务提交，TOTP 登录挑战仅在正确验证码下原子消费，并在 MySQL 持久保存验证码时间步。代理 IP 按 `ADMIN_TRUSTED_PROXIES` 校验。[后台认证接口](../../../backend/rust/apps/central/src/admin/mod.rs) · [认证事务](../../../backend/rust/apps/central/src/admin/repo.rs)

真实 MySQL 与 Redis 环境验证了 Go/Rust JWT 互认、旧整数会话与版本精度、轮换期限、72 字节密码双向校验、已用 TOTP 拒绝、连续失败锁定和过期恢复、来源限流及审计。

### Central 后台账号初始化实施记录

Central 启动时使用既有 `ADMIN_BOOTSTRAP_USER` 和 `ADMIN_BOOTSTRAP_PASSWORD`。在预置 `customer_admin` 角色上持有与 Go 相同的行锁，仅在没有未删除后台账号时写入首个账号和引导审计。隔离 MySQL 中观测到两个实例等待同一角色锁，解锁后只有一份账号及审计。重启时修改引导密码不会重置原凭据。[启动初始化](../../../backend/rust/apps/central/src/admin/repo.rs)

### Central 自主 MFA 实施记录

当前管理员可登记、确认和停用 MFA。Redis 租锁序列化同账号设置，待确认密钥绑定原会话及五分钟有效期。确认或停用同事务更新密钥、验证码时间步、认证版本和审计。确认后旧会话失效，已消费的时间步不能登录。敏感材料只在登记回执返回，进程退出时等待已受理操作收敛。[自主 MFA](../../../backend/rust/apps/central/src/admin/mfa_settings.rs)

真实 MySQL 和 Redis 验证了跨版本登记及确认、错会话和旧登记拒绝、租锁所有者保留、账号限流、停用、会话撤销及审计。

### Central 设备启停授权实施记录

Central 的内网接口使用与 Gateway 相同的 `SERVICE_TOKEN`。启动授权核对支付归属、足额到账、设备执行额度，并按原格式返回扫码或冻结在线卡资料。停机授权核对订单归属和成功回执，在订单锁内保存首次计费截止，重复请求保留原时刻与原因。[启动授权](../../../backend/rust/apps/central/src/charging/start.rs) · [停机授权](../../../backend/rust/apps/central/src/charging/stop.rs)

真实 MySQL 的 Go/Rust HTTP 对比覆盖部分支付、额度边界、无效卡号、余额上限、超出安全整数的用户 ID、错误用户和截止幂等。并发结算先提交时，等待的停机请求拒绝并保留原记录。三个 Rust 进程验证了已支付授权、B7/B8、带计费截止的 B9/BA 和结束帧。联调夹具按实际 B8 写入成功回执，Central 回执业务事务仍待迁移。

### Central 待起充分页实施记录

内网端点按订单主键升序返回最多 100 条待起充记录，要求订单、支付意图和足额到账的支付单归属一致。真实 MySQL 覆盖 100+1 分页、空数组、超出 JavaScript 安全整数的主键，以及未足额、已启动、软删除与错误归属过滤。游标错误及空页与 Go 响应一致。[分页查询](../../../backend/rust/apps/central/src/charging/start/repo.rs)

### Central 启动回执实施记录

Central 在 `READ COMMITTED` 下应用启动回执。成功回执确认刷卡起充、创建端口占用并更新订单。拒绝回执按支付归属执行余额退回或登记渠道退款。回执、订单、钱包及退款记录、审计事件和 Outbox 同事务提交，完整重放复用原结果。[回执事务](../../../backend/rust/apps/central/src/charging/start/result/repo.rs)

真实 MySQL 覆盖并发重放、UTC 毫秒时间、端口唯一冲突、余额已退部分、渠道待退款、资金锁隔离级别，以及 Outbox 写入失败后的原子回滚。三个 Rust 进程已用实际 B8 落库并转为充电，再执行带截止的停机和结束报文。此处由联调脚本转交设备回执，自动扫描和结束结算仍在迁移。

### Central 起充派发与回执扫描实施记录

配置 `GATEWAY_REMOTE_URL` 后，Central 每秒分页派发并读取 Gateway 的启动回执。业务事务提交后才标记回执。异常码进入核实，订单冲突且设备已启动时请求停止补偿。Central 就绪检查会反映扫描和 Gateway 状态。共享内网客户端固定服务源与令牌，禁用代理、重定向和传输层重试。[起充扫描](../../../backend/rust/apps/central/src/charging/start/automation.rs) · [内网客户端](../../../backend/rust/crates/backend-infra/src/service_client.rs)

隔离的三个 Rust 进程自动完成了起充和拒启，并通过标记失败后的 Central 重启重放、原退款号复用、异常回执分类及真实 B9/BA 补偿。Gateway 停止时 Central 就绪降级，Gateway 重启后恢复。结束回执和自动结算待接入同一同步流程。

### Central 结束回执实施记录

Central 复用启充业务的加锁顺序，核对成功的启动回执和端口归属。同一事务保存结束计量及原停止编号、结束订单、释放中央端口和卡会话、创建计费任务并写入事件 Outbox。精确重放复用原回执，保留无功率读数与明确 0 W 的区别。[结束事务](../../../backend/rust/apps/central/src/charging/end/repo.rs)

隔离的三个 Rust 进程生成真实 BB，联调脚本转交回执。真实 MySQL 覆盖四个并发请求仅一次提交、带时区重放、错误启动编号和计量冲突、其他端口占用保留，以及插入 Outbox 失败时订单、回执、占用和计费任务整体回滚。待接入结束自动同步和计费执行。

### Central 结束同步实施记录

Central 自动同步 Gateway 的平台及在线卡结束事件。采样范围为 B8 确认到 BB 入库，且样本编号不超过 BB 编号。分段由设备记录的累计时长和电量计算。超过原内网冻结上限时保留实测总量并清空分段，供需要分段的计费模式复核。Central 提交后才释放原订单的 Gateway 端口，并在释放确认后标记事件。[结束投递](../../../backend/rust/apps/central/src/charging/end/delivery.rs) · [分段计量](../../../backend/rust/apps/central/src/charging/end/segments.rs)

三个 Rust 进程自动完成从起充到结束。模拟器从 150 W 调至 250 W，实际 A4 形成连续分段，与 BB 电量一致。阻断释放后重启 Central 并让计量读取返回空页，仍用首次冻结的分段完成释放。随后阻断标记，验证端口已经释放、事件保持待处理、恢复后重放最终标记，且只创建一条计费任务。计费任务执行仍待接入。

### Central 费用计算实施记录

Central 按订单冻结的金额、时长或电量套餐计算费用。金额套餐沿用北京时间费率、功率档、整场完整分钟、分项四舍五入和预付上限。计费同时读取首个截止点、在线卡累计购买、人工定价和批准的修正分段。计算、来源回执和待入账投递同事务保存，计量不足按任务代际转人工。[计费调度](../../../backend/rust/apps/central/src/charging/billing.rs) · [定价](../../../backend/rust/apps/central/src/charging/pricing.rs)

真实 MySQL 下两个 Rust Central 并发得到十份唯一结果，覆盖三种金额计费算法、时长、电量、在线卡累计、预算冻结和人工修正。缺分段进入核实，重复计算号触发整体回滚并可按原编号重试。原 Go 计费代码可复用这十份计算凭证，三项金额逐笔一致。入账、退款及账单发放待接入。

### Central 费用入账实施记录

Central 核对冻结的价格、计量及计算号，再原子保存入账回执、订单费用、计费通知、活动发券和退款差额。钱包按原余额流水号入账，同时保留冻结余额。微信差额扣除已退和在途退款后登记待执行单，沿用原退款号及事件编号。Rust 进程扫描和原内网调度路径共用同一事务。[入账事务](../../../backend/rust/apps/central/src/charging/billing/delivery.rs) · [活动发券](../../../backend/rust/apps/central/src/marketing.rs)

两个 Rust Central 在隔离 MySQL 上并发入账，验证余额退回 163 分、微信差额 118 分待处理、门槛及节日券限额，以及费用展示开关。注入结算 Outbox 冲突后，费用、退款、钱包及发券整体回滚。恢复后重试，并重放已经入账但投递标记未保存的费用，确认账本和活动券只写入一次。账单生成和退款渠道执行仍待接入。

### Central 账单生成实施记录

Central 根据已入账且总额为正的费用回执生成账单，以同一订单编号派生稳定账单号。补发扫描沿用原 UTC 账单月份与已确认的支付、退款、计量，账单及签发事件同事务提交。[账单恢复](../../../backend/rust/apps/central/src/charging/billing/bill.rs)

两个 Rust Central 并发补齐四份独立账单，各只有一次签发。没有支付记录和签发事件冲突时保留补发任务，恢复后只写账单及事件。验收覆盖跨 UTC 月份、已确认退款、资金缺口、零费用和无效费用回执。公开账单查询和渠道退款执行仍待迁移。

### Central 渠道退款执行实施记录

Central 领取已批准的退款，保存原退款号及退避后才访问渠道。先查询原单，明确缺单时核对费用回执再创建。已验证的成功回执才能更新支付累计退款、订单、钱包及成功 Outbox。渠道异常保持资金预占，确认关闭才释放。沿用 `PAYMENT_MODE=disabled` 和 `PAYMENT_MODE=simulation`，模拟退款核对预支付渠道及 `SIM` 交易号。[退款调度](../../../backend/rust/apps/central/src/refunds.rs) · [退款事务](../../../backend/rust/apps/central/src/refunds/repo.rs)

真实 MySQL 上两个 Rust Central 并发验证了拒启全额退款、已结束订单差额退款、钱包预占扣减、费用闸门、模拟渠道隔离及 Outbox 冲突下的回执回滚。补齐费用或恢复数据库后保留原退款号重放，钱包只有一次出账。此轮覆盖模拟渠道，微信直连仍待接入。

### Central 微信退款渠道实施记录

Central 在 `PAYMENT_MODE=wechat_direct` 下沿用现有商户号、证书序列号、APIv3 密钥和私钥配置。退款访问固定微信 HTTPS 源，按 API v3 签名原始请求，下载并解密有效平台证书，按原始响应验签。查询明确缺单才进入创建流程，金额或币种不一致不入账。[微信渠道](../../../backend/rust/apps/central/src/payment_channel/wechat.rs)

签名 HTTPS 夹具独立验证商户签名、查询缺单、同号创建、平台证书轮换及异常状态。篡改响应、缺失或重复签名头、过期签名及非人民币金额均拒绝。可用安装了 `cryptography` 的 Python 3 执行 `cargo test --locked -p central signed_refund_transport -- --ignored`。真实商户环境仍待验收，微信预支付与付款通知也在迁移中。[HTTPS 夹具](../../../backend/rust/apps/central/tests/fixtures/wechat_refund.py)

### Central 付款成功回调实施记录

微信付款通知按原始报文验签并使用 APIv3 解密，核对商户、应用、JSAPI 状态、币种和交易身份。模拟确认沿用用户及内网两个入口，与微信共用到账事务。Central 保存原交易摘要、支付状态、充电订单、价格快照、券核销及 Outbox。迟到付款保留原单号并登记原路退款，钱包充值写入余额流水及首充活动。[到账入口](../../../backend/rust/apps/central/src/payments.rs) · [到账事务](../../../backend/rust/apps/central/src/payments/repo.rs)

签名 HTTPS 夹具覆盖签名、解密和商户身份错误。实际 Rust 模拟支付确认触发 B8 和 BB、计费及原路退款，原 Go 回调可在同一数据上重放。真实 MySQL 验证了两实例并发回执、资金及券核销故障回滚、迟到付款退款、首充入账、冻结金额保留和真实渠道参数隔离。支付意图创建和预支付尚待迁移，微信真实商户仍待验收。

### Central 充值申请与预支付实施记录

Central 在用户和钱包锁内创建充值申请，沿用 Go 的数据库 Snowflake 序列分配商户单号。事务提交后，模拟或微信渠道以原单号请求预支付。渠道参数按支付主键冻结，后续请求复用同一份参数。微信 JSAPI 响应验签后再生成小程序支付签名。[充值申请](../../../backend/rust/apps/central/src/payments/recharge.rs) · [预支付参数](../../../backend/rust/apps/central/src/payments/prepay.rs)

两实例并发验证了同一请求仅保留一笔支付和预支付、跨用户或金额冲突、冻结钱包和逐字段校验。渠道关闭时申请仍可保存，恢复后按原号准备并完成到账。Go 复用了 Rust 保存的原单号和预支付参数。隔离的签名 HTTPS 夹具核对商户签名与小程序签名，真实商户及充电扫码下单仍待验收。

### Central 扫码发现实施记录

Central 接收原匿名扫码解析及端口查询，支持裸码或含唯一 `code` 的 HTTPS 二维码。链接只用来读取编码，设备数据经内网 Gateway 查询。Central 按自己的设备运营状态限制可用性，保留在线和端口物理状态。[扫码发现](../../../backend/rust/apps/central/src/discovery.rs)

实际 DC589 模拟设备验证了设备码、端口码、HTTPS 查询、异常 URL、缺失设备和运营故障。故障设备仍报告物理在线和空闲，端口变为不可用。原 Go 发现服务从同一 Rust Gateway 和 MySQL 读取时，返回数据与 Rust Central 一致。

### Central 扫码报价实施记录

Central 根据端口所属站点读取生效的完整计价方案。设备专属规则优先生效，没有有效覆盖时读取站点规则。报价沿用套餐编号、展示和满充自停策略，由 Central 核对设备协议支持范围。[扫码报价](../../../backend/rust/apps/central/src/charging/pricing/catalogue.rs)

实际 DC589 模拟设备、Rust Gateway 和隔离 MySQL 上验证了时长、电量和金额套餐，覆盖超过 JavaScript 安全整数范围的套餐编号、已过期和未来生效的规则、异常计价配置、协议不支持和运营停用。Go 和 Rust 对同一发布方案的三种报价逐字段一致。

### Central 扫码下单实施记录

登录用户以原客户端请求号、端口和套餐下单。Central 先恢复已保存的请求，再为新请求读取设备与定价。支付记录和五分钟端口预占同事务提交。完整方案、套餐、预计金额和设备执行量随申请冻结，提交后以原商户号准备预支付，到账时才创建充电订单。[扫码下单](../../../backend/rust/apps/central/src/payments/checkout.rs)

隔离 MySQL 上两个 Rust Central 并发处理八次相同请求，仅保存一笔支付和一份预支付。测试覆盖另一个用户争用端口、过期释放、拒绝客户端金额及券，以及设备停用、规则下架、Gateway 下线后的原单恢复。Go 生成的三种计价快照与 Rust 逐字段一致，Go 可从 Rust 数据恢复原商户号和预支付参数。真实 DC589 模拟设备完成扫码至 B8 起充和 BB 结算，预付 500 分、计费 5 分、生成一份账单并在模拟渠道退回 495 分。

### Central 用户停机实施记录

Central 校验用户令牌、会话和账号，向 Gateway 传递同一订单及认证用户。Gateway 核对授权并登记命令，只有符合契约的 HTTP 202 回执才向用户返回受理状态。设备执行由后续回执确认。[客户端入口](../../../backend/rust/apps/central/src/user/stop.rs) · [内部客户端](../../../backend/rust/apps/central/src/charging/stop/client.rs)

隔离 MySQL、Redis 和实际 DC589 模拟设备验证了四路并发停机共用一条命令及一个计费截止点。未登录、会话注销和跨用户请求被拒绝。真实设备回执触发原退款和账单，Gateway 下线及错误回执沿用公开状态码。HTTP 夹具覆盖丢失业务码、缺少命令、超长回执及提前声称已停止。

### Central 用户订单列表实施记录

进行中订单按当前用户查找最新已支付或充电中的订单。历史列表沿用按状态筛选和订单主键倒序分页，计费金额批量从回执回填。回执未保存或无法解码时金额为空，已确认的零金额仍返回零。[用户订单](../../../backend/rust/apps/central/src/user/orders.rs)

隔离 MySQL 和 Redis 验证了用户隔离、软删除、分页边界、原毫秒时间及定点电量字符串。Go 与 Rust 的进行中结果和两页历史逐字段一致。由真实 DC589 模拟设备完成的历史订单读取到已确认的 5 分费用。

### Central 用户订单详情实施记录

Central 按当前用户读取订单详情和归属支付，组合确认费用、冻结方案、计费任务和首次截止点，同时展示有序的刷卡记录及退款。资费和规则说明沿用下单时的开关与价格。[订单详情](../../../backend/rust/apps/central/src/user/order_detail.rs) · [资费展示](../../../backend/rust/apps/central/src/charging/pricing/presentation.rs)

Go 与 Rust 对隔离 MySQL 的四类详情逐字段一致。覆盖实际 DC589 结算和部分退款、待起充空数据、缺套餐的冻结方案、已确认零费及资金缺口、刷卡记录和分时功率资费。跨用户读取与缺失订单使用相同响应。

### Central 用户充电曲线实施记录

Central 校验订单归属及起止时间，通过 Gateway 查询已授权设备、端口和订单的曲线。实时曲线沿用 30 分钟、2 小时和 24 小时窗口，历史曲线支持自动、15 分钟和小时粒度。已确认电量在历史摘要中保留为定点字符串。[用户曲线](../../../backend/rust/apps/central/src/user/order_curve.rs)

从实际 DC589 模拟设备保存的采样验证了实时曲线、三种历史粒度、空数组、零值与空观测字段，以及超长时间窗和点数限制。Go 与 Rust 读取同一 Gateway 的结果一致。Gateway 下线时两个公开接口返回各自的依赖故障提示。

### Central 用户充电状态快照实施记录

Central 保留已确认费用和冻结方案，按原五秒间隔提示轮询。充电中的订单读取 Gateway 最近两分钟观测及有界心跳证据，展示最新读数和按冻结套餐计算的预估费用。短时功率补齐仅用于展示，与结算共用计价规则。[状态快照](../../../backend/rust/apps/central/src/user/order_snapshot.rs) · [实时估算](../../../backend/rust/apps/central/src/charging/live.rs)

实际 DC589 充电显示 5 分估价，结束后才保存 5 分确认费用，账单和 495 分退款保持原流程。Go 与 Rust 对在充、待起充、已结束及短时功率断点的快照结果一致。HTTP 夹具验证了有效零值、累计刷卡、精度不足、分页未完成、超范围读数和故障时保留数据库确认数据。

### Central 用户钱包查询实施记录

余额、收支流水、充值和退款列表按已认证用户读取。余额保留已冻结金额，续付资格以原支付单状态与截止时间决定。退款列表批量汇总渠道分笔、冻结和审核，只将渠道确认计入已退金额。[钱包查询](../../../backend/rust/apps/central/src/user/wallet_view.rs) · [退款进度](../../../backend/rust/apps/central/src/user/wallet_view/refunds.rs)

隔离 MySQL 和 Redis 上验证了实际模拟充值到账、空账户、冻结额、预支付过期、跨用户隔离与分页。Go 与 Rust 的余额、流水、充值和退款结果逐字段一致。退款列表覆盖待处理、渠道处理中、需核实、已成功、待人工审核和已拒绝六种状态。

### Central 钱包退款申请实施记录

Central 锁定钱包后按原充值主键顺序分摊退款，扣除已退及在途额度，并沿用由申请号和充值单派生的退款编号。钱包预占、分摊、退款单和幂等回执在同一事务提交。五分钟内第三笔申请进入人工审核，同事务保留冻结记录及钱包状态。[退款申请](../../../backend/rust/apps/central/src/wallet/refund.rs)

两个 Rust Central 在隔离 MySQL 验证了八路同请求并发、不同申请对余额的竞争、已退和在途金额、频次冻结，以及第二笔来源插入失败后的完整回滚。重试沿用同一退款号，模拟渠道确认后六笔流水分别只出账一次，原冻结及待审核状态仍可查询。Go 读取相同数据可重放三份 Rust 申请回执。

### Central 钱包风控审核实施记录

后台实时核验审核和解冻权限。批准审核时从原充值拆单并预占钱包，驳回时保存结论。解冻只解除本次频次冻结，剩余冻结或账号停用仍限制钱包。审核、资金预占、回执和审计各自随业务事务提交。[后台入口](../../../backend/rust/apps/central/src/admin/wallet_risk.rs) · [风控事务](../../../backend/rust/apps/central/src/wallet/risk.rs)

隔离 MySQL、Redis 上验证了财务与客服的角色限制、权限即时撤销、四路并发审核和解冻、审计写入失败后的资金回滚，以及其他冻结保留。Go 可以重放 Rust 的审核与解冻回执，审计各一份。

### Central 业务 Outbox 发布实施记录

Central 配置 `REDIS_STREAM_URL` 后接管业务发布。会话继续使用 `REDIS_CACHE_URL`。发布器以 `user` 和 `admin` 来源分别领取原用户队列和后台队列，Gateway 共用发布事务并保留 `gateway` 来源。Redis 已接收但 MySQL 标记未提交时，下一次仍发送原事件编号。[发布事务](../../../backend/rust/crates/backend-infra/src/outbox.rs) · [Central 启动配置](../../../backend/rust/apps/central/src/server.rs)

三库和单库的真实 MySQL、Redis 联调均覆盖两实例并发、跳过锁定行、排程、错误类型退避、数据库未确认时的重复事件和进程重启。实际 DC589 模拟设备保留独立设备来源。Redis 断线时就绪降级，恢复后后台事件按原编号继续发布。停用 Rust 后，Go 在同一数据库和 Stream 继续发布两类业务事件。

### Central 自动停机与时限实施记录

Central 每十秒扫描充电中的订单。已冻结的订单直接重试停机，已到期的订单直接进入截止事务。其余订单按单个端口分页读取完整心跳。批量证据接口的可选字段 `page_size` 表示每个端口每页的行数，可取 1 至 10,080，默认 10,080。自动停机每次请求一个端口、每页 4,032 行。一笔订单取证失败后继续扫描其他订单，后台扫描超时后从上次处理的订单 ID 之后继续，到末尾再回到起点。隔离 MySQL 回归确认，第一笔订单取证失败时，后续两笔订单分别按购买时长和跨页连续零功率写入截止点，并获得 Gateway 夹具的停机受理回执。[故障隔离与分页回归测试](../../../backend/rust/apps/central/src/charging/stop/auto/integration.rs)

时长用尽、金额套餐达到最长时限或有效心跳覆盖连续一分钟零功率时，首写计费截止点再向 Gateway 请求停机。在线卡在冻结前按卡、订单的锁序重读累计购买。已冻结订单优先用原截止点恢复停机。[自动扫描](../../../backend/rust/apps/central/src/charging/stop/auto.rs) · [截止事务](../../../backend/rust/apps/central/src/charging/stop/repo.rs)

实际 DC589 模拟设备拔枪后，连续一分钟零功率才触发一条停机命令和 B9、BA、BB 回执。90 分钟套餐按完整使用分钟计费 5 分，模拟渠道退回 495 分。隔离数据库和 Gateway 夹具覆盖分页零功率、错误游标、时限、并发续购、Gateway 拒绝后的原截止恢复。用户状态快照兼容性也已复测。

### Central 金额预算停机实施记录

Central 以最后一条有效设备心跳为金额预算截止点，从冻结套餐和实测功率或电量计算费用。跨费率时段缺边界读数时按最低可证费用判断预算耗尽。停机事务只保存可确定的电费及服务费分项，存在费用不确定性时交由原结算流程处理。[预算计算](../../../backend/rust/apps/central/src/charging/pricing/budget.rs) · [计量证据](../../../backend/rust/apps/central/src/charging/end/segments.rs)

实际 DC589 模拟设备在 2 分预算用尽时只停机一次，冻结 1 分电费和 1 分服务费，生成一份费用及账单。真实 MySQL 与 Gateway 夹具覆盖读数过期、缺功率、费率跨段及非单调功率阶梯，避免按不确定的费用提前停机或入账。

### Central 用户在线卡及设备余额实施记录

用户可以查询、挂失和解绑自己的在线卡。状态和用户审计在同一事务提交，保留已有支付与余额。内部余额接口沿用服务令牌，按启用的卡、用户及钱包计算可用分值，兼容原 19 位卡号。[用户在线卡](../../../backend/rust/apps/central/src/user/cards.rs) · [卡状态与余额](../../../backend/rust/apps/central/src/card.rs)

隔离 MySQL 和 Redis 上验证了跨用户隔离、有效零余额、冻结资金、审计写入故障完整回滚，以及两实例四路并发解绑只有一份成功回执和审计。Go 与 Rust 的用户卡列表、无效卡和有效零余额结果一致。

### Central 后台在线卡管理实施记录

后台按实时权限查询、绑定和调整在线卡状态。首次绑定通过卡号唯一键占行；同一用户重放返回原 ID，原用户解绑后才可换绑。人工核验依据随卡状态提交，19 位卡号和超过 JavaScript 安全整数的用户 ID 保留完整精度。[后台在线卡](../../../backend/rust/apps/central/src/admin/online_cards.rs) · [绑定事务](../../../backend/rust/apps/central/src/card/management.rs)

隔离 MySQL 和 Redis 验证了两实例八路同用户绑定、两用户争抢、权限即时撤销、状态回滚、首次绑定回滚及换绑。Go 可从同一库重放 Rust 的绑定，保留原 ID、归属冲突和五条审计。

### Central 刷卡首购与续购实施记录

内部刷卡接口按原卡号、端口和事件号重放已保存订单。首购同事务生成余额支付、待起充订单、冻结方案、钱包扣款和卡凭据。续购锁定卡、钱包、会话及订单，使用原套餐和累计上限，拒绝已过时限或已冻结截止的订单。扫码与刷卡共用端口占用口径。[刷卡接口](../../../backend/rust/apps/central/src/card/swipe.rs) · [扣款事务](../../../backend/rust/apps/central/src/card/swipe/repo.rs)

隔离 MySQL、Redis 与实际 DC589 模拟设备验证了八路跨实例首购和续购重放、原价续购、累计 120 分钟、两笔扣款、钱包冻结额、并发扫码占用及操作记录写入失败后的回滚。设备 B8 确认原卡号和扣款后余额，B9、BA、BB 完成停机，未满首分钟退回 200 分。Go 逐字段恢复原操作和冻结方案。

### Central 原生在线卡事件投递实施记录

Central 从 Gateway 的持久队列处理 B6 刷卡和 D0 余额查询。首次决定保存在 Gateway，设备断线或进程重启后继续发送原 BD 或 D1 内容。已受理的 B6 进入既有 B7/B8 启动流程，余额不足和无效卡使用各自的拒绝标记。[卡事件投递](../../../backend/rust/apps/central/src/card/swipe/delivery.rs) · [Gateway 卡回包](../../../backend/rust/apps/gateway/src/http_api/cards.rs)

真实 MySQL、Redis 和 DC589 模拟设备通过了余额上限、设备断开后重试、Central 重启后重发冻结余额，以及贴卡重复触发只产生一笔扣款。移卡后续购成功，停止后结算 2 分并退回 238 分，冻结额保持原值。设备拒绝起充时只退回该次 120 分并释放卡会话。

### Central 用户账单实施记录

列表和详情按当前用户读取已确认费用，保留历史空字段、账单编号和原计费日期。并发标为已读使用账单所在月份的唯一键，重试沿用首次阅读时间。[用户账单](../../../backend/rust/apps/central/src/user/bills.rs)

实际 DC589 账单和历史账单通过了分页、跨用户隔离、大整数编号、八路并发标记及写入故障回滚。Go 与 Rust 读取相同的账单详情、已读状态和分页结果。

### Central 用户发票申请实施记录

发票申请锁定本人订单，从已确认计费回执读取金额。保留原 UUID 派生发票号和同内容重放响应，订单唯一键防止一个订单生成多份发票。列表显示当前和历史申请及可空字段。[用户发票](../../../backend/rust/apps/central/src/user/invoice.rs)

实际 DC589 账单申请金额为 2 分。隔离 MySQL 和 Redis 验证八路并发重放、不同请求号争抢、跨用户隔离、零费用、未计费和故障回滚。Go 可从 Rust 写入的数据库恢复相同的申请回执和发票分页。

### Central 后台发票审核实施记录

后台分别展示申请单与审核队列状态。通过须两名不同的客户财务使用相同发票链接，二审重新读取首审人的权限。驳回可在首审前后处理，审核结果和变更前后快照在一个事务提交。[发票队列](../../../backend/rust/apps/central/src/admin/invoices.rs) · [双审事务](../../../backend/rust/apps/central/src/admin/invoices/review.rs)

真实 MySQL 和 Redis 验证双实例并发提交、角色撤销、链接校验、两次审计写入故障回滚及用户可见开票状态。Go 读取 Rust 写入的审核列表逐字段一致，钱包风控审计也已复测。

### Central 用户优惠券查询实施记录

可用列表只读取本人已持有、未用且未过期的券。持有列表沿用模板过滤、排序和分页，以同一时点推导到期状态与可用性，并保留历史金额、百分比和免费时长券的空字段。[用户优惠券](../../../backend/rust/apps/central/src/user/coupons.rs)

真实 MySQL 与 Redis 验证了百分比两位精度、已用和到期状态、停用及删除模板、跨用户隔离及分页。Go 与 Rust 对可用、持有、仅可用及已到期查询结果一致。

### Central 公告发布与公开查询实施记录

公告发布在管理账号和当前权限锁内保存内容及审计。后台保留历史公告、范围与空目标，公开列表按现有候选分页和生效时间展示全局公告。[发布入口](../../../backend/rust/apps/central/src/admin/announcements.rs) · [公告读取](../../../backend/rust/apps/central/src/announcements.rs)

隔离 MySQL 和 Redis 验证了发布校验、带时区生效时间、审计故障回滚、权限在等待行锁期间撤销及公开范围。Go 与 Rust 的后台和公开公告结果逐字段一致。

### Central 公开站点查询实施记录

附近站点沿用原公里距离、排序和分页。详情保留十进制站点编号、坐标和可见公告。设备摘要按批读取 Gateway，中央停用只把已知可用端口置零，未上报的计数保留为空。[公开站点](../../../backend/rust/apps/central/src/stations.rs) · [设备摘要](../../../backend/rust/apps/central/src/stations/runtime.rs)

真实 MySQL、Gateway 和 DC589 模拟设备验证了距离、站点范围、公告匹配、四个在线端口及缺少 Gateway 时的降级。Go 与 Rust 的响应逐字段一致。Gateway 夹具覆盖旧响应缺计数、重复与意外设备、空端口及五秒总超时。

### Central 订单评价与后台处理实施记录

用户可按订单号或主键提交已完成订单的评价。订单行锁确保同单只保存一份，附件沿用 HTTPS 校验。后台可按状态读取、回复和关闭评价，回复与审计同事务，重复关闭复用原状态和回复。[评价用例](../../../backend/rust/apps/central/src/feedback.rs) · [后台评价](../../../backend/rust/apps/central/src/admin/feedback.rs)

实际 DC589 订单和历史夹具验证跨用户隔离、双实例八路提交、并发后台回复、幂等关闭及审计故障回滚。Go 逐字段读取 Rust 评价及处理状态，并在同订单上拒绝重复评价。

### Central 用户报修与处理进度实施记录

报修及首条可见事件同事务保存，沿用原报告来源和未知设备编号。列表与进度按用户归属读取，只返回用户可见事件，保留历史报告的大整数编号和空字段。[用户报修](../../../backend/rust/apps/central/src/user/faults.rs) · [报修事务](../../../backend/rust/apps/central/src/faults.rs)

真实 MySQL 与 Redis 验证未知设备报修、首条事件写入失败回滚、内部处理备注隐藏、归属隔离和历史数据。Go 与 Rust 的报修详情和可见事件逐字段一致。

### Central 后台报修处理实施记录

后台列表按账号站点与厂商范围的交集读取。工单可指派或转派给具备当前权限且范围匹配的处理人，由该处理人依次修复、关闭。状态、事件和审计同事务保存，同状态重放保留原处理时间。[后台报修](../../../backend/rust/apps/central/src/admin/faults.rs) · [流转事务](../../../backend/rust/apps/central/src/faults/management.rs) · [数据范围](../../../backend/rust/apps/central/src/scope.rs)

真实 MySQL 与 Redis 验证八路并发指派、等待工单锁期间撤销处理权限、转派、顺序流转、审计故障回滚及两类历史可见性。Go 和 Rust 的受限工单与完整处理历史逐字段一致。

### Central 后台角色权限实施记录

后台角色列表保留使用人数，权限字典过滤退役条目。管理事务在取得客户管理员角色锁后核对操作者的当前权限，可创建、更新和软删除自定义角色。内置角色保留原权限，正在使用或被现有账号引用的角色不能删除。角色、权限关系及审计同事务保存。[角色 API](../../../backend/rust/apps/central/src/admin/roles.rs) · [角色事务](../../../backend/rust/apps/central/src/admin/roles/repo.rs)

真实 MySQL 与 Redis 验证并发创建、禁止越权授予、内置角色保护、删除后复用编码、等待锁期间撤权和三类写入的审计回滚。Go 和 Rust 的角色列表及权限字典逐字段一致。

### Central 后台账号管理实施记录

后台账号支持分页查询、创建、修改、软删除、解锁、重置口令及管理目标账号的 MFA。使用原角色集合锁控制并发分配和最后一名有效客户管理员的保护。敏感变更递增认证版本，旧访问和刷新凭据失效。MFA 登记和登录共享密钥代际及已消费时间步，审计只保存业务资料与认证状态。[账号管理 API](../../../backend/rust/apps/central/src/admin/accounts.rs) · [账号事务](../../../backend/rust/apps/central/src/admin/accounts/repo.rs)

同一 MySQL 与 Redis 上的两个 Rust 实例验证了并发创建、越权分配、并发移除客户管理员、改派或重置后的会话失效、MFA 确认与登录间的验证码重放保护，以及五类审计写入失败时的回滚。Go 和 Rust 的状态筛选、通配符转义和历史大整数账号分页逐字段一致。

### Central 后台终端用户查询实施记录

后台列表按当前权限提供全局查询，沿用完整手机号精确搜索、片段匹配和批量钱包与订单统计。档案保留最近二十笔订单及优惠券和报修计数。充值页将查询限制在路径用户所属的充值支付单，保留待支付、已到账及成功退款金额。[后台用户 API](../../../backend/rust/apps/central/src/admin/users.rs) · [用户查询](../../../backend/rust/apps/central/src/admin/users/repo.rs)

真实 MySQL 与 Redis 上验证了冻结用户、已删除记录、手机号精确匹配、近期订单截断、实际模拟到账、退款金额投影和跨用户充值隔离。Go 与 Rust 的用户列表、档案、历史 DC589 订单和充值分页逐字段一致。

### Central 后台支付单查询实施记录

支付单按单号、用途、方式、金额状态和创建时间分页。沿用已到账和成功退款金额派生展示状态，保留独立处理状态。充电支付只关联同一付款人未删除的最新充电单，终端用户充值页复用支付查询并固定付款人和充值用途。[支付单 API](../../../backend/rust/apps/central/src/admin/payment_orders.rs) · [支付查询](../../../backend/rust/apps/central/src/payments/view.rs)

真实 MySQL 与 Redis 验证状态独立筛选、相同时刻的分页顺序、跨用户和已删除关联排除、UTC 上下界、越界拒绝与充值页回归。Go 和 Rust 的支付结果、带时区及纳秒部分的时间边界逐字段一致。

### Central 后台订单时间线与计量过程实施记录

后台按当前订单读取权限查询时间线。计量过程请求使用持久订单的业务编号、设备与端口身份，按采样主键分页读取 Gateway。接口保留整数精度、空扩展字段、已上报零值和空末页游标。[后台订单事件](../../../backend/rust/apps/central/src/admin/order_events.rs)

实际 Rust Gateway 的 DC589 订单六条心跳采样与六条时间线均与 Go 逐字段一致。验证了逐页读取、无记录订单、客户端附加身份字段隔离，以及依赖超时、缺失游标、错误游标和畸形采样拒绝。

### Central 后台订单列表与详情实施记录

后台支持独立的订单、业务、支付和启动来源条件，按实际起充时间筛选，未起充时查询创建时间。列表批量恢复冻结的方案和套餐名称，详情保留冻结规则与卡累计购买。仅具备申请权限的当前操作者可见退款入口所需的身份字段。实时估费复用用户侧计量投影，最多每批取二十笔订单的证据。[后台订单 API](../../../backend/rust/apps/central/src/admin/orders.rs) · [实时估费](../../../backend/rust/apps/central/src/charging/live.rs)

Go 与 Rust 的真实 DC589 已结算订单、历史快照与闭区间筛选逐字段一致。23 笔充电中订单验证了批次失败隔离、缺少快照与计量未完整时的提示。全新三库验证了用户快照、扫码支付、并发停机和实际 DC589 结束后的 5 分计费、495 分退款。

### Central 后台人工退款实施记录

后台按订单或全局队列读取退款，申请复用原请求号和支付行锁，核对费用回执和退款预占。审批校验首次签名的当前有效性、两位客户财务人员的身份和原退款金额快照。审批、拒绝及重试均与审计一起提交。Central 可在无 Gateway 配置时恢复已批准的渠道退款。[退款 API](../../../backend/rust/apps/central/src/admin/refunds.rs) · [退款审核事务](../../../backend/rust/apps/central/src/refunds/repo/management.rs)

真实 MySQL 和 Redis 验证八路申请仅保存一个退款和一条申请审计、费用闸门、已批准退款重试、撤销首审权限、审核期间金额变更及审计失败回滚。无 Gateway 的 Central 将实际 DC589 已结算模拟支付额外退款 3 分，累计退款从 495 分变为 498 分，仅写入一份成功回执。Go 重放原申请复用 Rust 退款号，订单退款和审核队列逐字段一致。

### Central 计量复核与人工金额实施记录

计量提案保存修正前后的冻结规则和实测数据，第二次复核只接受分段修正。缺少截止读数时可登记受原套餐金额约束的最终费用。两类请求均沿用计费任务锁和原幂等号，批准或定额增加任务代际，计费、账单及退款差额由 Central 独立处理。[计量复核 API](../../../backend/rust/apps/central/src/admin/meter_reviews.rs) · [复核事务](../../../backend/rust/apps/central/src/charging/billing/management.rs)

真实 MySQL 双实例验证自动计费转人工、八路重复提案和定额、首审撤权、修正快照不一致和审计失败回滚。无 Gateway 的 Central 生成唯一回执和账单，人工金额为电费 11 分加服务费 7 分。Go 与 Rust 的队列逐字段一致，Go 可重放 Rust 提案和定额，Rust 可批准 Go 提案并完成唯一结算。

### Central 后台审计查询实施记录

审计分页按模块、动作、目标、操作人和时间范围组合过滤，沿用全局 `audit.read` 权限。操作人输入转义通配符，快照继续返回数据库原文，区分 SQL `NULL` 与文本 `null`。[后台审计 API](../../../backend/rust/apps/central/src/admin/audit_log.rs)

真实 MySQL 和 Redis 验证权限、上下界、反向时间返回空页、同一时刻的排序及大整数精度。Go 与 Rust 对历史空字段、实际业务审计和快照文本的查询结果逐字段一致。

### Central 运行诊断实施记录

受 `audit.read` 保护的诊断入口先记录读取审计，再汇总 Central 队列、本地后台任务和 Gateway 的内部诊断。两应用复用任务状态和积压结构，Central 中的后台任务沿用 `worker.` 前缀。两秒公共预算内独立记录各依赖的可用性。[诊断入口](../../../backend/rust/apps/central/src/admin/diagnostics.rs) · [共用诊断结构](../../../backend/rust/crates/backend-infra/src/diagnostics.rs)

通过实际 Central、Gateway、MySQL 和 Redis 验证任务运行记录、审计回滚、内部令牌、缺失配置、部分上游积压和慢响应降级。两应用的七项积压统计与 Go 逐字段一致。

### Central 后台厂商管理实施记录

Central 核对当前权限和厂商范围，经带内部令牌的 Gateway 接口查询和管理资料。导入选项只包含启用厂商。Gateway 持有厂商写事务和已关联适配器保护，Central 保存确认后的前后审计快照。[后台厂商 API](../../../backend/rust/apps/central/src/admin/vendors.rs) · [Gateway 厂商事务](../../../backend/rust/apps/gateway/src/http_api/vendors.rs)

实际双应用验证八路并发创建仅成功一次、厂商与站点范围差异、不可变编码、已关联协议保护、中央审计失败时保留 Gateway 已确认的写入，以及上游越界和认证异常降级。Go 与 Rust 经同一 Gateway 返回的厂商列表、导入选项和详情逐字段一致。

### Central 后台站点管理实施记录

Central 管理站点基础资料、营业状态和经纬度，沿用后台权限和站点范围。修改持有站点行锁并复核当前范围，业务更新和审计一起提交。[后台站点 API](../../../backend/rust/apps/central/src/admin/stations.rs)

实际双实例与 MySQL 验证四路并发修改的审计链、等待锁期间撤销范围、审计失败回滚、禁用后公开查询降级和经纬度存储精度。Go 与 Rust 对受限站点查询和超过 JavaScript 安全整数范围的编号逐字段一致。

### Central 后台设备资料与启停实施记录

设备列表、详情及写入使用站点和厂商的范围交集。Gateway 只补充可见设备的摘要，保留未采样和已采样为零的区别。资料完整提交并核对 UTC 毫秒版本，运营启停只写中央状态，资料或状态变更与审计一起提交。[后台设备 API](../../../backend/rust/apps/central/src/admin/devices.rs) · [设备摘要读取](../../../backend/rust/apps/central/src/device_summaries.rs)

实际双 Central、Gateway、MySQL 和 Redis 验证八路并发编辑仅接受一次、等待设备锁期间撤销范围、旧标签、秒的小数精度、摘要缺失、审计失败回滚以及中央停用后 Gateway 配置保持可用。Go 与 Rust 使用同一设备摘要和范围时，设备列表和详情逐字段一致。

### Central 设备批量导入实施记录

Central 校验账号范围、厂商协议和新设备的站点计费兼容性，按请求号保存受理与首次配置。开通按设备编号排序并验证 Gateway 确认整批。任务锁内使用已保存清单重试，中央资料与完成状态和审计同事务。[后台导入 API](../../../backend/rust/apps/central/src/admin/device_imports.rs) · [导入事务](../../../backend/rust/apps/central/src/admin/device_imports/repo.rs)

双 Central 和 Gateway 联调通过八路相同请求、反向重叠设备清单、首配覆盖保护、不同操作者重放、网关拒绝超过 20 路和中央完成失败后的恢复。Go 可重放 Rust 完成任务，Rust 可重放 Go 完成任务，设备与端口没有重复创建。使用全新三库和 Redis 从头执行了 Go 基线迁移和真库回归。

### Central 后台计费模板实施记录

模板维护沿用计费方案校验、套餐快照和版本条件。保存、启停及软删除与各自审计一起提交，已发布规则和订单冻结价格保持原样。模板列表保留历史空套餐与精确整数。[模板 API](../../../backend/rust/apps/central/src/admin/pricing/templates.rs)

实际双实例和 MySQL 验证八路同版本修改仅接受一次、启停及软删除递增版本、审计失败回滚与历史订单快照。Go 与 Rust 返回的模板列表逐字段一致，Go 可以编辑 Rust 写入的模板，Rust 可以读取更新后的版本及方案。

### Central 计费发布和继承实施记录

站点锁内核对模板版本、当期目标版本与设备协议，共同保存新规则、全局请求收据和审计。设备可停用自有覆盖并继承站点规则，保留覆盖历史的版本。后台生效查询、扫码报价与刷卡读取同一生效规则。[发布与继承 API](../../../backend/rust/apps/central/src/admin/pricing/publication.rs) · [报价与生效规则](../../../backend/rust/apps/central/src/charging/pricing/catalogue.rs)

双 Central 和 MySQL 验证八路重复发布、越界厂商、模板停用后的原请求重放、继承、发布失败回滚与冻结订单不变。Go 与 Rust 的发布请求 SHA-256、审计计价原文、设备能力与生效方案一致，两边均可重放对方发布的规则。

### Central 计费预览实施记录

预览复用实际结算的计费规则，返回原始费率、政策调整后的按段说明及退款差额。覆盖金额、时长、电量、启动失败或待确认、在线卡累计加时及计量待核对。[预览 API](../../../backend/rust/apps/central/src/admin/pricing/preview.rs) · [预览计算](../../../backend/rust/apps/central/src/charging/pricing/preview.rs)

通过实际 Central 验证四十项场景，跨时段、按 Wh 计价、余额和最长时长截止、免费额度、最低电费及计量缺失与 Go 逐字段一致。预览前后模板、规则、钱包流水和审计记录数量相同。

### Central 后台优惠券实施记录

优惠券模板保留十进制折扣、时长和金额三类参数。人工发券按用户和模板顺序加锁，在配额核对后保存券、幂等回执和审计。列表和统计保留已过期未使用券及超过 JavaScript 安全整数范围的用户身份。[优惠券 API](../../../backend/rust/apps/central/src/admin/coupons.rs) · [发券事务](../../../backend/rust/apps/central/src/admin/coupons/repo.rs)

双 Central 和 MySQL 验证精确折扣、八路重复发券、不同用户争抢配额、冻结用户、模板有效期截断和审计失败回滚。Go 与 Rust 的券模板和统计逐字段一致，双方可读取对方创建的发放回执。

### Central 优惠券活动实施记录

后台保存活动时间窗、触发类型和奖励券配置，沿用活动规则与券模板的锁序。列表按模板汇总自动发放和邀请奖励，配置写入和审计在同一事务。[活动 API](../../../backend/rust/apps/central/src/admin/activities.rs) · [活动事务](../../../backend/rust/apps/central/src/admin/activities/repo.rs)

双 Central、MySQL 和 Redis 验证当前奖励券状态、禁止修改触发类型、北京时间输入、筛选和审计失败回滚。两笔并发模拟首充与跨实例重放只发一份券，用户可从原入口查询该券，过期时间采用活动截止。Go 与 Rust 的活动列表一致，Go 可继续编辑 Rust 保存的规则。

### Central 后台告警认领实施记录

受限账号只查询当前站点和厂商交集内设备的告警。认领事务按告警主键和月份写入处理人与审计，在目标锁内重读范围。重复认领保留首次处理人。[后台告警 API](../../../backend/rust/apps/central/src/admin/alerts.rs)

双 Central 验证超过 JavaScript 安全整数的告警号、八路跨实例认领、等待行锁期间撤销范围和审计失败回滚。Go 与 Rust 的告警列表逐字段一致，同一告警可由任一应用认领。

### Central 设备故障同步实施记录

Central 定时处理 Gateway 已持久化的故障，核对协议、设备和接收时间并在事务提交后确认。告警重复上报保留首发时刻和认领人。自动恢复要求故障水印之后的同设备完整心跳，更新锁定最新事件键。内部同步入口保留服务令牌、局部进度和超时语义。[同步入口](../../../backend/rust/apps/central/src/device_alerts.rs) · [DC589 告警规则](../../../backend/rust/crates/protocol-dc589/src/fault.rs)

两套 Central、Gateway 和真实 TCP Simulator 验证 C0/C1、故障升级、乱序和重复上报、最新完整心跳恢复、空端口证据拒绝及中央写入失败后的确认重试。诊断能读到本轮设备告警同步状态。

### Central 经营看板实施记录

受 `dashboard.read` 保护的经营看板按北京时间自然日汇总全局订单、用户、已结算金额和待处理告警。返回固定七日趋势，单项查询失败时返回依赖错误。[经营看板](../../../backend/rust/apps/central/src/admin/dashboard.rs)

双 Central 与 MySQL 验证零点边界、软删除与未入账排除、用户去重、全局权限、零金额结算及金额汇总溢出。Go 与 Rust 的经营指标及七日趋势逐字段一致。

### Central 导出任务查询实施记录

导出列表和详情保留原任务状态、筛选原文和时间，并沿用全局财务读取权限。资源入口按资源读权限和账号范围返回可用项，保留 CSV、XLSX 和行数限制。[导出查询](../../../backend/rust/apps/central/src/admin/exports.rs) · [导出记录投影](../../../backend/rust/apps/central/src/admin/exports/repo.rs)

实际 Central、MySQL 与 Redis 验证权限、厂商范围下的可用资源、分页、服务器路径隐藏和超过 JavaScript 安全整数的任务号。按资源名称排序后，Go 和 Rust 的列表、详情、可导出资源逐字段一致。

### Central 导出文件生成实施记录

导出受理沿用完整 UUID、原资源和筛选条件，生成本身持有任务、权限、范围与脱敏锁。CSV、XLSX 和校验文件写入受限目录，完成状态在两份文件发布后提交。受限订单按支付确认记录的站点筛选，因为现有订单表不含站点列。生成依赖错误使用公开提示。[生成事务](../../../backend/rust/apps/central/src/admin/exports/generate.rs) · [文件与凭据](../../../backend/rust/apps/central/src/admin/exports/artifact.rs)

双 Central、目录与 MySQL 验证八路幂等、范围交集、精确整数和日期边界、表格公式防护、脱敏、完成状态写入失败后的补偿以及目录外符号链接拒绝。Go 下载器读取并核对 Rust 生成的 CSV 和 XLSX 摘要。

### Central 导出下载和清理实施记录

下载在任务锁内重查权限、范围、脱敏及凭据，复用已打开的文件句柄输出。历史根目录无凭据文件限全局范围且无需脱敏的账号下载。每小时清理最多一千个已完成或失败的到期任务，与下载共用任务锁。[下载与后台清理](../../../backend/rust/apps/central/src/admin/exports/download.rs) · [文件响应](../../../backend/rust/apps/central/src/admin/exports/file_response.rs)

双 Central 和 MySQL 验证了八路下载、Go 生成的两种格式和摘要、请求头与字节范围、当前范围缩小及新增脱敏、损坏摘要、目录外符号链接、状态冲突和到期清理。清理保留运行中和未到期的文件。

### Central 定时任务实施记录

Central 连接原 Worker 库，复用定时任务定义、执行历史和令牌保护的触发及最近执行接口。运行器按 UTC 解析五或六字段 cron 与 `@every`，原子领取租约并记录执行，完成时核对租约。现行 Go 装配未登记任务处理器，Rust 沿用空登记表，每小时仍清理原历史表。[运行器](../../../backend/rust/apps/central/src/schedule.rs) · [租约及历史](../../../backend/rust/apps/central/src/schedule/repo.rs)

隔离 Worker MySQL 验证了到期执行、手动触发竞争、过期接管、五次失败暂停、强制运行与取消、状态接口以及保留期。无法找到下次运行时刻时写入空计划。

### Central 开发造数实施记录

`central dev-seed` 生成开发站点、设备、原八名用户及完整订单关系，`--clean` 清理示例。替换数据在同一事务完成，按字面 `demo_` 前缀匹配用户。[造数命令](../../../backend/rust/apps/central/src/dev_seed.rs)

在固定时刻逐字段核对 Go 与 Rust 的用户、余额、四笔报障、20 笔订单及冻结方案、18 笔费用回执，关联编号按对应实体对齐。双进程并发重建、回执写入故障回滚、重复清理及相近前缀用户保留均通过。

### Central 前端和内网运维入口实施记录

Central 可从同一部署目录提供后台与 H5，支持入口跳转和前端深路由。内网监听器合并原 Central 与 Worker 的诊断，并按原键查询五条 Redis Stream 长度。全量验收后移除后台与用户静态 OpenAPI JSON、原后台文档端点及旧 Go 测试中的文档依赖。[前端入口](../../../backend/rust/apps/central/src/web.rs) · [内网运维](../../../backend/rust/apps/central/src/operations.rs)

实际前端构建产物通过首页、深路由、脚本 MIME 和字节范围验证。MySQL 和 Redis 验证了诊断队列、内部令牌、公开端口隔离、实时流长度和 Redis 类型错误时的公共错误映射。

### Gateway 与 Central 监控实施记录

两个应用提供 Prometheus HTTP 请求、耗时、连接池和进程指标。Central 的旧角色路径指向同一采集器，旧 Gateway 路径代理 Gateway 原生指标。使用固定路由模板和库名作为标签。[指标采集](../../../backend/rust/crates/backend-infra/src/metrics.rs) · [运维路由](../../../backend/rust/apps/central/src/operations.rs)

实际双进程与 MySQL 验证了旧采集路径、404 汇总、未授权请求、双库连接池标签，以及 TCP 连接建立与关闭时 Gateway 指标变化。

### Compose 部署实施记录

开发与生产改用 Rust 镜像，只有 Gateway 挂载设备公网端口，Caddy 经隔离网络代理 Central 的原路径。MySQL 使用校验主机身份的 TLS，运行账号由 socket 维护命令配置。生产保留原项目名、导出、MySQL、Redis Stream 和 Caddy 数据卷。[开发 Compose](../../../deploy/compose.dev.yaml) · [生产 Compose](../../../deploy/compose.prod.yaml) · [运行手册](../../operations.md#gateway-与-central-部署)

隔离开发栈与生产拓扑通过就绪探测、三库和单库 Goose 版本、Caddy 路径白名单、后台与 H5、权限检查和重启后原导出文件下载。发布镜像中核对了三个程序及非 root 运行身份。演练修复了空微信私钥参数对模拟模式的影响，以及 Caddy 固定地址分配和容器代理环境对内网回源的影响。

### 开发工具及 Go 入口清退实施记录

仓库构建、检查、钩子、真库测试、模拟器、迁移与恢复命令切换至 Rust 入口。移除四个 Go 命令、旧单体镜像和进程内运输适配。保留原领域实现供契约对照。开发中断场景单独重启 Gateway，检查原订单和账务闭环。[仓库任务](../../../tasks.mjs) · [真库入口](../../../scripts/db/test-integration.mjs) · [联调场景](../../../scripts/dev/e2e/scenarios.mjs)

开发门禁、隔离 MySQL 和 Redis 真库套件、Node 脚本测试及保留的 Go 契约测试全部通过。宿主机 release 构建输出三个程序。Gateway 中断后模拟器重新注册，原订单只结算一次，零金额费用对应原预付全退。

### Go 源码清退

PR #1 合并后移除旧 Go 后端模块、测试和模块依赖清单。保留 MySQL 迁移 SQL、Go 生成的 DC589 字节与状态文件样本，以及 Rust 业务契约测试。历史 Go 实现从迁移完成时的代码版本查阅。上线回滚使用切换前归档的镜像和配置。[历史代码](https://github.com/Yangshifu1024/WattHarbor/tree/37d56cbead476cae42dc0251877c723e3ac7625d/backend) · [回滚流程](../../operations.md#切换与回滚)

在 PATH 中没有 Go 或 gofmt 的 Linux 环境，通过后端检查、契约测试、19 项隔离 MySQL 和 Redis 用例及 75 项 Node 脚本测试。真库用例包含实际 Gateway 和 Central 的长订单停机、计量、费用与账单。Compose 和 Caddy 配置检查通过，宿主机发布构建只产出三个应用程序。

候选发布镜像由仓库 Dockerfile 构建。在生产拓扑副本恢复 87 张表，复验迁移、运行账号、Caddy HTTPS、公开 API 和内部路由隔离。Goose 版本、后台账号、站点与导出任务抽样一致。原生 Windows 模拟器由 PR 工作流验证真实 TCP、启动脚本、TUI 及文件恢复。[Windows 工作流](../../../.github/workflows/simulator-windows.yml)

GitHub 托管 Windows 通过 DC589 TCP 联调测试与 `simulator.exe` 构建。使用伪终端运行开发启动脚本，验证 TUI 打开操作菜单并正常退出，将端口功率写入状态文件，再启动时读取同一值。[Windows 验收记录](https://github.com/Yangshifu1024/WattHarbor/actions/runs/46232180839)

## 全量功能验证

2026-11-29 在隔离 Linux 环境使用发布构建、MySQL 8.4、Redis 8、开发 Compose 和生产拓扑副本复验。上方各模块实施记录包含权限、并发、故障注入及逐字段兼容的分项证据。

| 范围 | 结果 |
| --- | --- |
| 构建与仓库门禁 | Cargo metadata、主机 release 和镜像均核对到三个发布程序。格式、Clippy、64 项默认 Rust 测试、独立契约测试、协议关闭默认 feature 构建、Go 契约与 vet、74 项 Node 脚本测试通过。RustSec 审计扫描了锁定的 377 项依赖。规则检查零失败，另有四条断言尚未实现。 |
| 数据库、Redis 和渠道 | 7 项隔离真库用例通过，覆盖 TLS 证书身份、类型精度、连接恢复、设备并发、调度及签名 HTTPS 模拟渠道。实际账务复跑覆盖钱包退款在途扣减、并发申请、注入错误回滚、频次冻结和六笔退款流水去重。后台使用独立财务账号完成双人审核，重复提交只创建一笔退款，原支付退回 3 分。 |
| 公开入口与前端 | 经 Caddy 的 HTTPS 逐一探测两份 OpenAPI 中的 132 个方法和 118 个路径模板，收到对应的业务响应及鉴权结果。Chromium 通过后台登录、站点和订单，以及 H5 站点、开发登录和钱包余额及流水。后台 94 项测试通过，用户端 122 项测试通过，后台、H5 和微信小程序均构建成功。H5 开发页仍有默认浏览器图标的 404。 |
| DC589 扫码闭环 | S1、S2、S3、S4、S5、S7、S8 全部通过。自然结束结算 1 分。用户停机预付 100 分，结算 2 分并退款 98 分。预算封顶精确结算 10 分。拒绝起充、拔枪零功率停机、Gateway 中断和设备断线后的测试订单分别全退，核对计量、退款回执和端口释放。 |
| DC589 在线卡 | 在新初始化的三库使用实际 TCP 复验 D0/D1、离线后冻结余额重发、B6 首购和续购、连续贴卡去重、余额不足及无效卡。240 分的在线卡订单结算 2 分，退回 238 分，钱包冻结额保持原值。设备拒绝另一笔起充后，只退款原扣的 120 分并释放卡会话。 |
| 部署、备份与恢复 | 开发三库、生产单库拓扑均健康。生产副本使用受信任的测试 CA 验证 Caddy HTTPS、HTTP 跳转、静态文件和内网路由隔离。使用 MySQL 容器 socket 生成单库归档，在全新实例恢复 87 张表，并用 `central migrate --schema unified` 重放。Goose 版本、管理员、站点和已完成导出抽样一致。 |
| 旧版接管与回滚 | 在原三库、Redis 和同一个 DC589 模拟器进程上，Rust 起充后切到旧 Go 停机并结算，再切回 Rust 核对原会话、订单和资金。反向验证 Go 起充后由 Rust 停机并结算。两笔测试订单各预付 10 分，各只产生一条结束回执和费用回执，均全额退款并释放端口。 |

在同一隔离开发栈用 8 个并发客户端分别请求 240 次附近站点接口。Go 的中位延迟为 9.56 ms，p95 为 31.89 ms。Rust 的中位延迟为 5.10 ms，p95 为 11.77 ms。数据用于本次回归对照。生产流量的扩容和切换阈值仍需以现网数据确定。

本次使用签名支付夹具、模拟支付、DC589 模拟设备及 Linux。上线验收仍需真实微信商户、实机和实际生产环境。[联调入口](../../../scripts/dev/e2e/scenarios.mjs) · [真库门禁](../../../scripts/db/test-integration.mjs) · [上线验收](../../operations.md#上线验收)

## 实施顺序

| 阶段 | 工作及依赖 | 阶段验收 |
| --- | --- | --- |
| 0. 建立 Go 基线 | 盘点路由、表/锁、跨模块调用、历史编码、运行配置；固定 DC589 帧、公开/内部 JSON 和代表性库表夹具；记录设备接入、回执和 API 的现有负载与延迟 | 现有 Go 场景可重复执行，关键对外行为和数据值有可比较证据，可据基线确定容量与切换阈值 |
| 1. 验证进程边界 | 在过渡期接通 Go 的真实内网 HTTP，允许配置远端 Gateway 并关闭 Go 的 TCP 监听、接入维护与设备 Outbox 发布。保留 Go 模式下厂商读写和同步任务的唯一归属。建立 Cargo 工作区，验证 TCP、HTTP、MySQL 与 Redis 的关键路径 | Go 兼容入口可在单体或远端 Gateway 模式运行。超时、鉴权、错误映射和任务恢复可回归。依赖版本锁定并有验证记录 |
| 2. 迁移 DC589 与 Simulator | 基于第 0 阶段字节样本实现共享编解码和设备驱动；迁移 CLI、TUI、控制接口和状态文件恢复 | Rust Simulator 对 Go Gateway 通过 TCP 场景，能恢复旧 JSON，原联调脚本可驱动 |
| 3. 迁移 Gateway | 基于阶段 1–2 交付接入、会话、命令、采样、投递及设备 Outbox，使用原库结构 | Go/Rust 两种 Simulator 均能连 Rust Gateway，Go Central 与 Rust Gateway 跑通充电生命周期和故障恢复。厂商由 Go 路径继续管理，Rust Gateway 使用同一表读取与锁定 |
| 4. 迁移 Central | 先迁移认证、读接口和配置，再实现付款 → 启动 → 结束 → 结算/退款闭环，接着迁移卡、钱包、后台、导出和剩余任务；单个业务事务作为迁移单元 | 隔离数据上与 Go 对比读结果和整套写入后的结果。覆盖真实 MySQL 并发和故障注入；测试环境用模拟支付验证链路，发布涉及真实支付时另验真实商户 |
| 5. 切换和清退 | 演练备份、接管及回滚。先接管 Gateway，稳定后切 Central 和其任务；确定可恢复后清退 Go 入口、构建链和临时通信适配，更新现行 ADR、开发与生产 Compose、运行文档 | Cargo 发布产物只有 `gateway`、`central`、`simulator`。生产 Compose 运行两应用，现有前端、设备入口及持久任务恢复经实测通过 |

## 切换与回滚

1. 从备份演练旧版和新版双向读写兼容。记录未完成订单、命令、结束回执、资金任务、Outbox 状态和任务积压，备份 MySQL 数据、Redis Stream 数据及部署配置。线上写操作、设备接管和各批次任务由单个版本负责；对比只读请求或以隔离副本执行写流量回放。
2. 切 Gateway 时先停止旧监听、设备维护和设备 Outbox 发布，释放 TCP 9100，启动 Rust Gateway，使设备重连。Central 暂留 Go，改用真实内网接口。优先以一组能独立配置接入地址的实机灰度；共用入口的设备在约定维护窗口切换，保留运行中的订单和命令用于恢复验证。首版 Gateway 与 Central 的后台任务各运行一个活跃实例。
3. 切 Central 时停止旧 API 写入与后台任务并等待在途请求，切换厂商写入、调度、账务任务和业务 Outbox，再将 Caddy 指向 Rust Central。短暂不可用时让渠道按其回调机制重试。确认在途支付和退款按原编号恢复，并核对订单、支付单、钱包流水、退款状态、任务积压和未确认的设备命令。
4. 命令重复、资金差异、丢失回执、不可接受的重连失败或积压触发回滚。有独立 Gateway 切换点时恢复 Go 的监听和设备任务。Central 上线后按已演练的兼容组合切回 Go，必要时整体切回 Go 单体。先停 Rust 的对应写入与任务，再恢复 Go 路由、监听和任务。应用回滚沿用当前 MySQL 与 Redis 状态，重放复用原编号及持久凭据。数据库恢复留作独立故障处置，并先对账切换后已发生的支付、退款和实机动作。[现有备份与恢复](../../operations.md#备份与恢复)

## 验收门槛

- **交付**。`cargo metadata` 核对三个发布用 bin target，`cargo build --release --locked --workspace` 出包，维护任务由 Central 子命令和现有脚本执行。开发 Compose 和生产 Compose 分别验证启动、健康检查、端口、数据卷和权限。
- **契约**。复用 Go 的公开序列化契约与内部 DTO 样本，覆盖路由、授权、状态码、JSON 空值、ID、时间和单位。验证 DC589 旧固件分支、BCD 兼容、半包/粘包、注册、心跳及迟到回执；按固件和端口类型记录实机结果。
- **恢复**。在 Gateway 已持久化但未发 ACK、Central 已提交但响应丢失、Gateway 释放失败、Redis 已收但发布标记未提交等位置注入中断。重启后按既有幂等契约恢复，核对原命令、原支付/退款编号及原端口归属。跑接入断线重连和旧进行中订单跨版本接管。
- **业务**。按现有联调场景逐表核对金额、快照、计量和流转。包含重复支付回调、钱包并发、同卡加时、零功率自动停、计量缺失进入复核、退款额度并发及双人审核。覆盖空库、历史备份恢复、Go → Rust → Go 回滚，以及适用的真实微信支付和实机验收。[现有全链路场景](../../operations.md#全链路场景验收) · [首发验收](../first-release/spec.md)

现状依据 Go 源码、调用契约、初始化 SQL、Compose 和运行手册核对。技术选型依据项目约束和上游文档整理。各阶段验证结果见上方实施记录。

### PR 审查后的恢复与兼容性修复

Gateway 对超过一分钟仍无回执的 START 按原端口占用和会话登记补偿。Central 对领取条件冲突的退款推迟一分钟重查，保留原退款号和资金预占。设备导入在确认厂商适配器后检查 DC589 的 20 路上限，历史超限身份只允许纠正端口数。创建与重试均接受 32 位和 36 位 UUID，沿用原编号。

充值重试会先核对当前支付渠道再返回冻结参数。账单详情和列表按同一用户的已读记录展示。回归用例覆盖超时 START、已确认命令及换单端口、连续 20 笔冲突退款、历史导入身份、支付关闭和账单归属。

首充活动以用户第一笔成功入账的充值流水为准。到账事务持有钱包行锁，核对历史流水后写入本次充值并按资格发券。付款重放、第二笔充值以及首充后才上线的活动均不会再次触发首充奖励。

金额方案的免费时长上限取自冻结方案的最长时长。预算停机与最终计费共用该约束；只有累计电量时，按北京时间的左闭右开区间判断是否跨费率，结束时间恰好落在切换点时沿用前一段费率。

Rust Central 在释放端口时携带结束事件 ID。Rust Gateway 核对冻结回执的订单号与端口 ID，以同一事务释放原占用、确认事件并清理退避，响应携带 `event_processed: true`。响应丢失后的重试可凭已确认事件返回成功，即使端口已由新订单占用。滚动升级期间，旧 Gateway 的释放响应仍由 Central 走批量确认。

本轮已通过 `node tasks.mjs check`、`node tasks.mjs test-contract` 及 `node scripts/db/test-integration.mjs`。回归用例覆盖充值回滚、重复付款回调与第二笔充值，2880 分钟方案的 1500 分钟免费边界，北京时间换价点及其后一纳秒，以及 Gateway 确认失败后的事务回滚与端口换单后的重放。

### 多日订单计量与旧回执接管

结束回执按设备、起止时间和结束事件 ID 固定取样范围。Gateway 接受 `after_id` 后按事件 ID 分页并返回 `next_after_id`，0 表示读完。Central 跨页保留上一条功率和累计 Wh，冻结每个原始区间，沿用预算扫描的每会话 80,640 条心跳上限。只有完整且一致的证据能用于功率计费。支持分页的 Gateway 同时支持较大的冻结回执，旧 Gateway 沿用单页返回和原冻结大小限制。

实时查询携带 `live_until`。历史超过一页时，Gateway 仅返回该时刻前本端口最新一次有读数的心跳，并标记 `latest_only`；界面继续显示当前电量、充电时长和读数时间，费用等待完整证据。多端口共享整批 4 MiB 响应上限。完整历史放不下时返回该端口最新读数；旧 Gateway 响应超限时 Central 在原截止时间内拆批。旧 Gateway 按 ID 升序返回时，Central 跨页保留接收时间最新的有效读数，同一时刻采用后入库的读数。

接管旧版已释放、未确认的结束事件时，Gateway 先核对冻结回执和当前端口归属。若同端口存在回执冻结后创建、与当前占用者匹配的新订单命令（两者均用 MySQL 创建时间），则仅确认旧事件并清理其退避。命令、端口或时间不匹配时保留冲突。

本轮通过后端检查、契约测试、15 项隔离 MySQL/Redis 测试及 4 项提交钩子测试。长订单用例按 15 秒间隔生成 10,405 条交替功率心跳，在 2,600 分钟免费期结束后核对预算、封顶价格和冻结分段。真库用例覆盖最新读数跳过其他端口、结束事件 ID 截止、超过 2 MiB 的回执冻结与重放，以及旧版未确认事件接管后的端口归属和退避清理。

新增的隔离端到端场景由 `node scripts/db/test-integration.mjs` 运行实际 Central 与 Gateway。预置已付款在充订单和 10,405 条心跳后，通过自动停机入口触发预算扫描，核对截止原因为 `budget_exhausted` 且 Gateway 已登记 STOP，再写入模拟设备的 END。两服务自行完成同步、冻结、计费与出账：结束回执保留 10,405 段，费用回执保留截止前 10,404 段，订单与账单均为 5,000 分，退款为零。该场景还核对三个端口各 8,000 条历史时的实际响应字节数和三个最新读数。旧网关的超限拆批、页内及跨页乱序，以及主机时钟快慢 30 秒的旧回执接管均有独立回归断言。本轮后端检查、契约套件、15 项真库测试及上述端到端场景通过。

START 写等待超时后，Gateway 仅允许仍为 `sent` 的命令进入即时补偿，并将数据库中的命令状态返回给调用方。双连接真库测试用连接闸门控制成功 B8 和补偿的提交顺序，同时检查端口占用、STOP 帧和启动响应。原版在 B8 先提交时发出了 `0xB9`。

预算取本端口最新的新鲜整 Wh 读数。END 仍以事件 ID 分页并限制到本次 END，跨页收齐目标端口读数后按设备累计秒数构段，校验接收时间偏差、同一时刻的累计值及电量单调性。长订单夹具将第 15 秒的心跳推迟至最后入库，核对预算停机、END 冻结分段和最终账单。实时列表保留每笔订单的原下标，超窗或由网关单独拒绝的订单显示计量不可用；混合订单回归核对其余端口的电量与冻结方案估费。

同一设备秒、同一累计 Wh 的功率变更按网关接收时刻排序。回归交换第 60.1 秒与第 60.8 秒心跳的入库顺序，两种顺序均得到 100 W、200 W 的两个一分钟分段，实时功率计费合计 4 分。长订单端到端测试给预算扫描和 10,405 条心跳使用同一业务时钟：末次心跳相对扫描为 4 秒，相对真实时间已超过 30 秒。该场景核对预算停机、END 分段和最终账单。
