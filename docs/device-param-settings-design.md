# 后台管理设备参数设置技术方案与迁移设计

## 1. 背景与目标

为满足运营与管理员在后台直接管理、诊断和远程配置 DC589 充电桩设备参数的业务诉求，本方案在保持现有设备档案、充电流程与桌面/移动端体验无缝兼容的前提下，补齐从协议编解码、Gateway 设备通信与离线同步、Central 业务用例与模板管理，到 Admin-Web 桌面端与移动端 H5 的全栈参数管理能力。

已对齐的核心产品决策如下：

1. **协议参数范围**：
   - **DC589 本地参数表（`0xC3` 设置 / `0xC4` 应答 / `0xC5` 读取 / `0xC6` 上报 / `0xC7` 请求）**：仅支持标准 **5 档（33 字节，22 项）**，暂不扩展双口八档（42 字节第 6–8 档）。
   - **移除检测功率（`0xE0` 查询与设置 / `0xE1` 应答）**：支持查询与下发，单位 `0.1 W`，拒绝保留失败标记 `0xFFF1`。
   - **心跳周期（`0xA6` 设置 / `0xA7` 应答）**：开放「空闲心跳间隔」与「充电中心跳间隔」配置，「端口状态上传开关」强制保持开启且不可关闭，避免功率曲线与实时计费采样中断。
   - **远程控制（`0xA2` 控制 / `0xA3` 应答）**：支持远程复位与版本更新模式一、模式二（可选 8 字节 ASCII 新升级 ID）。
2. **执行与同步模式**：
   - **期望配置落库 + 在线实时读写**：保存设备期望配置后，在线设备立即通过 Gateway 下发并等待回执；离线设备自动记为待同步，待其重新注册（`A0 → A1`）或上报 `0xC7` 时自动下发；`0xC5`/`0xE0` 支持随时从实机读取并刷新实机上报快照；`0xA2` 仅限在线设备实时触发，不排队补发。
3. **在充安全拦截**：
   - 只要设备存在任意正在充电的端口，服务端**严格拒绝** `0xA2` 复位或升级，须先结束对应充电订单；`0xC3` / `0xE0` / `0xA6` 参数下发允许随时执行。
4. **模板与批量下发**：
   - 支持独立的命名参数模板管理，支持勾选多台设备或按站点批量套用参数。
   - **下发即快照拷贝**：套用模板时将参数复制到各设备的期望配置（保留来源模板名用于展示追溯），后续编辑模板不会静默推送到已下发设备。
5. **权限与审计**：
   - 复用现有权限：`device.read` 负责查看参数、同步状态与触发实机读取（`0xC5` / `0xE0` 查询）；`device.operate` 负责参数设置、模板维护、批量套用与 `0xA2` 远程控制；全链路实时校验证书、管理员数据范围（`scope`）并写入审计日志（分体板密码在审计和日志中脱敏）。
6. **双端交付**：
   - Admin-Web 桌面端与移动端 H5 同步交付：设备页面增加「参数设置」与批量套用入口，新增与「设备」同级的一级菜单页面 `/device-param-templates`。

---

## 2. 架构边界与命名约束

### 2.1 分层与跨进程依赖

遵循 [backend/internal/archtest/arch_test.go](../backend/internal/archtest/arch_test.go) 的架构守卫规则：

- `internal/protocol/dc589` 保持纯计算，仅依赖本包内部定义，不依赖数据库、网络或业务包。
- `internal/simulator/dc589` 仅依赖 `internal/simulator` 与 `internal/protocol`。
- `internal/gateway` 独立部署，不依赖 `internal/central`、`internal/domain`、`internal/integration` 与 `internal/simulator`；所有 Gateway 读写 SQL 集中于 `internal/gateway/store`，HTTP 处理器（`internal/gateway/internalapi`）只做鉴权、绑定与调用。
- `internal/central/adminapi` 处理器禁止直接执行 SQL；业务持久化与事务边界集中在 `internal/domain/device`（或子包）；跨进程调用 Gateway 内网接口（`:8082`）通过 `serviceclient.Client` 与 `X-Service-Token` 完成。

