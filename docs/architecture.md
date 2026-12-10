# 系统架构与业务约定

## 应用与系统拓扑

| 应用 | 职责 |
| --- | --- |
| [Gateway](../backend/cmd/gateway/) | DC589/TCP 设备接入、会话、控制指令、计量、设备回执与设备事件发布 |
| [Central](../backend/cmd/central/) | 用户和后台 API（`adminapi` / `userapi` / `internalapi` 三个接口面互不引用）、设备授权、方案、充电业务、资金、审计、导出及后台任务 |
| [Simulator](../backend/cmd/simulator/) | 通过真实 TCP 帧模拟 DC589，以单进程 Web 控制台（`/simulator/`）管理多台设备并实时观测协议交互 |

Central 与 Gateway 通过内网 HTTP 交换命令及事件。两个应用均有健康检查和 Prometheus 指标。开发与生产统一使用 `wattharbor` 单库。

```mermaid
flowchart LR
    HTTP["管理后台 / H5 / 小程序 / 支付通知"] --> Caddy["Caddy · HTTPS"]
    Caddy -->|"公开 API"| Central["Central"]
    Caddy -->|"/admin/"| AdminWeb["运营后台"]
    Caddy -->|"/h5/"| UserH5["用户 H5"]
    Caddy -->|"/simulator/"| Simulator["设备模拟器"]
    Device["DC589 设备／Simulator"] <-->|"TCP 9100"| Gateway["Gateway"]
    Central <-->|"内网 HTTP"| Gateway
    Central --> Database[("MySQL")]
    Gateway --> Database
    Central --> Cache[("Redis Cache")]
    Central --> Stream[("Redis Stream")]
    Gateway --> Stream
```

## 后端目录分层

后端按“进程即组合根 + 业务模块”组织，依赖方向由 [架构守卫测试](../backend/internal/archtest/arch_test.go) 在 `make check` 中断言：

| 目录 | 职责 |
| --- | --- |
| `backend/cmd/` | 三个入口，只解析参数并调用进程包 |
| `backend/internal/central/` | Central 组合根，及 `adminapi`（`/api/v1/admin/*`）、`userapi`（`/api/v1/user/*`）、`internalapi`（供 Gateway 调用）三个接口面 |
| `backend/internal/gateway/` | Gateway 组合根，及 `tcp`、`session`、`command`、`store`、`eventout`、`ops`、`internalapi`、`centralclient` |
| `backend/internal/domain/` | Central 业务模块（身份、站点设备、计费、充电、在线卡、支付、退款、钱包、发票、营销、工单、告警、公告、评价、审计、导出） |
| `backend/internal/integration/` | 外部系统适配器：微信小程序登录、支付渠道（微信支付与模拟） |
| `backend/internal/platform/` | 无业务语义的基础设施：MySQL、Redis、迁移、指标、HTTP 信封与服务启动、Outbox、调度、ID 生成 |
| `backend/internal/kit/` | 零 I/O 纯工具 |
| `backend/internal/protocol/`、`backend/internal/simulator/` | DC589 协议编解码与模拟器 |
| `backend/internal/devtools/` | 仅开发与验收使用的示例数据 |

维护规则见 [AGENTS.md](../AGENTS.md)。

## 接口与业务约定

- 接口以 Central 的实际注册和契约测试为准。[用户路由](../backend/internal/central/userapi/routes.go) · [后台路由](../backend/internal/central/adminapi/routes.go) · [Central 装配](../backend/internal/central/app.go)
- 普通 JSON 响应成功时返回 `code=0`。微信通知、文件和指标使用各自格式。用户与后台会话分开，内部接口使用 `X-Service-Token`。
- 金额使用整数分；用户 Snowflake ID 为十进制字符串，前端须保留精度。数据库时间按 UTC，计费日界及 DC589 本地时间按北京时间。
- 下单冻结方案与价格；启动受理、设备启动、充电结束、结算及退款到账分别确认。未知设备结果保留占用，渠道结果未知复用原退款号查询。
- 后台订单列表、详情、过程、导出与订单退款使用相同的数据范围。站点归属取用户和设备均与订单一致的支付意向，厂商归属取当前设备资料。有限定时，缺少对应归属的历史订单不在可见范围内。
- 发票申请以扣除优惠后的充电费用和扣除成功及在途退款后的实付金额中较低者为准。财务批准前再次核对可开票金额，退款导致原金额超出上限时须驳回。申请被驳回后可用新请求号重提，原请求号重放返回原申请的金额和当前审核状态。
- 设备电量套餐按设备结束计量收费。平台按电量收费时，只有实测分段覆盖全程、截止点之后电量全部为零且分段之和与结束总量一致，才自动截短。协议读数达到 65535 Wh 或与有效心跳矛盾时先进入计量复核。

计价、钱包、卡、审核、权限和异步恢复的维护要求见 [AGENTS.md](../AGENTS.md#数据与业务安全)，细节以对应 Go 源码与契约测试为准；设备报文见 [DC589 协议](protocols/dc589.md)，业务链路图见 [核心业务流程](business-flows.md)。

后台修改管理员账号时，在事务内按目标账号的当前角色复核管理权限。管理员代为更换验证器时，新密钥保留五分钟，原验证器持续有效。确认成功后同时启用新密钥并撤销目标账号的旧会话。[后台账号管理](../backend/internal/central/adminapi/accounts.go)

## 当前边界

- 本地模拟链路不能代替真实微信商户、实机或外部平台验收。H5 支持开发登录和模拟支付；正式微信支付与手机号授权通过微信小程序。
- 内部 Outbox 和 Redis 发布已运行；Webhook、通用 DLQ、监管投递及其管理端点尚未装配。`REGULATORY_*` 是预留变量，修改值不会启用任务。
- 微信订阅消息、电子发票签发、汇付天下、自动银行出款、自动渠道账单下载、MQTT、OTA、月卡/年卡及混合支付未接入。多主体分账、提现与对账已移除。
- 公告列表只返回全局公告；站点详情另包含本站生效公告，城市定向尚未接线。
- 扫码下单可由服务端计算可用券、折扣和实付现金。支付意图保存券与折扣；回调按同一折扣核销。免时长券暂不折算现金，实付至少 1 分。差额退款不超过实付现金。

后台财务范围以可核对的充电订单为关联。钱包充值以及缺少可信订单关联的记录仅对全局数据范围可见。看板的范围内用户累计以曾有可见订单的人为准，新增用户按这些用户在北京时间当日注册统计。厂商范围的站点指标与站点导出包含至少有一台该厂商有效设备的站点，共享站点的其他厂商设备和订单按各自范围过滤。

高敏后台写操作先锁管理员账号并复核实时权限，再锁数据范围。范围表外键使第一次添加范围也等待该管理员账号的事务锁。迁移保留原数据，存在指向不存在管理员的历史范围行时会中止升级。
