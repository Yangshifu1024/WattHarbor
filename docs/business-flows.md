# 核心业务流程

以下 Mermaid 图可在支持 Mermaid 的 Markdown 阅读器中渲染，描述当前已装配的业务链路。流程图展示条件分支，泳道图和时序图展示责任归属；图中的受理、确认、结算和到账各有独立证据。时序图中的逻辑参与者对应关系为：`user` 为 Central 用户接口面 `userapi`，`worker` 为 Central 后台任务循环，`central` 为 Central 领域用例与内部接口面，`gateway` 为设备接入网关。具体计量、金额、权限及重试条件以 Go 源码与契约测试为准。

目录：[1. 运营准备与方案发布](#1-运营准备与方案发布) · [营销活动规则](#营销活动规则) · [2. 用户扫码到完成](#2-用户扫码到完成) · [3. 支付确认与设备启动时序](#3-支付确认与设备启动时序) · [4. 停止、结束同步与计费](#4-停止结束同步与计费) · [5. 差额退款与人工退款](#5-差额退款与人工退款) · [6. 在线卡刷卡与加时泳道](#6-在线卡刷卡与加时泳道) · [7. 钱包充值与原路退款](#7-钱包充值与原路退款) · [8. 持久任务、Outbox 与故障恢复](#8-持久任务outbox-与故障恢复)

## 1. 运营准备与方案发布

运营人员先开通设备和端口，再发布兼容该协议的方案。模板应用时复制配置；设备独立方案整体覆盖站点默认方案，撤销覆盖后恢复继承。发布新版本只影响后续购买，历史订单继续使用冻结快照。

报修指派使用该工单的巡检人员选项。服务器校验指派权限和操作者的工单范围，只提供已启用、具备故障处理权限且覆盖该设备的账号编号与名称。确认派单时再次校验被指派人的权限和设备范围。[报修工单用例](../backend/internal/domain/fault/faults.go)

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

实现入口：[方案发布](../backend/internal/central/adminapi/pricing.go)、[扫码支付准备](../backend/internal/domain/payment/checkout.go)。发布方案不下发充电指令；设备禁用阻止新购买和加时，已有订单仍可停止、结算及退款。

### 营销活动规则

运营后台允许创建已接入触发链路的活动规则。活动创建接口拒绝邀请有奖。历史邀请规则仍可分页查询，更新接口仅允许将其停用，即使原奖励券已停用或缺少配置，也能停用规则。后台界面为启用中的历史邀请规则仅保留停用操作。

## 2. 用户扫码到完成

用户可匿名扫码、选端口及浏览套餐，支付前才要求登录。设备码进入端口选择，端口码直接定位插口；金额和套餐由服务端确定。

```mermaid
flowchart TD
    Scan["扫码：设备码 / 端口码 / HTTPS 二维码"] --> Kind{"识别结果"}
    Kind -->|"设备"| Port["选择端口"]
    Kind -->|"端口"| Offers["匿名查询有效套餐"]
    Port --> Offers
    Offers --> Select["选择金额、时长或电量套餐，并选钱包余额或在线支付"]
    Select --> Login{"已登录？"}
    Login -->|"否"| Auth["登录后继续原选择"]
    Auth --> Checkout["校验端口与套餐，按支付方式创建意图/扣款"]
    Login -->|"是"| Checkout
    Checkout -->|"钱包余额"| Start["同事务扣钱包、核销优惠券并派发启动"]
    Checkout -->|"在线支付"| Pay["发起支付，等待可信付款确认"]
    Pay --> Start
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

## 3. 支付确认与设备启动时序

此图以微信支付的正常路径为例；开发模拟支付复用业务回调逻辑。用户选择在线支付时，`scan/start` 返回付款准备结果，客户端支付成功仍须等待服务端确认；若选择钱包余额支付，`scan/start` 在事务内直接完成钱包扣款、优惠券核销与订单创建并进入设备启动，启动失败或结算差额按原支付来源退回钱包。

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

实现入口：[付款回调](../backend/internal/central/userapi/wallet_payments.go)、[付款后启动派发](../backend/internal/domain/charging/start.go)、[网关启动](../backend/internal/gateway/internalapi/start_stop.go)、[启动结果](../backend/internal/domain/charging/sync.go)。启动受理及 TCP 写入成功均不代表设备已开始充电。

付款通知验签、解密并核对商户及应用后，若其金额或付款人明确与本地单据不符，记录通知编号、支付单号及拒绝原因后向微信返回空响应 `204`，款项不入账。找不到单据、状态异常及落库失败返回 `503` 以保留重试。

## 4. 停止、结束同步与计费

用户停止经 user 调用 gateway；自动停止由 worker 触发 central 判断，再请求 gateway。预算、时长或主动停止首次确定平台计费截止点。平台按电量计费可以截短已实测的零电量尾段；设备电量套餐使用结束帧的最终总电量。设备也可自行结束并上报。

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

实现入口：[自动停止](../backend/internal/domain/charging/stop.go)、[结束同步](../backend/internal/domain/charging/sync.go)、[计费调度](../backend/internal/domain/charging/billing.go)。持续零功率须至少 1 分钟且最新观测在 30 秒内，离线和缺失读数不作为停止证据。账单生成失败由补发任务恢复，已确认费用不重复入账。

结束事件逐条同步。Gateway 确认登记业务退避后，可以正常结束本轮。Gateway 通信、退避或确认失败会使本轮失败，已完成的其他事件仍可确认，未完成的事件留待后续处理。

冻结费用超过剩余实付时，未入账的计费任务转财务复核。财务核定金额后，正式回执与账单记录仍未收到的差额。短缺订单不产生预付差额退款，营销发券门槛按剩余实付判断。

## 5. 差额退款与人工退款

运营后台的账单查询按账单号或订单号、站点和北京时间签发日期分页。账单沿用充电订单的数据范围，查询写入后台审计。

计费复核中提交零元核定会生成免单申请，须由另一名有权限的财务人员确认后才能恢复结算和退回实付。曾向渠道提交的退款在等待费用回执时仍可按原退款号查询，结算前的等待每分钟检查一次，不占用渠道尝试次数。

未用差额按原支付来源返还：在线卡余额付款退回钱包，微信付款走渠道退款。人工订单退款限定已结束的微信付款订单，由发起人以外的一名有权限的客户财务人员审核，通过后进入自动执行。此前只有第一签的申请继续待审，财务人员重新确认后才进入自动执行。钱包充值退款也复用渠道执行链路。

```mermaid
flowchart TD
    Surplus["结算差额 / 明确启动拒绝"] --> Source{"原支付来源"}
    Source -->|"钱包余额"| Balance["同事务退回钱包，更新流水与资金状态"]
    Source -->|"微信"| Auto["保存自动退款，预留可退额度"]
    Late["过期付款到账"] --> Auto
    Manual["人工订单退款申请"] --> Review["独立财务审核：核对权限、结算和可退额度"]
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

实现入口：[结算资金入账](../backend/internal/domain/charging/billing.go)、[余额退款](../backend/internal/domain/refund/refunds.go)、[人工审核](../backend/internal/central/adminapi/billing.go)、[渠道退款执行](../backend/internal/domain/refund/refunds.go)。在途预留和已成功退款共同占用可退额度；请求受理、审核通过、`processing` 均不表示款项已退。渠道创建请求超时也进入未知结果恢复，继续查询同一退款号。

微信渠道确认成功时，支付单、退款回执与已签发账单的累计退款金额同事务更新。未尝试提交渠道的充值退款若缺少原支付单，确认钱包和预占明细归属后释放该笔预占。渠道可能已经受理或缺少预占证据时保留原退款号及可核查状态。

扫码报价的 `insurance_enabled` 表示当前套餐可投保，`insurance_policy_enabled` 表示全局和站点保障开关均已启用。用户账单通过 `insurance_refund_status` 展示保费退款进度，保费成功退还后从账单折后实付中扣除。用户开票遇到在途退保时返回 HTTP 409、业务码 2014。后台退款审核接口的 `user_id` 为十进制字符串。

## 6. 在线卡刷卡与加时泳道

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

实现入口：[刷卡投递](../backend/internal/domain/card/swipe.go)、[刷卡用例](../backend/internal/central/internalapi/handlers.go)、[加时判断](../backend/internal/domain/card/swipe.go)。新事件超过 30 秒不再扣款，已处理事件可重放原结果。加时不下发新的 B7；原生报文无事件序号，实机须保证一次放卡只上报一次，移开重刷才产生新事件。

## 7. 钱包充值与原路退款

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

实现入口：[充值回调入账](../backend/internal/domain/payment/recharge.go)、[钱包退款](../backend/internal/domain/wallet/refund.go)、[风控审核与解冻](../backend/internal/central/adminapi/billing.go)。可用余额为 `balance_cents - frozen_cents`；风控审核批准不自动解除钱包冻结，解除一项冻结不自动解除其他冻结。

## 8. 持久任务、Outbox 与故障恢复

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

Central 按业务用例处理刷卡、待启动、启动与结束回执、自动停机、计费和退款。Central 与 Gateway 分别发布各自的 Outbox，按稳定事件 ID 重放与去重。调度器登记表为空，Webhook、通用 DLQ 和监管投递为预留能力。[Central 装配](../backend/internal/central/app.go) · [Gateway 装配](../backend/internal/gateway/app.go) · [Outbox 发布](../backend/internal/platform/outbox/outbox.go)

活动设备告警的恢复扫描按主键推进，每批最多 24 条，逐条使用该告警自己的故障事件水位。恢复扫描有独立时限，离线扫描保有独立预算。[设备告警同步](../backend/internal/domain/alert/sync.go)

离线扫描按设备主键每页核对 128 台，轮次上界固定，每页有独立的观测时间及宽限期。只有该页确认在线的设备会依据该页水位恢复，较早的在线观测无法消除之后产生的告警。

配置 Redis Stream 后，Central 发布用户与后台 Outbox，生产 Compose 已配置该连接。刷卡识别到未开通的端口时回复设备拒绝。告警入库先从 Gateway 读取前序故障的接收时间，写入时按告警行锁下的当前事件键复核该证据。

活动发券在模板锁内同时检查模板总额度、模板个人额度和各活动规则的额度。历史发放若缺少活动规则归属，同模板的活动仍会将这部分历史计入各自规则限额。