### 2.2 Go 类型命名规范

严格遵守 `arch_test.go` 的 `TestTypeNamingSuffix` 断言，**禁止**任何导出的或未导出的类型名以 `Input`、`Params`、`Param`、`Args`、`Req`、`Result`、`Response`、`Resp`、`View`、`DTO`、`Dto`、`Payload`、`Row`、`Record`、`Info`、`Model`、`Item`、`Raw` 结尾：

- 请求与入参使用 `Request` 后缀（如 `DeviceConfigSaveRequest`、`BatchApplyDeviceConfigRequest`、`DeviceRemoteControlRequest`）；
- 响应与出参使用 `Reply` 后缀（如 `DeviceConfigReply`、`DeviceParamTemplateReply`、`BatchApplyDeviceConfigReply`）；
- 数据库模型与领域实体使用 `Entity` 后缀（如 `DeviceConfigStateEntity`、`DeviceConfigTemplateEntity`）；
- 纯值结构与编解码规格采用语义后缀如 `Spec`、`Snapshot`、`Table`、`Summary`、`Command`、`Outcome`（如 `LocalConfigSpec`、`HeartbeatConfig`、`DeviceConfigSnapshot`）。

---

## 3. 数据库迁移设计

新增迁移文件 `backend/migrations/0024_device_config.go`，并在 [backend/migrations/migrations.go](../backend/migrations/migrations.go) 的 `All` 切片末尾追加注册。所有表与列均保留完整 MySQL `COMMENT`，采用 UTC `DATETIME(3)`，具体枚举声明及顺序以迁移 Go 源码为准。

### 3.1 `device_config_template`（设备参数模板表）

| 字段 | 类型与约束 | 说明 |
| --- | --- | --- |
| `id` | `BIGINT UNSIGNED PK AUTO_INCREMENT` | 模板主键 ID |
| `name` | `VARCHAR(64) NOT NULL` | 模板名称 |
| `live_name` | `VARCHAR(64)` 生成列 `STORED AS (IF(deleted_at IS NULL, name, NULL))` | 未删除模板名称，唯一索引 `uk_live_template_name` 保证有效模板重名互斥 |
| `protocol_adapter` | `VARCHAR(32) NOT NULL DEFAULT 'dc589'` | 适配协议标识（如 `dc589`） |
| `description` | `VARCHAR(255) NULL` | 模板用途备注 |
| `config_json` | `JSON NOT NULL` | 完整参数配置 JSON（含本地参数、移除检测功率与心跳周期） |
| `created_by` | `BIGINT UNSIGNED NOT NULL` | 创建管理员 ID |
| `updated_by` | `BIGINT UNSIGNED NOT NULL` | 最近修改管理员 ID |
| `created_at` / `updated_at` / `deleted_at` | `DATETIME(3)` | 标准时间戳与软删除时间（配合 `(name, deleted_at)` 唯一键） |

### 3.2 `device_config_state`（设备期望配置、实机快照与同步状态表）

