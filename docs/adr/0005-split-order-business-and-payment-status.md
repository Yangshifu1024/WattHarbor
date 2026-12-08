---
status: accepted
---

# 彻底分离充电订单的业务状态与支付状态

## 背景

`charge_order` 最初采用单列 `status` 同时承载充电履约生命周期与支付退款状态，并派生只读生成列 `business_status` 供展示，另设 `payment_status` 记录已确认的资金状态。该混装模型带来三类结构性缺陷：

1. **部分退差额与完成态冲突**：正常结束的订单发生预付差额退款或售后退款时，单列 `status` 无法同时表达“充电已完成”与“已发生退款”，导致刷卡/余额结算一度误将部分退差额订单置为全额退款态，下游统计、筛选与售后准入均受牵连。
2. **启动失败语义被退款覆盖**：设备明确拒绝启动触发自动退款后，原流程把主状态写成退款中乃至已退款，导致“从未启动成功”与“正常充完后全额退款”无法通过状态区分，开票、评价与前台展示被迫依赖 `started_at` 或 `failure_reason` 推断。
3. **跨模块补丁扩散**：计费、开票、反馈、人工退款核对与前后端界面不得不反复枚举“已完成或退款中或已退款”，后台展示层也因生成列 `business_status` 粒度过粗而被迫回读旧 `status`。

## 决策

在系统正式上线前，通过迁移 [0004_split_order_status.sql](../../backend/migrations/central_db/0004_split_order_status.sql) 彻底移除混装的 `charge_order.status` 列，订单改为两条完全正交的状态轴加一条派生退款进度：

- **业务履约轴（`charge_order.business_status`）**：由只读生成列升级为真实可写 `ENUM` 列，取值定义及声明顺序以 [0004_split_order_status.sql](../../backend/migrations/central_db/0004_split_order_status.sql) 为准。只表达设备启停与履约结果（待启动、充电中、正常完成、启动失败、已取消）。**任何自动或人工退款流程均不得修改 `business_status`**。
- **支付资金轴（`charge_order.payment_status`）**：沿用 [0001_init.sql](../../backend/migrations/central_db/0001_init.sql) 中的独立列，仅随实际到账与成功退款同步。**不引入“退款中”枚举**，避免渠道退款关闭失败时需反推回滚到已支付或部分退款。
- **在途退款进度（`refund_status`）**：不在 `charge_order` 冗余落库，由查询层根据有效 `refund_record` 的待处理与处理中记录及 `payment_status` 实时派生。

所有后台与 C 端订单接口、筛选参数、导出列与前端视图统一消费 `business_status`、`payment_status` 及派生 `refund_status`，不再保留旧混装 `status` 字段。

## 取舍与代价

- **代价**：需一次性同步更新 Central 读写路径、后台与小程序接口契约、导出列定义以及两端 UI 与测试。
- **收益**：系统尚未上线，无线上历史存量兼容负担；一次改造即可消除退款路径对主状态的全部反向更新，显著简化结算投递与微信退款回调逻辑，并从根源杜绝状态打架。

## 被否决的替代方案

1. **仅修补刷卡结算判断，保留混装 `status`**：虽能短期修复部分退差额误写问题，但启动失败仍会被退款覆盖，前后端仍需长期维护两套并行的状态字段与补丁判断。
2. **在 `payment_status` 中增加“退款中”**：在途退款属于过程态而非资金既成事实，微信退款 `CLOSED` 关闭后需额外状态恢复逻辑；复用 `refund_record` 派生 `refund_status` 更贴合账本事实。
