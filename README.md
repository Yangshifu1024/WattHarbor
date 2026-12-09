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

这些能力按当前代码归纳；真实支付、实机与外部平台的接入边界见[当前边界](#当前边界)。

阅读入口：[本地运行](#本地运行) · [应用与代码](#应用与代码) · [核心业务流程](#核心业务流程) · [接口与业务约定](#接口与业务约定) · [开发与验证](#开发与验证) · [镜像与版本发布](#镜像与版本发布) · [生产部署与维护](#生产部署与维护)。

## 仓库结构

- `backend/`：Go 工作区交付 Gateway、Central 与 Simulator。迁移 SQL 在 `backend/migrations/`，发布镜像定义见 [Dockerfile](deploy/docker/Dockerfile)。
- `frontend/admin-web/`、`frontend/user-h5/`、`frontend/miniprogram/`：运营后台（React）、用户端 H5（React）与原生微信小程序。
- `deploy/`：Compose 编排（`composer/compose.dev.yaml`、`composer/compose.prod.yaml`）、镜像构建定义（`docker/Dockerfile`、`docker/docker-bake.hcl`）及 `caddy/` 配置。
- 仓库根：`scripts/`（数据库与发布运维脚本）、`docs/`（`protocols/` 协议规范）与根 [Makefile](Makefile)。

## 本地运行

开发栈需要运行 Linux 容器的 Docker、Compose v2 和 Node.js 24。以下命令从仓库根目录执行。

```sh
make dev-up
# 等待服务就绪后准备厂商、站点、两台设备和测试方案
cd backend && go run ./cmd/central dev-prepare
```

也可直接使用 `docker compose -f deploy/composer/compose.dev.yaml up -d --build --wait --remove-orphans`。首次启动会安装前端依赖、编译后端并初始化空库；启动和数据准备均保留已有数据及配置。

| 入口 | 本地地址 |
| --- | --- |
| 运营后台 | http://127.0.0.1:5173/admin/ |
| 用户 H5 | http://127.0.0.1:5174/ |
| Central HTTP | `127.0.0.1:8080`（用户、后台、支付回调、健康检查） |
| DC589/TCP | `127.0.0.1:9100` |
| MySQL | `127.0.0.1:3306` |
| Redis Cache / Stream | `127.0.0.1:6379` / `6380` |

开发后台默认账号为 `admin / ChangeMe!Admin2026`，H5 测试账号为 `tester-1`。后台引导只在账号表为空时执行。准备脚本读取当前进程的 `ADMIN_BOOTSTRAP_USER`、`ADMIN_BOOTSTRAP_PASSWORD`，不自动加载 `.env`；已有账号改密后须传入有效凭证。

开发栈使用开发登录和模拟支付，模拟支付仍走订单、设备、结算和退款流程。修改后端源码后重新构建应用容器：

```sh
docker compose -f deploy/composer/compose.dev.yaml up -d --build --wait gateway central
```

### 模拟器

准备设备后，使用 `backend/go.mod` 指定的 Go 工具链。以下命令分别在两个终端运行（先确保仓库根下存在 `.tmp/` 目录）。

```sh
mkdir -p .tmp
cd backend && go run ./cmd/simulator --board-id 5348240514082652 --ports 2 --control 127.0.0.1:9190 --state-file ../.tmp/simulator-1-5348240514082652.json --tui
cd backend && go run ./cmd/simulator --board-id 5348240514082653 --ports 2 --control 127.0.0.1:9191 --state-file ../.tmp/simulator-2-5348240514082653.json --tui
```

两个实例对应设备 `5348240514082652`、`5348240514082653`，控制端口为 `9190`、`9191`，状态保存在各自的 `.tmp/` 文件。模拟器只连接已开通设备；端口数须与后台一致。

联调顺序：确认设备在线 → 用户选择端口和套餐 → 模拟付款 → 调整功率或刷卡 → 停止充电 → 核对计量、账单、退款及钱包流水。TUI 用 `m` 打开菜单、`Tab` 切页、`q` 退出；无界面 HTTP 控制和参数见 [Go 模拟器](backend/internal/simulator/dc589/) 与 `./bin/simulator --help`。

## 应用与代码

| 应用 | 职责 |
| --- | --- |
| [Gateway](backend/cmd/gateway/) | DC589/TCP 设备接入、会话、控制指令、计量、设备回执与设备事件发布 |
| [Central](backend/cmd/central/) | 用户和后台 API（`adminapi` / `userapi` / `internalapi` 三个接口面互不引用）、设备授权、方案、充电业务、资金、审计、导出及后台任务 |
| [Simulator](backend/cmd/simulator/) | 通过真实 TCP 帧模拟 DC589，提供 TUI、HTTP 控制和状态恢复 |

Central 与 Gateway 通过内网 HTTP 交换命令及事件。两个应用均有健康检查和 Prometheus 指标。开发与生产统一使用 `wattharbor` 单库。

```mermaid
flowchart LR
    HTTP["管理后台 / H5 / 小程序 / 支付通知"] --> Caddy["Caddy · HTTPS"]
    Caddy -->|"公开 API"| Central["Central"]
    Caddy -->|"/admin/"| AdminWeb["运营后台"]
    Caddy -->|"/h5/"| UserH5["用户 H5"]
    Device["DC589 设备／Simulator"] <-->|"TCP 9100"| Gateway["Gateway"]
    Central <-->|"内网 HTTP"| Gateway
    Central --> Database[("MySQL")]
    Gateway --> Database
    Central --> Cache[("Redis Cache")]
    Central --> Stream[("Redis Stream")]
    Gateway --> Stream
```

后端按“进程即组合根 + 业务模块”组织，依赖方向由 [架构守卫测试](backend/internal/archtest/arch_test.go) 在 `make check` 中断言：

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

维护规则见 [AGENTS.md](AGENTS.md)。

## 核心业务流程

以下 Mermaid 图可在支持 Mermaid 的 Markdown 阅读器中渲染，描述当前已装配的业务链路。流程图展示条件分支，泳道图和时序图展示责任归属；图中的受理、确认、结算和到账各有独立证据。具体计量、金额、权限及重试条件以 Go 源码与契约测试为准。

### 1. 运营准备与方案发布

运营人员先开通设备和端口，再发布兼容该协议的方案。模板应用时复制配置；设备独立方案整体覆盖站点默认方案，撤销覆盖后恢复继承。发布新版本只影响后续购买，历史订单继续使用冻结快照。

```mermaid
flowchart TD
    Setup["维护厂商、站点、设备及端口"] --> Scheme["选择模板或编写完整方案"]
    Scheme --> Target["选择站点默认或设备独立配置"]
    Target --> Check{"权限、数据范围、版本与协议能力通过？"}
    Check -->|"否"| Correct["修正配置或处理版本冲突"]
    Correct --> Scheme
    Check -->|"是"| Publish["同事务保存规则版本、发布记录和审计"]
    Publish --> Effective{"设备有独立方案？"}
    Effective -->|"有"| Override["使用设备完整方案"]
    Effective -->|"无"| Inherit["使用站点默认方案"]
    Override --> Offers["生成可购买套餐"]
    Inherit --> Offers
    Offers --> Snapshot["新付款意图冻结套餐与价格"]
    Snapshot --> History["订单结算使用原快照"]
```

实现入口：[方案发布](backend/internal/central/adminapi/pricing.go)、[扫码支付准备](backend/internal/domain/payment/checkout.go)。发布方案不下发充电指令；设备禁用阻止新购买和加时，已有订单仍可停止、结算及退款。

### 2. 用户扫码到完成

用户可匿名扫码、选端口及浏览套餐，支付前才要求登录。设备码进入端口选择，端口码直接定位插口；金额和套餐由服务端确定。

```mermaid
flowchart TD
    Scan["扫码：设备码 / 端口码 / HTTPS 二维码"] --> Kind{"识别结果"}
    Kind -->|"设备"| Port["选择端口"]
    Kind -->|"端口"| Offers["匿名查询有效套餐"]
    Port --> Offers
    Offers --> Select["选择金额、时长或电量套餐"]
    Select --> Login{"已登录？"}
    Login -->|"否"| Auth["登录后继续原选择"]
    Auth --> Checkout["重新校验端口与套餐，创建付款意图"]
    Login -->|"是"| Checkout
    Checkout --> Pay["发起支付，等待可信付款确认"]
    Pay --> Start["创建已支付订单，异步派发启动"]
    Start --> Result{"设备启动结果"}
    Result -->|"明确成功"| Charging["充电中：订单曲线与预估费用"]
    Result -->|"明确拒绝"| Refund["按原支付来源退款"]
    Result -->|"未知"| Pending["保留占用，等待回执或补偿确认"]
    Charging --> Stop["主动停止 / 自动停止 / 设备自行结束"]
    Stop --> End["保存结束回执与最终计量"]
    End --> Billing["按冻结方案结算；证据不足转人工复核"]
    Billing --> View["查看确认费用、账单及退款状态"]
```

支付取消、失败或尚未确认时不启动设备；付款意图过期后收到付款则登记退款。启动结果未知时不会直接认定失败或再次发送新的启动指令。实时费用是预估值，最终费用来自有效结算回执。

### 3. 支付确认与设备启动时序

此图以微信支付的正常路径为例；开发模拟支付复用业务回调逻辑。`scan/start` 的响应是付款准备结果，客户端支付成功仍须等待服务端确认。

```mermaid
sequenceDiagram
    autonumber
    participant App as 用户端
    participant U as user
    participant Pay as 支付渠道
    participant W as worker
    participant C as central
    participant G as gateway
    participant D as 设备
    App->>U: 提交请求 UUID、端口与套餐
    U->>U: 保存付款意图、价格快照及端口预占
    U->>Pay: 准备预支付参数
    Pay-->>U: 返回支付参数
    U-->>App: 返回付款准备结果
    App->>Pay: 确认付款
    Pay->>U: 服务端付款通知
    U->>U: 验签解密，核对身份、单号与金额
    alt 付款意图有效
        U->>U: 同事务确认支付、创建订单、保存快照与 Outbox
        U-->>Pay: 确认通知已处理
        W->>C: 读取持久的已支付待启动订单
        C-->>W: 返回待启动订单
        W->>G: 按原订单号请求启动
        G->>C: 核对订单启动授权
        C-->>G: 返回授权与冻结参数
        G->>G: 先保存 START 命令与物理端口占用
        G->>D: 下发启动指令
        D-->>G: 明确启动回执
        G->>G: 持久化启动结果
        W->>G: 读取启动结果
        W->>C: 提交原命令对应的回执
        C->>C: 幂等确认 charging 或登记拒绝退款
        App->>U: 查询订单及充电状态
        U-->>App: 返回已确认状态
    else 付款已过期
        U->>U: 确认到账并登记自动退款，不创建启动订单
        U-->>Pay: 确认通知已处理
    end
```

实现入口：[付款回调](backend/internal/central/userapi/wallet_payments.go)、[付款后启动派发](backend/internal/domain/charging/start.go)、[网关启动](backend/internal/gateway/internalapi/start_stop.go)、[启动结果](backend/internal/domain/charging/sync.go)。启动受理及 TCP 写入成功均不代表设备已开始充电。

### 4. 停止、结束同步与计费

用户停止经 user 调用 gateway；自动停止由 worker 触发 central 判断，再请求 gateway。预算、时长或主动停止首次确定计费截止点，迟到的物理停机不增加截止点之后的费用。设备也可自行结束并上报。

```mermaid
sequenceDiagram
    autonumber
    participant U as user / 用户端
    participant W as worker
    participant C as central
    participant G as gateway
    participant D as 设备
    alt 用户主动停止
        U->>G: 请求停止指定订单
        G->>C: 校验归属、状态并冻结计费截止
        C-->>G: 返回停止授权
    else 自动停止条件满足
        W->>C: 触发自动停止检查
        C->>G: 获取订单观测证据
        G-->>C: 返回设备观测
        C->>C: 核对预算、时长或持续零功率
        C->>G: 请求停止指定订单
        G->>C: 核对停止授权与计费截止
        C-->>G: 返回停止授权
    end
    G->>G: 保存 STOP 命令及重试状态
    G->>D: 下发停止指令
    D-->>G: 结束事件与计量
    G->>G: 持久化结束事件
    W->>G: 读取事件、核对原 START 并冻结结束请求
    W->>C: 提交结束回执及最终计量
    C->>C: 同事务保存回执、结束状态及计费任务
    C-->>W: 确认结束请求已保存
    W->>G: 释放该订单占用并标记事件
    W->>C: 派发持久计费任务
    alt 计量与价格证据有效
        C->>C: 计算费用、幂等入账、保存回执与差额退款
        C->>C: 根据已入账回执生成账单
    else 计量不足、矛盾或价格无效
        C->>C: 转人工复核，保留来源与原因
    end
    Note over U,C: 用户查询订单，分别展示确认费用与退款进度
```

实现入口：[自动停止](backend/internal/domain/charging/stop.go)、[结束同步](backend/internal/domain/charging/sync.go)、[计费调度](backend/internal/domain/charging/billing.go)。持续零功率须至少 1 分钟且最新观测在 30 秒内，离线和缺失读数不作为停止证据。结束同步失败保留事件与占用；账单生成失败由补发任务恢复，已确认费用不重复入账。

### 5. 差额退款与人工退款

未用差额按原支付来源返还：在线卡余额付款退回钱包，微信付款走渠道退款。人工订单退款限定已结束的微信付款订单，申请后须双人审核；审核通过后才进入自动执行。钱包充值退款也复用渠道执行链路。

```mermaid
flowchart TD
    Surplus["结算差额 / 明确启动拒绝"] --> Source{"原支付来源"}
    Source -->|"钱包余额"| Balance["同事务退回钱包，更新流水与资金状态"]
    Source -->|"微信"| Auto["保存自动退款，预留可退额度"]
    Late["过期付款到账"] --> Auto
    Manual["人工订单退款申请"] --> Review["双人审核：冻结内容并核对实时资格"]
    Review -->|"驳回"| Rejected["保存理由，不发起退款"]
    Review -->|"通过"| Auto
    Wallet["钱包充值来源退款已获准并预留"] --> Auto
    Auto --> Dispatch["worker 触发 central 执行到期退款"]
    Dispatch --> Query["按原 refund_no 查询渠道"]
    Query -->|"查无此单"| Create["使用同一退款号创建退款"]
    Query -->|"查到结果"| Result{"核对单号、交易与金额后的结果"}
    Create --> Result
    Query -->|"超时 / 异常"| Unknown["保持 processing 与预留，退避后再查"]
    Result -->|"处理中"| Unknown
    Unknown --> Dispatch
    Result -->|"明确成功"| Success["同事务确认退款回执、累计已退金额及资金状态"]
    Result -->|"明确失败"| Failed["记录失败，释放相应预留"]
    Success --> Done["显示已到账 / 部分退款"]
    Balance --> Done
```

实现入口：[结算资金入账](backend/internal/domain/charging/billing.go)、[余额退款](backend/internal/domain/refund/refunds.go)、[人工审核](backend/internal/central/adminapi/billing.go)、[渠道退款执行](backend/internal/domain/refund/refunds.go)。在途预留和已成功退款共同占用可退额度；请求受理、审核通过、`processing` 均不表示款项已退。渠道创建请求超时也进入未知结果恢复，继续查询同一退款号。

### 6. 在线卡刷卡与加时泳道

在线卡绑定用户钱包，购买方案中的时长套餐。首次刷卡生成已支付订单并走统一启动链路；同卡在充电中重刷沿用原快照追加付款和分钟数，整次加时受保护上限约束。

```mermaid
flowchart TB
    subgraph DeviceLane["用户 / 设备"]
        Swipe["放卡，设备报告刷卡"]
        Start["设备接收首次启动指令"]
        Denied["显示刷卡拒绝或余额不足"]
    end
    subgraph GatewayLane["gateway / worker"]
        Event["新报文保存事件 UUID；投递重试沿用原号"]
        Deliver["worker 提交 central 刷卡用例"]
        Send["统一付款后启动派发"]
        Reply["冻结处理结果并确认投递"]
    end
    subgraph BusinessLane["central · card / wallet"]
        Replay{"事件已处理？"}
        Original["返回原操作，不再次扣款"]
        Validate["校验事件时效、卡状态、设备及钱包"]
        Session{"端口会话与购买条件"}
        First["首次：同事务扣钱包、建支付与订单、冻结方案"]
        Extend["同卡充电中：同事务扣钱包并追加分钟数"]
        Refuse["异卡占用、余额不足、启动未确认或已到截止等：拒绝"]
    end
    Swipe --> Event --> Deliver --> Replay
    Replay -->|"是"| Original --> Reply
    Replay -->|"否"| Validate --> Session
    Session -->|"空闲且可购买"| First --> Send --> Start
    Session -->|"同卡且可加时"| Extend --> Reply
    Session -->|"不满足"| Refuse --> Denied
```

实现入口：[刷卡投递](backend/internal/domain/card/swipe.go)、[刷卡用例](backend/internal/central/internalapi/handlers.go)、[加时判断](backend/internal/domain/card/swipe.go)。新事件超过 30 秒不再扣款，已处理事件可重放原结果。加时不下发新的 B7；原生报文无事件序号，实机须保证一次放卡只上报一次，移开重刷才产生新事件。

### 7. 钱包充值与原路退款

充值由服务端可信付款回调入账；钱包退款按原充值支付单拆分，并同时预留钱包可用余额与各支付单可退额度。审核和解冻是独立操作。

```mermaid
flowchart TD
    subgraph Recharge["充值入账"]
        Pay["创建充值申请与支付单"] --> Callback["渠道付款通知，验签及业务核对"]
        Callback --> Credit["同事务确认支付、增加余额、写流水与 Outbox"]
    end
    Credit --> Use["余额可用于在线卡购买"]
    Credit --> Request["用户请求钱包退款"]
    Request --> Check{"状态、可用余额与幂等请求通过？"}
    Check -->|"否"| Reject["拒绝或返回原结果"]
    Check -->|"是"| Risk{"5 分钟内第 3 次及以后？"}
    Risk -->|"是"| Frozen["登记频次冻结，转人工风控审核"]
    Frozen --> Decision{"审核结果"}
    Decision -->|"驳回"| NoRefund["保留审核结果，不派发本次退款"]
    Decision -->|"批准"| Reserve["按充值来源拆单，冻结余额并预留可退额度"]
    Risk -->|"否"| Reserve
    Decision -.->|"另需独立解冻权限"| Release["记录解冻；其他冻结仍独立生效"]
    Reserve --> Execute["复用渠道退款查询与执行链路"]
    Execute --> Result{"渠道确认结果"}
    Result -->|"成功"| Debit["扣减对应余额，释放预留并更新退款与流水"]
    Result -->|"明确失败"| Unreserve["释放对应预留"]
    Result -->|"未知 / 处理中"| Keep["保持预留，沿原退款号查询"]
    Keep --> Execute
```

实现入口：[充值回调入账](backend/internal/domain/payment/recharge.go)、[钱包退款](backend/internal/domain/wallet/refund.go)、[风控审核与解冻](backend/internal/central/adminapi/billing.go)。可用余额为 `balance_cents - frozen_cents`；风控审核批准不自动解除钱包冻结，解除一项冻结不自动解除其他冻结。

### 8. 持久任务、Outbox 与故障恢复

数据库任务推进核心业务，Outbox 负责发布已提交的事实。付款后启动、设备结束、计费与退款不依赖 Redis 通知流推进；worker 调用所属用例，不复制计费算法或资金逻辑。

```mermaid
flowchart TD
    Business["支付 / 订单 / 设备 / 资金用例"] --> Commit["同事务保存业务状态、任务或回执及自身 Outbox"]
    Commit --> Tasks["持久业务任务 / 未同步设备结果"]
    Commit --> Outbox["未发布 Outbox"]
    Tasks --> Scan["worker 扫描与派发"]
    Scan --> Execute["调用 central / gateway 所属用例"]
    Execute --> Result{"执行或回执同步结果"}
    Result -->|"已确认"| Confirm["幂等保存回执并推进状态"]
    Result -->|"依赖失败 / 结果未知"| Retry["保留原任务、单号与预留，按策略恢复"]
    Retry --> Scan
    Result -->|"证据不足"| Review["进入人工复核"]
    Outbox --> Publish["worker 发布稳定 event_id 到 Redis Stream"]
    Publish --> Mark["发布成功后更新数据库标记"]
    Mark -->|"标记提交失败"| Outbox
    Mark -->|"提交成功"| Done["发布完成"]
```

Central 按业务用例处理刷卡、待启动、启动与结束回执、自动停机、计费和退款。Central 与 Gateway 分别发布各自的 Outbox，按稳定事件 ID 重放与去重。调度器登记表为空，Webhook、通用 DLQ 和监管投递为预留能力。[Central 装配](backend/internal/central/app.go) · [Gateway 装配](backend/internal/gateway/app.go) · [Outbox 发布](backend/internal/platform/outbox/outbox.go)

## 接口与业务约定

- 接口以 Central 的实际注册和契约测试为准。[用户路由](backend/internal/central/userapi/routes.go) · [后台路由](backend/internal/central/adminapi/routes.go) · [Central 装配](backend/internal/central/app.go)
- 普通 JSON 响应成功时返回 `code=0`。微信通知、文件和指标使用各自格式。用户与后台会话分开，内部接口使用 `X-Service-Token`。
- 金额使用整数分；用户 Snowflake ID 为十进制字符串，前端须保留精度。数据库时间按 UTC，计费日界及 DC589 本地时间按北京时间。
- 下单冻结方案与价格；启动受理、设备启动、充电结束、结算及退款到账分别确认。未知设备结果保留占用，渠道结果未知复用原退款号查询。

计价、钱包、卡、审核、权限和异步恢复的维护要求见 [AGENTS.md](AGENTS.md#数据与业务安全)，细节以对应 Go 源码与契约测试为准；设备报文见 [DC589 协议](docs/protocols/dc589.md)。

## 开发与验证

宿主机后端检查和构建使用 Go 1.27、`golangci-lint`（v2，可通过 `brew install golangci-lint` 安装）；依赖漏洞扫描可通过 `make vuln` 执行（需安装 `govulncheck`：`go install golang.org/x/vuln/cmd/govulncheck@latest`）。开发 Compose 和真库集成测试依赖 Docker；Node.js 24 仅用于前端开发与构建。

```sh
make check
make vuln
make build-all
# 启动隔离的 MySQL 和 Redis，迁移 wattharbor 单库并执行集成测试
bash scripts/db/test-integration.sh
```

默认门禁依次执行 Go 格式检查（`gofmt` / `goimports`）、静态分析（`go vet` 与 `golangci-lint`，内置 `staticcheck`）与竞态测试（`go test -race`），由持续集成兜底校验。构建产物为 `bin/gateway`、`bin/central`、`bin/simulator`。Windows 产物带 `.exe`。可运行 `make build SERVICE=central` 单独构建。

拉取请求和推送到 `main` 只运行持续集成，不发布镜像。只改 `frontend/admin-web` 时运行运营后台的测试、类型检查和编译；只改 `frontend/user-h5` 时运行用户 H5 的测试、类型检查和编译；只改 `frontend/miniprogram` 时运行原生小程序的测试和完整性校验；只改 `backend`、`Makefile` 或 `scripts/` 时运行后端门禁、契约测试和三个发布程序的编译。文档等其余改动不启动这些工作流。[后端持续集成](.github/workflows/ci-backend.yml) · [运营后台持续集成](.github/workflows/ci-admin-web.yml) · [用户 H5 持续集成](.github/workflows/ci-user-h5.yml) · [小程序持续集成](.github/workflows/ci-miniprogram.yml)

查看全部任务可运行 `make help`。`clean` 清理 `bin/`，`dev-down` 停止容器并保留开发数据卷。

真库脚本启动隔离的 MySQL 和 Redis，执行 `wattharbor` 单库迁移、Gateway 持久化、Central 调度与长订单结算用例。微信签名夹具需要 Python 3 和 `cryptography`。自备连接可按 `make help` 的用法运行 `test-integration`。DC589 契约测试使用历史 Go 实现生成的字节和状态夹具。

前端命令在对应目录执行：

| 目录 | 安装 / 开发 | 检查 / 构建 |
| --- | --- | --- |
| `frontend/admin-web` | `npm ci`、`npm run dev` | `npm test`、`npm run lint`、`npm run build` |
| `frontend/user-h5` | `npm ci`、`npm run dev` | `npm test`、`npm run lint`、`npm run build` |
| `frontend/miniprogram` | 零依赖，微信开发者工具直接打开 | `npm test`、`npm run check` |

产物为 `frontend/admin-web/dist`、`frontend/user-h5/dist`；微信小程序为纯原生代码，微信开发者工具直接导入 `frontend/miniprogram`（按 `project.config.json` 的 `miniprogramRoot: "miniprogram/"` 加载）并配置真实 AppID，本地覆盖可复制 `frontend/miniprogram/miniprogram/config.local.example.js` 为 `config.local.js`。按改动范围执行默认门禁、真库测试和前端验证。

Dependabot 每周检查 Go 模块（`go.mod`）、`admin-web` 与 `user-h5` 的 npm 依赖、GitHub Actions 和部署镜像。Go 版本和 Node.js 大版本升级时同步调整对应的构建配置。 [Dependabot 配置](.github/dependabot.yml)

## 镜像与版本发布

推送 `v<主版本>.<次版本>.<修订版本>` 标签后，GitHub Actions 才构建、联调并发布五个 `linux/amd64` 镜像。标签必须指向 `main` 的历史提交。GHCR 镜像名以 `ghcr.io/yangshifu1024/wattharbor-` 开头，后缀分别为 `central`、`gateway`、`simulator`、`admin-web` 和 `user-h5`。同一批镜像使用发布时的北京时间标签 `YYYYMMDDHHmm`（年、月、日、小时和分钟），整批回拉验证后更新各镜像的 `latest`，并追加同名版本标签。提交 SHA 写入镜像元数据。版本发布页附带该批次的时间标签、提交和 digest。分支推送不发布镜像。 [发布工作流](.github/workflows/publish-images.yml) · [GitHub Releases](https://github.com/Yangshifu1024/WattHarbor/releases)

## 生产部署与维护

生产 Compose 启动 Gateway、Central、运营后台和用户 H5。Caddy 在同一域名下提供 `/admin/`、`/h5/` 和公开 API。复制 `.env.example` 为 `.env`，填写同一次 Actions 发布的四个部署镜像引用，以及凭据与域名；连接跨机房或云数据库时按需配置 `MYSQL_CA_PATH` 启用 TLS。[生产 Compose](deploy/composer/compose.prod.yaml) · [环境变量](.env.example) · [镜像发布](.github/workflows/publish-images.yml)

```sh
docker compose --env-file .env -f deploy/composer/compose.prod.yaml config --quiet
docker compose --env-file .env -f deploy/composer/compose.prod.yaml up -d --build --wait
```

首次启动由 `central migrate` 初始化 `wattharbor` 并沿用 Goose 版本表。微信直连为 Central 挂载只读商户私钥。数据库备份、恢复与分区维护见 [backup.sh](scripts/db/backup.sh)、[restore.sh](scripts/db/restore.sh) 与 `central maintain-partitions`。

首次发布微信小程序前，须核对主体认证、备案、经营类目、微信直连商户进件、平台证书验签配置和实机验收。

## 当前边界

- 本地模拟链路不能代替真实微信商户、实机或外部平台验收。H5 支持开发登录和模拟支付；正式微信支付与手机号授权通过微信小程序。
- 内部 Outbox 和 Redis 发布已运行；Webhook、通用 DLQ、监管投递及其管理端点尚未装配。`REGULATORY_*` 是预留变量，修改值不会启用任务。
- 微信订阅消息、电子发票签发、汇付天下、自动银行出款、自动渠道账单下载、MQTT、OTA、月卡/年卡及混合支付未接入。多主体分账、提现与对账已移除。
- 公告列表只返回全局公告；站点详情另包含本站生效公告，城市定向尚未接线。
- 扫码下单可由服务端计算可用券、折扣和实付现金。支付意图保存券与折扣；回调按同一折扣核销。免时长券暂不折算现金，实付至少 1 分。差额退款不超过实付现金。

商业授权以签订合同为准。