| 字段 | 类型与约束 | 说明 |
| --- | --- | --- |
| `device_id` | `VARCHAR(64) PK` | 设备全局唯一编号，对应 `device_meta.device_id` |
| `protocol_adapter` | `VARCHAR(32) NOT NULL DEFAULT 'dc589'` | 协议适配器标识 |
| `desired_version` | `BIGINT UNSIGNED NOT NULL DEFAULT 0` | 期望配置单调递增版本号，用于编辑乐观锁与网关异步回写防乱序 |
| `desired_config_json` | `JSON NULL` | 管理员最新保存或套用的期望参数配置 |
| `source_template_id` | `BIGINT UNSIGNED NULL` | 最近一次套用的来源模板 ID（仅用于界面追溯，不形成动态绑定） |
| `source_template_name` | `VARCHAR(64) NULL` | 来源模板名称快照 |
| `reported_local_json` | `JSON NULL` | 最近一次实机 `0xC6` 上报解析后的 33 字节本地参数快照 |
| `reported_remove_power_deciwatts` | `INT UNSIGNED NULL` | 最近一次实机 `0xE1` 上报的移除检测功率（`0.1 W`） |
| `reported_at` | `DATETIME(3) NULL` | 实机配置快照最后刷新时间 |
| `sync_status` | `ENUM NOT NULL` | 整体同步状态，表达无期望配置、待同步、已同步与同步失败语义 |
| `local_sync_status` | `ENUM NOT NULL` | `0xC3` 本地参数子项同步状态（无期望配置/待同步/已同步/失败） |
| `remove_power_sync_status` | `ENUM NOT NULL` | `0xE0` 移除检测功率子项同步状态（无期望配置/待同步/已同步/失败） |
| `heartbeat_sync_status` | `ENUM NOT NULL` | `0xA6` 心跳周期期望下发跟踪状态（无需单独同步/待应用/已应用/失败；实际周期切换仍由会话动态执行） |
| `synced_version` | `BIGINT UNSIGNED NOT NULL DEFAULT 0` | 最近一次全部期望配置同步完成时对应的 `desired_version` |
| `last_error_code` | `TINYINT UNSIGNED NULL` | 最近一次协议拒绝或失败错误码（如 `C4` 的 `1..13`、超时或通道错误） |
| `last_error_msg` | `VARCHAR(255) NULL` | 最近一次同步失败的脱敏可读描述 |
| `last_synced_at` | `DATETIME(3) NULL` | 最近一次同步完成时间 |
| `updated_by` | `BIGINT UNSIGNED NULL` | 最近修改期望配置的管理员 ID |
| `created_at` / `updated_at` | `DATETIME(3)` | 标准时间戳，附索引 `idx_sync_status (sync_status, updated_at)` |

> 说明：枚举完整字面值列表集中在 `backend/migrations/0024_device_config.go` 与对应 Go 领域常量中维护。迁移须在测试阶段验证空库初始化与从 `0023_charge_insurance` 增量升级两条路径。

---

## 4. DC589 协议层与模拟器扩展

### 4.1 协议编解码（`internal/protocol/dc589`）

在保留 [config.go](../backend/internal/protocol/dc589/config.go) 中既有 `ConfigTable`、`Parameters` 与 `PowerControlReply` 向后兼容的前提下，补齐完整 33 字节与平台主动下行帧构造/回执解析：

1. **33 字节全量本地参数表（22 项）**：
   - 新增精确规格结构 `LocalConfigSpec`（同时涵盖 `Volume` `0..8`、`Password` `0..65535`、`FloatDeciWatts` `10..500` 与 0.1 W 精度的五档功率 `TierDeciWatts [5]uint16`），解决旧 `ConfigTable` 硬编码音量 `4`、密码 `8888` 与功率整数瓦取整的问题，并在 `Parameters` 上暴露 `LocalSpec() LocalConfigSpec` 与 `NewParameters(LocalConfigSpec) (Parameters, error)`。
   - **校验对齐 DC589 附件一与 `C4` 错误码**：
     - `RunMode`: `0..4`（错报 `C4=1`）
     - `Volume`: `0..8`（错报 `C4=2`）
     - `LocalCoinQuantity`: `0..999`（错报 `C4=3`）
     - `LocalCardQuantity`: `0..999`（错报 `C4=4`）
     - `CardDeductDeciYuan`: `0..250` 对应 `0.0..25.0 元`（错报 `C4=5`）
     - `CardRefund`: `0..1`（错报 `C4=6`）
     - `TierDeciWatts[0..4]`: 各档 `0..9990`（`0.1 W`），非零档必须严格递增（错报 `C4=7`）
     - `TierRatioPercent[0..4]`: 第 1 档固定 `100`，非零功率档 `1..100`（错报 `C4=8`）
     - `StopWhenFull`: `0..1`（错报 `C4=9`）
     - `FloatDeciWatts`: `10..500`（`1.0..50.0 W`，错报 `C4=10`）
     - `FloatSeconds`: `120..10800`（错报 `C4=11`）
     - `RemoveSeconds`: `5..3600`（错报 `C4=12`）
     - `TemperatureGuard`: `50..100` 或 `0xFF`（错报 `C4=13`）
     - `Password`: `uint16` 全值域（`0..65535`，默认 `8888`）
   - 新增 `ConfigRejectionMessage(code uint8) string` 映射 `C4` 错误码 `1..13` 中文原因；`SetConfigFrame(session, Parameters)` 构造 `0xC3`；`ReadConfigFrame(session)` 构造 `0xC5`（数据 `{0}`）；`ParseConfigAck(Frame)` 解析 `0xC4`；`ParseConfigReport(Frame)` 解析 `0xC6`（本需求严格要求 33 字节载荷）。
2. **移除检测功率（`0xE0` / `0xE1`）**：
   - 新增 `QueryRemovePowerFrame(session)` 构造 `0xE0` 查询帧（`[0, 0, 0, 0, 0, 0]`）；
   - 新增 `SetRemovePowerFrame(session, deciWatts uint16)` 构造 `0xE0` 设置帧（拒绝传入保留值 `0xFFF1`）；
   - 新增 `ParsePowerControlReply(Frame)` 解析 `0xE1`（返回操作结果、值与是否 `0xFFF1` 失败）。
3. **远程控制（`0xA2` / `0xA3`）**：
   - 新增常量与编解码：`RemoteControlReset=0x01`、`RemoteControlUpgradeMode1=0x02`、`RemoteControlUpgradeMode2=0x03`；
   - `RemoteControlFrame(session, action uint8, upgradeID string)` 构造固定 10 字节载荷 `[action, useUpgradeID(0|1), 8字节ASCII升级ID(不足右补0)]`；复位时 `useUpgradeID` 强制 `0`、ID 全零；升级时若传 `upgradeID`，校验为 1–8 字节可见 ASCII。
4. **参数请求（`0xC7`）**：
   - 暴露常量 `CmdConfigRequest uint8 = 0xc7` 与 `IsConfigRequest(Frame) bool` 供 Gateway 识别老主板或触发补发。

### 4.2 模拟器扩展（`internal/simulator/dc589`）

1. `runner.go` 与 `control.go` 中支持保留并回显完整 33 字节参数（含 `Volume` 与 `Password`，不再在 `ParametersFromTable` 中丢弃用户设定的音量与密码）。
2. 模拟器处理 `0xA2` 除既有复位（`0x01`）外，兼容升级模式一/二（`0x02` / `0x03`）：记录目标升级 ID 并按协议模拟断开当前连接并在短暂延迟后重新执行 `A0` 注册（不发送 `A3`，与协议原文「复位或升级成功时不向平台上报 A3」一致）。
3. 保留 `0xC7` 控制事件触发能力，便于自动化测试验证设备请求参数表时 Gateway 自动下发 `0xC3`。

---

## 5. Gateway 下行编排、动态心跳融合与离线自动同步

### 5.1 会话下行等待与帧节流（`internal/gateway/session`）

1. **同步等待器（`Registry`）**：
   - 在 `Registry` 新增待回执等待映射，键为 `(board, sessionID, expectedCommand)`；支持 `SendAndWait(ctx, board, sendFrame, expectedCmd, timeout)`：
     - 调用 `Registry.Operation(board)` 获取每块主板的串行互斥锁，确保多请求并发下发不会交错争抢；
     - 通过 `Registry.Send` 写入连接并在等待通道阻塞直至收到匹配 `(board, sessionID, expectedCommand)` 的入站帧、超时或连接断开；
     - `handleInboundFrame` 在处理 `0xC4`、`0xC6`、`0xE1`、`0xA7`、`0xA3` 前先唤醒并投递给对应等待器，同时仍按既有路径将原始配置事件写入 `device_event` 供诊断溯源。
   - 对单次请求中需要连续下发多帧的场景（如 `C3 + E0 + A6`），在每帧发出之间固定间隔至少 `20 ms`，满足 DC589 协议「连续数据包间隔 15 ms」要求。

### 5.2 动态心跳配置融合（`heartbeat.go` & `session.go`）

1. 默认配置保持 `idleHeartbeatSecs = 60`、`chargingHeartbeatSecs = 15`，安全边界约束为：`idle` 范围 `[10, 300]` 秒、`charging` 范围 `[5, 60]` 秒。
2. 会话建立及心跳期间从缓存/DB 读取设备期望的 `(idle, charging)` 周期：
   - 保持 `telemetry = true` 强制开启；
   - 沿用 `heartbeatSettings` 现有安全规则：放宽周期立即放宽读超时，收紧周期必须等设备回执同一 `session` 的 `A7(0)` 后再收紧读超时；收到拒绝后遵循 1 分钟退避，不进入紧循环。

### 5.3 离线自动同步与 `0xC7` 响应

1. `gateway/store` 新增配置状态读写方法（仅操作 `device_config_state` 与在充状态查询，不引用 Central 包）。
2. 当设备完成 `A0 → A1` 注册接入会话，或会话循环中收到设备主动发送的 `0xC7`（请求平台参数表）时：
   - 通过 `Registry.SpawnTask` 在后台任务池触发一次 `SyncDeviceConfig(ctx, board, forceLocal)`（与 `Registry.CloseAndWaitTasks` 优雅退出集成）：
     - 单次合法 `0xC7` 触发且存在期望本地参数（含已同步状态）时主动补发一次 `0xC3` 满足旧固件「联网以平台为准」要求；同时通过 `Registry.TryAcquireC7Sync` 对在途配置同步及 3 秒短防抖窗口内的重复 `0xC7` 做合并去重，避免连续排队争抢 `Operation` 锁；
     - 登录重连触发时，仅补发处于 `pending` 状态的 `local`、`remove_power`、`heartbeat` 子项；**处于 `failed` 状态的子项不自动重发**，防止协议越界被板子反复拒绝形成死循环。
     - 配置同步持有 `Operation` 期间标记 `configSyncActive`，入站 `0xA4` 心跳仅更新在充态而不并行直发 `0xA6`，待队列中 `0xA6` 收到设备 `0xA7` 接受回执后再刷新会话运行期心跳周期；中途因上下文超时或取消退出时，若已有子项完成设备交互则使用独立短超时上下文落库中间进度，避免已确认子项丢失。
   - 回写 `device_config_state` 时严格携带条件 `WHERE device_id = ? AND desired_version = ?`：若写回期间管理员再次修改了期望配置（`desired_version` 已推进），当前异步任务结果自动丢弃，避免旧版本结果覆盖新版本状态。

### 5.4 Gateway 内网 HTTP 接口（`internal/gateway/internalapi`）

在受 `X-Service-Token` 保护的 `/api/v1/internal` 路由器上新增 3 个接口：

1. `POST /api/v1/internal/devices/{device_id}/config/read`：
   - 检查设备是否在线；依次发送 `0xC5`（等待 `0xC6`）与 `0xE0` 查询（等待 `0xE1`）；
   - 将解析出的实机值写入 `device_config_state.reported_*` 并返回最新快照（若 `0xC6` 成功但后续等待取消或旧固件未响应/拒绝 `0xE0`，仍保存 `0xC6` 本地参数快照）；设备离线返回 `409`（业务冲突码明确提示设备离线）。
2. `POST /api/v1/internal/devices/{device_id}/config/sync`：
   - 读取 `device_config_state` 中 `desired_version` 与 `desired_config_json`；若设备离线返回 `202` 或结构化结果告知已保留为待同步；
   - 若在线，按子项（`C3` / `E0` / `A6`）逐项下发并等待回执，按 `desired_version` 条件更新子项同步状态与总同步状态，返回每项执行结果；若单帧设备超时，对应子项保留为 `pending` 并记录超时信息以便下次重连继续同步。
3. `POST /api/v1/internal/devices/{device_id}/remote-control`：
   - 入队前与会话写路径上通过 `SendAndWaitWithGuard` 二次核验设备在线，并查询 `device_port`（在充或被订单占用）、`active_port_charge` 与未结束的在途 `charge_command`（`pending`/`sent`/`stopping`，排除终态 `acked`）及会话实时 `IsCharging` 状态；**存在任何在充信号时取消写帧并返回 `409` 拒绝执行**（不关闭设备会话）；
   - 发送 `0xA2`（最多等待 1.5 秒观察是否返回 `0xA3`：按协议复位/升级成功时设备不会回复 `A3` 而是直接断线重连，因此 TCP 写入成功并正常等待窗口结束或断开均视作指令已成功送达）。

---

## 6. Central 业务用例与 Admin REST API

### 6.1 领域用例（`internal/domain/device`）

新增 `config_types.go`、`config_store.go` 与 `config_gateway.go`，职责如下：

- **规范化与全字段校验**：复核 `LocalConfigSpec`（与 `dc589.NewParameters` 共用协议规则）、`RemovePowerDeciWatts`（`0..9999`，且禁止 `0xFFF1`，默认 `0`）、`IdleHeartbeatSeconds`（`10..300`）、`ChargingHeartbeatSeconds`（`5..60` 且不大于空闲心跳），以及 `RemoteControlRequest`（`reset` / `upgrade_mode_1` / `upgrade_mode_2` 与可选 1–8 字节可见 ASCII `upgrade_id`）。
- **审计脱敏助手**：序列化 `before` / `after` 配置快照供 `audit.AppendCtx` 使用前，统一将 `local.password` 掩码替换为 `"******"`（避免凭证泄露到审计日志与操作记录）。
- **单设备读取/保存/重连重试/远程控制**：
  - 所有操作先在 `READ COMMITTED` 事务内执行 `identity.LockManagementProfileCtx` 核对 `PermDeviceRead` 或 `PermDeviceOperate`，再锁设备与 `scope.LockCtx` 复核站点/厂商数据范围。
  - 保存期望配置：校验 `expected_desired_version`（首次初始化为 `0`），递增 `desired_version`，重置 `sync_status = pending`，事务提交写入审计日志后再调用 Gateway `/config/sync`；若 Gateway 不可用或设备离线，不回滚已提交的期望配置（明确返回「已保存期望配置，设备离线待上线同步 / 同步状态可重试」）。
  - `0xA2` 远程控制在事务/前置核验阶段同步查询 `device_port`、`active_port_charge` 与在途 `charge_command`（不含历史 `acked`）及在线状态，拦截一切在充或离线请求，并写入高危审计事件 `device.remote_control`（被在充/离线/网关拒绝的高危操作同样写入 `accepted: false` 审计与失败原因）。
- **模板 CRUD 与快照批量下发**：
  - 模板列表、详情、新建、编辑（`FOR UPDATE` + `AND updated_at = ?` 乐观锁与 `RowsAffected` 核验）、软删除；模板与全局配置同样校验协议合法性且不限制站点范围（需持有 `device.read` / `device.operate`）。
  - 批量下发接口支持两种目标选择器（二选一）：`device_ids`（最多 100 台）或 `station_id`（按该站点当前所有未删除且在管理员 `scope` 内的有效设备展开，超出上限时明确报错提示分批）；参数来源支持直接传完整配置或指定 `template_id`（服务器端按当前模板内容拍下快照，记录 `source_template_id` 与 `source_template_name`）；单个事务批量更新所选设备的 `device_config_state`（含整批审计或逐设备审计摘要）后，对在线设备使用有界并发（例如最大并发 `5`）调用 Gateway `/config/sync`，返回逐台设备执行结果汇总。

### 6.2 Admin REST API（`internal/central/adminapi`）

在 [routes.go](../backend/internal/central/adminapi/routes.go) 挂载以下接口（处理器归属新建 `device_configs.go`）：

| 方法与路径 | 权限 | 说明 |
| --- | --- | --- |
| `GET /api/v1/admin/devices/{id}/config` | `device.read` | 获取单设备期望配置、实机最新快照、版本与各项同步状态 |
| `PUT /api/v1/admin/devices/{id}/config` | `device.operate` | 保存设备期望配置并在设备在线时立即下发同步 |
| `POST /api/v1/admin/devices/{id}/config/read` | `device.read` | 触发 Gateway 向在线设备发送 `0xC5` + `0xE0` 实时读取并刷新快照 |
| `POST /api/v1/admin/devices/{id}/config/retry` | `device.operate` | 对已有期望配置重新触发下发同步（用于离线恢复或失败排错后重试） |
| `POST /api/v1/admin/devices/{id}/remote-control` | `device.operate` | 在线且无在充端口时下发 `0xA2` 复位或 OTA 升级指令 |
| `GET /api/v1/admin/device-param-templates` | `device.read` | 分页查询设备参数模板列表 |
| `GET /api/v1/admin/device-param-templates/{id}` | `device.read` | 查看单个参数模板详情 |
| `POST /api/v1/admin/device-param-templates` | `device.operate` | 新建设备参数模板 |
| `PUT /api/v1/admin/device-param-templates/{id}` | `device.operate` | 编辑设备参数模板（不主动推向历史已套用设备） |
| `DELETE /api/v1/admin/device-param-templates/{id}` | `device.operate` | 软删除设备参数模板 |
| `POST /api/v1/admin/devices/batch-config` | `device.operate` | 按多选设备或按站点批量套用模板/自定义参数快照 |

---

## 7. 前端双端交互设计（`frontend/admin-web`）

遵循“桌面端 + 移动端 H5 同步交付、桌面端零回归”的原则：

### 7.1 共享校验与 API 模块

- 新增 `src/api/deviceConfig.ts`：封装设备参数读取、保存、实机拉取、重试、`0xA2` 远程控制、模板 CRUD 与批量下发接口及 TypeScript 类型。
- 新增 `src/utils/deviceConfig.ts`：前后端一致的分 section 参数校验器（五档功率非零递增与 0.1 W 精度、第 1 档 100% 比例约束、温度关闭/`50..100`、心跳上下限、移除检测功率非 `0xFFF1`、升级 ID ASCII 校验）、初始表单预填解析器（无期望配置时优先采用实机快照，无快照才回退平台默认值）、以及「期望值 vs 实机值」差异对比辅助函数。

### 7.2 桌面端界面

1. **单设备参数设置抽屉（`src/pages/DeviceConfigDrawer.tsx`）**：
   - 在 [Devices.tsx](../frontend/admin-web/src/pages/Devices.tsx) 操作列新增「参数设置」按钮（`device.read` 可查看与实机读取，`device.operate` 可保存、重试与控制）。
   - 顶部状态横幅：显示整体同步状态标签、来源模板名称（若有）、期望版本号与最近错误码/原因，提供「从实机读取」「重新下发」「导入模板」按钮。
   - 无期望配置时：若已有实机快照则优先以实机快照预填表单；若期望配置与实机快照均为空，显式提示建议先读取实机参数并在点击「保存并下发」时弹出首次整表覆盖二次确认；所有字段级与跨字段校验失败均自动展开对应折叠分组。
   - 分组表单（`Collapse` / 分区卡片）：
     - **基础与安全保护**：运行模式、音量（0–8 滑块/数字输入）、充满自停、浮充功率（W）、浮充时间（秒）、拔除时间（秒）、移除检测功率（W，`0xE0`）、温度保护（关闭开关 + 50–100℃）、分体板密码（密码输入框支持显隐）。
     - **本地消费（投币/刷卡）**：本地投币一次时间/电量、本地刷卡一次时间/电量、刷卡扣费金额（元，0.1 元步进）、刷卡退费开关。
     - **五档功率与折扣比例**：1–5 档表格式联动行（1 档比例锁定 `100%`），带递增实时错误提示。
     - **心跳周期（`0xA6`）**：空闲心跳间隔（秒）、充电中心跳间隔（秒），外加只读锁定的「端口状态上传：已强制开启（保障功率曲线采样）」。
   - 若实机快照存在且与期望值存在差异，在对应分组或字段下方温和提示「实机当前值：xxx」，方便运营一键采纳或覆盖下发。
   - **远程控制区（`0xA2` 危险区）**：支持「远程复位」「版本更新（模式一）」「版本更新（模式二）」及升级 ID（选填）表单；存在在充端口或设备离线时按钮禁用并给出明确提示；提交时弹出强确认框提示「复位/升级成功时设备将直接断开并重启重连，不会回复应答帧」。
2. **批量套用能力（`Devices.tsx`）**：
   - 支持表格多选设备或点击「按站点批量下发」，弹出配置模态框选择已有「参数模板」或临时编辑参数，清晰提示「在线设备将立即下发，离线设备将记为待同步，上线后自动补发；此操作不影响后续修改模板」，提交后展示逐台执行结果清单（存在失败或带异常说明的待同步设备时使用告警提示并标示「待同步（异常）」）。
3. **独立菜单「设备参数模板」（`src/pages/DeviceParamTemplates.tsx`）**：
   - 在 [navConfig.ts](../frontend/admin-web/src/routes/navConfig.ts) 与「设备」同级新增 `{ key: '/device-param-templates', label: '参数模板', permission: 'device.read' }`（图标在 [navIcons.tsx](../frontend/admin-web/src/routes/navIcons.tsx) 同步注册），支持模板的新建、编辑、复制、删除与「套用到站点设备」快捷弹窗。

### 7.3 移动端 H5 界面

1. **`MobileDevices.tsx`**：每张设备卡片操作区补充「参数」入口；顶部工具栏与站点嵌入工作台均提供「批量」入口打开 `BottomSheet`（支持按站点选择或从已加载列表多选设备后套用模板，展示逐台执行结果及异常提示）。
2. **全屏参数工作流（`src/mobile/pages/MobileDeviceConfig.tsx`）**：使用 `MobileDetailView` 承载，顶部折叠/切换分组胶囊（`基础安全`、`本地消费`、`五档功率`、`心跳与控制`），支持无期望配置优先填充实机快照、首次盲写 `MobileConfirmSheet` 二次确认与校验失败自动切回对应分组 Tab；吸底操作条固定「从实机读取」「保存并下发」，`0xA2` 远程控制统一经 `MobileConfirmSheet` 二次确认且实时显示在线/在充拦截说明。
3. **移动端模板页（`src/mobile/pages/MobileDeviceParamTemplates.tsx`）**：在 `MobileHub.tsx` 「设备与站点」分组中与「设备管理」同级展示，支持卡片流查看、创建/编辑/复制抽屉及按站点批量应用。

---

## 8. 分阶段实施计划与验证矩阵

为保证变更可控、测试充分，按以下 4 个阶段递进推进（对应 Issue 编号在创建后回填）：

| 阶段 | 范围与核心交付 | 关联 Issue | 核心验证方法 |
| --- | --- | --- | --- |
| 阶段 1 | 数据库迁移 `0024_device_config`、DC589 协议层 33 字节 / `E0` / `A2` / `C7` 扩展、Simulator 联调闭环 | [#210](https://github.com/Yangshifu1024/WattHarbor/issues/210) | `cd backend && make check` + `bash scripts/db/test-integration.sh`（空库与 `0023→0024` 升级校验）+ 协议/模拟器单测 |
| 阶段 2 | Gateway 会话下行等待器、20ms 节流、动态心跳融合、上线/`C7` 自动补发及内网 HTTP API | [#211](https://github.com/Yangshifu1024/WattHarbor/issues/211) | `cd backend && make check` + Gateway + Simulator TCP 端到端集成测试（在线实时读写、离线重连/`C7` 补发、`C4`/`FFF1` 拒绝不重试、在充拦截 `A2`） |
| 阶段 3 | Central `domain/device` 用例、参数模板 CRUD、快照批量下发、Admin REST API、审计脱敏与契约测试 | [#212](https://github.com/Yangshifu1024/WattHarbor/issues/212) | `cd backend && make check && make test-contract` + `bash scripts/db/test-integration.sh`（RBAC、DataScope 跨站点隔离、并发乐观锁、脱敏审计验证） |
| 阶段 4 | Admin-Web 桌面端与移动端 H5 全量实现、路由导航图标补齐及前端组件单测 | [#213](https://github.com/Yangshifu1024/WattHarbor/issues/213) | `cd frontend/admin-web && npm test && npm run lint && npm run build` + 本地连接真实或模拟器全链路验收 |
