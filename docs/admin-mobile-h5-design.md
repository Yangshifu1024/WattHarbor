# WattHarbor 管理后台移动端 H5 架构与交互设计方案

> 本文档定义 `frontend/admin-web` 针对手机端 H5 的交互重构与双形态视图架构方案，作为后续分阶段实施与验收的基准。实际接口契约、权限字典与状态定义以 Go 源码及既有前端实现为准。

## 一、背景与已对齐的设计决策总览

现有管理后台（[frontend/admin-web](../frontend/admin-web/)）以桌面宽表格、Hover 提示和多层抽屉/弹窗为主，在手机浏览器下存在横向溢出、双月日期选择器撑破屏幕、端口状态依赖 Hover、多层 Drawer 叠层遮挡以及单手操作路径过长等问题。

结合业务场景与多轮评审，已确认以下 10 项核心设计决策：

| 维度 | 最终决策 |
| :--- | :--- |
| **工程承载** | 留在现有 `frontend/admin-web` 内实现**双形态视图**，共享路由、API 客户端、会话与 RBAC 权限；桌面端保持不变 |
| **功能覆盖** | **分级深度重做（全量页面可用）**：高频核心页深度移动交互重构；低频重配置页做精简移动卡片与轻量表单适配 |
| **主导航架构** | **方案 A**：底部 TabBar（最多 5 席，按角色动态装配）+「全部」分组宫格 + 二级子页隐藏底栏改顶部返回栏 |
| **视觉与组件栈** | **零新增重依赖**：复用 Ant Design 6 表单/主题底座 + 自研轻量移动基础组件，视觉沿用 Admin 专业蓝（`#1677ff`）升级移动卡片规范，同步支持亮/暗双主题 |
| **列表与操作** | 卡片流 + 底部「点击加载更多（已加载 X / 共 N 条）」+ 卡片底部直达高频操作按钮 |
| **详情与表单** | **混合模式**：筛选、快捷操作、审批弹窗用**底部半屏 Sheet**；复杂详情（订单、站点、用户、设备编辑）用**全屏栈式视图**（保留 URL 深链参数与返回栈） |
| **移动专属能力** | 角色化工作台与待办角标、现场运维增强（端口矩阵可视化/一键启停/地图导航）、客服快捷操作（一键拨号/一键复制/状态快筛/全屏看图）、移动时间快筛与吸底防误触确认 Sheet |
| **后端边界** | **纯前端实现（零后端改动）**：按权限复用现有 `/api/v1/admin/*` 接口获取待办计数与列表数据 |
| **切换与断点** | 视口 `<= 768px` 自动进入移动版；提供手动显示模式开关（`自动 / 移动版 / 桌面版`），桌面端窄屏亦提供切回入口 |
| **当前交付节奏** | 先落盘本设计方案文档并拆分分阶段 GitHub Issues，交互原型确认后按阶段实施 |

---

## 二、双形态前端架构与目录设计

### 1. 视图模式上下文（`AdminViewportContext`）

替代当前散落在 [MainLayout.tsx](../frontend/admin-web/src/layouts/MainLayout.tsx) 中的单一 `MOBILE_MEDIA_QUERY = '(max-width: 900px)'` 判断：

- **自动断点**：`MOBILE_BREAKPOINT_QUERY = '(max-width: 768px)'`。
- **手动偏好持久化**：存储于 `localStorage` 的 `wh_admin_view_mode`（可选 `'auto' | 'mobile' | 'desktop'`，默认 `'auto'`），通过 `storage` 事件在多标签页之间同步，设计模式与 [AdminThemeContext.tsx](../frontend/admin-web/src/context/AdminThemeContext.tsx) 保持一致。
- **有效形态解析规则**：
  - `mode === 'mobile'`：强制渲染移动版外壳与视图；
  - `mode === 'desktop'`：强制渲染桌面版外壳与视图（同时在桌面顶栏账号下拉菜单中保留「切换回移动版 / 跟随屏幕」入口，防止手机端误切桌面版后无法切回）；
  - `mode === 'auto'`：随 `window.matchMedia('(max-width: 768px)').matches` 实时响应。
- **路由与深链保持**：[App.tsx](../frontend/admin-web/src/App.tsx) 的全部路由路径及权限守卫（[adminPermissions.ts](../frontend/admin-web/src/utils/adminPermissions.ts)）保持唯一且不变，既有深链参数（如 `/orders?order_no=...`、`/stations?station_id=...&device_id=...`）在移动形态下原生直达对应全屏栈式详情视图。

### 2. 分包加载与共享状态边界

- **外壳分流与懒加载**：`MainLayout` 根据 `AdminViewportContext` 提供的 `isMobileView` 动态渲染 `DesktopLayout`（原样保留）或懒加载的 `MobileLayout`。移动端专属视图与组件全部位于 `src/mobile/` 下并通过 `React.lazy` 按需加载，桌面端访问零额外 JS 体积开销。
- **数据 Hook 与视图解耦**：对 Tier 1 高频核心页，将状态管理、请求取消（`AbortController` + 请求代际 `generation`）、权限检查与轮询逻辑抽离为共享 Hook 或容器状态，桌面表格视图与移动卡片视图共享同一套业务请求与校验逻辑，避免双份维护。

### 3. 目标目录结构

```text
frontend/admin-web/src/
├── context/
│   └── AdminViewportContext.tsx      # 双形态断点检测、手动切换状态与跨标签同步
├── hooks/
│   └── useMobileListPagination.ts    # 追加分页（点击加载更多）与静默轮询原地合并 Hook
└── mobile/
    ├── styles/
    │   └── mobile.css                # 移动专属间距、圆角、触控热区与安全区 Token
    ├── layout/
    │   ├── MobileLayout.tsx          # 移动外壳（动态顶栏 + 主内容区 + 动态底栏）
    │   ├── MobileTabBar.tsx          # 底部 TabBar 与待办红点角标
    │   ├── mobileNavConfig.ts        # 4 类角色动态底栏配置与自定义权限兜底算法
    │   └── useMobileBadges.ts        # 零后端改动：按权限并发查询待办红点
    ├── components/
    │   ├── BottomSheet.tsx           # 底部半屏/自适应操作与筛选抽屉
    │   ├── MobileDetailView.tsx      # 全屏栈式详情容器（吸顶返回栏 + 吸底动作栏）
    │   ├── MobileStickyFilterBar.tsx # 吸顶搜索栏 + 横向快筛胶囊 + 高级筛选触发器
    │   ├── MobileCardList.tsx        # 卡片流容器 + 骨架屏 + 失败重试 + 点击加载更多
    │   ├── MobileDateRangeField.tsx  # 快捷时间胶囊 + 原生日期/时间范围选择
    │   ├── MobileConfirmSheet.tsx    # 高危操作吸底防误触确认 Sheet
    │   ├── MobileCopyText.tsx        # 一键复制（单号/设备号/用户 ID）+ 轻提示
    │   └── MobilePortMatrix.tsx      # 5 列可点击设备端口状态色块矩阵
    └── pages/
        ├── MobileHub.tsx             # 「全部」分组宫格、最近访问与显示/主题设置
        ├── MobileDashboard.tsx       # 角色化移动工作台
        └── ...                       # 各业务模块移动视图（Tier 1 深度重构 + Tier 2 轻量适配）
```

---

## 三、移动端主导航与信息架构（方案 A）

### 1. 底部 TabBar 角色动态装配规则

结合后端静态角色定义（[roles.go](../backend/internal/domain/identity/rbac/roles.go)），移动端底栏最多固定 5 席，第 5 席固定为「全部（`/more`）」，前 4 席按当前登录账号的角色自动装配最高频工作入口：

| 角色编码 | Tab 1 | Tab 2 | Tab 3 | Tab 4 | Tab 5 |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **`customer_admin`**（管理员） | 概览 `/` | 订单 `/orders` | 设备 `/devices` | 告警 `/alerts`（红点） | 全部 `/more` |
| **`customer_ops`**（运维/运营） | 概览 `/` | 设备 `/devices` | 站点 `/stations` | 告警 `/alerts`（红点） | 全部 `/more` |
| **`customer_cs`**（客服） | 概览 `/` | 报修反馈 `/casework`（红点） | 订单 `/orders` | 用户 `/users` | 全部 `/more` |
| **`customer_finance`**（财务） | 概览 `/` | 待审核 `/billing`（红点） | 订单 `/orders` | 导出 `/exports` | 全部 `/more` |

- **权限兜底算法**：每项预设 Tab 都会再次经过 `holdsPermission(permissions, link.permission)` 校验。若账号为未知角色或权限集被裁剪，系统按全局优先级表 `['/', '/alerts', '/casework', '/billing', '/orders', '/devices', '/stations', '/users', '/exports']` 依次补齐最多 4 个持有权限的一级入口 + `/more`，确保任何权限组合都不会渲染无权或 403 入口。
- **一级页与二级子页导航切换规则**：
  - **一级页面**（当前角色底栏中的路径）：展示顶部简洁品牌/页面标题栏 + 底部 `MobileTabBar`（兼容 `env(safe-area-inset-bottom)`）；
  - **二级子页**（从「全部」进入的其余模块及 `/security`）与**全屏栈式详情视图**：自动隐藏底部 `MobileTabBar`，顶部切换为「`← 返回` + 页面标题 + 右侧轻量操作」，最大化单手浏览与表单操作空间。

### 2. 「全部」应用中心（`/more`）结构

替代桌面端 5 分组侧边栏树形菜单，按单手浏览习惯分为 4 段：
1. **身份卡片**：管理员头像、显示名、角色名称，右侧直达「账号安全」。
2. **最近访问 / 快捷入口**：本地记录最近访问的 4 个非底栏模块（首次访问展示角色推荐快捷项），每项展示「语义图标 + 名称」。
3. **分组功能宫格**：沿用 [navConfig.ts](../frontend/admin-web/src/routes/navConfig.ts) 的 5 大业务分组（充电运营、用户运营、财务管理、设备运维、系统管理），每行 3 列大触控方块（高度 `>= 72px`），每项功能均配置专属语义图标（复用桌面端 `linkIcons` 图标映射，避免纯文字方块），带有待办数的模块右上角显示红点数字；分组内所有子项均无权时自动隐藏整组。
4. **显示与会话设置**：
   - 主题切换（跟随系统 / 亮色 / 暗色，复用 `AdminThemeContext`）；
   - 显示模式切换（`自动 / 移动版 / 桌面版`）；
   - 退出登录（唤起 `MobileConfirmSheet` 二次确认）。

### 3. 零后端改动：待办红点聚合策略（`useMobileBadges`）

严格恪守权限边界——**只向当前账号持有的接口发起请求**。进入移动外壳时及完成审批/确认/派单动作后（通过轻量回调或事件总线触发），按权限并发请求最小载荷（`page=1&page_size=1` 取 `total`）：

| 待办统计项 | 前置权限校验 | 复用接口与查询方式 | 挂载位置 |
| :--- | :--- | :--- | :--- |
| 待确认告警 | `alert.read`（或 `dashboard.read`） | 优先复用 `/api/v1/admin/dashboard` 返回的 `active_alerts`；无 `dashboard.read` 时查询待处理告警列表 `total` | 底栏「告警」/ 首页待办 |
| 待处理反馈 | `feedback.read` | 查询待处理评价反馈队列 `page=1&page_size=1` 取 `total` | 底栏「报修反馈」/ 首页待办 |
| 待派单报修 | `fault.read` | 查询待派单设备报修队列 `page=1&page_size=1` 取 `total` | 底栏「报修反馈」/ 首页待办 |
| 待审财务队列 | 按单项权限分别校验：`finance.wallet_risk.review` / `finance.refund.read` / `finance.read` | 按各自实际持有的权限分别查询对应待审队列 `total` 并求和 | 底栏「待审核」/ 首页待办 |

> 节流与容错：页面切回前台（`visibilitychange`）距上次拉取超过 60 秒才静默刷新；任意单接口超时或失败仅静默忽略该项红点，绝不弹出阻断错误干扰主页面交互。

---

## 四、移动端视觉规范与基础组件设计

### 1. 视觉与触控基础规范

- **双主题一致性**：继续使用 [index.css](../frontend/admin-web/src/index.css) 定义的语义变量与 AntD `ConfigProvider` 主题算法，主色维持专业蓝 `#1677ff`，在 `mobile.css` 中补充移动端卡片圆角（`12px`）、卡片间距（`10px`）、页边距（`12px`）、底栏高度（`56px + env(safe-area-inset-bottom)`）与顶栏高度（`48px`）。
- **触控与排版红线**：
  - 所有可交互控件（按钮、胶囊、列表行、端口格子）最小触控区域 `44×44px`；
  - 表单输入框字号不低于 `16px`，避免 iOS Safari 聚焦时自动放大页面；
  - 金额、单号、电量、时间全部应用 `font-variant-numeric: tabular-nums`；
  - 危险操作按钮与常规操作保持 `>= 12px` 间距，并统一接入确认 Sheet。

### 2. 八大轻量自研移动组件契约

1. **`MobileStickyFilterBar`**：吸顶双层过滤栏。首行固定「搜索框 + 筛选(N)按钮」（48px）；次行按需提供横向可滚动的高频状态快筛胶囊，点击胶囊立即触发列表刷新；点击「筛选」打开 `BottomSheet` 收纳进阶条件（站点、时间范围、渠道等），底部固定「重置 | 应用筛选」。
2. **`BottomSheet`**：基于 AntD `<Drawer placement="bottom" height="auto">` 封装的移动底部抽屉，提供顶部拖拽指示条、圆角顶边、最高 `85dvh` 内容区独立滚动、安全区底部操作栏，以及提交态 `saving` 锁定关闭保护。
3. **`MobileDetailView`**：全屏栈式详情容器，提供吸顶返回栏与可选吸底主操作栏。支持**栈式关联跳转**（例如从「订单详情」点击「充电用户」直接推进「用户档案」栈帧，顶栏自动更新为 `← 返回订单 · 用户档案`），彻底替代桌面端 Drawer 嵌套 Drawer 造成的双层遮罩。
4. **`MobileCardList`**：标准列表容器，集成首屏骨架屏、空状态、错误重试条、顶部总数/手动刷新与底部大触控「加载更多（已显示 X / 共 N 条）」按钮。卡片统一为「顶栏（标题/单号 + 状态徽标）→ 中部（2 列关键指标键值网格）→ 底栏（辅助时间 + 右对齐 1~2 个直达动作）」三段式。
5. **`MobileDateRangeField`**：替代桌面端易溢出的双月 `RangePicker`，顶部提供 `今天 / 近 7 天 / 近 30 天 / 全部` 快选胶囊，下方使用两枚移动友好的起止日期/时间输入控件，自动转换为既有列表接口所需的 `Dayjs` 或 ISO 时间区间。
6. **`MobileConfirmSheet`**：高危操作吸底确认抽屉（设备启停、退款审批、发票双人复核、钱包风控释放、独立退保、关闭工单、重置密码/删除管理员等），固定展示「操作对象与金额摘要 → 原因/备注表单 → 吸底全宽确认与取消按钮」。
7. **`MobileCopyText`**：面向订单号、设备编号、发票号和大整数用户 ID（保留十进制字符串精度）的一键复制微组件，点击后触发轻提示反馈。
8. **`MobilePortMatrix`**：替代桌面端设备表 10 列 Hover Tooltip。将设备端口改为 **5 列自适应触控色块网格**（每格 `>= 40×34px`），用语义色区分空闲、充电中、故障、异常与未上报状态；**轻点任意端口块**在矩阵下方即时展开该端口的当前状态与最近采样时间。

---

## 五、四大核心移动端专属操作特性详设

### 1. 角色化移动工作台（重构 [Dashboard.tsx](../frontend/admin-web/src/pages/Dashboard.tsx)）

将桌面端纵向平铺的 10 个统计数字重构为面向移动动作的 4 段式首屏：
1. **实时运行 Hero 主卡**：突出「当前充电中订单」与「今日结算额 / 今日订单数」，点击主卡可直达「充电中订单」筛选列表；
2. **角色优先待办条**（存在待办时自动置顶）：按角色权限高亮待处理数字（运维：待确认告警、待派单报修；客服：待回复反馈、待处理报修；财务：待审退款/风控/发票/计量），点击直达对应队列；
3. **紧凑 2 列经营 KPI**：展示总用户、新用户、今日充电用户、站点数、设备数与净生效保费收入，默认紧凑折叠或收起次要指标以控制首屏高度；
4. **单图分段切换的近 7 天趋势**：将桌面端并排双 SVG 柱图改为 `[完成订单] [结算金额]` 分段切换，单图占满屏幕宽度避免文字挤压，支持点击柱条在图上方浮显当日准确数值。

### 2. 现场运维增强（[Devices.tsx](../frontend/admin-web/src/pages/Devices.tsx) / [Stations.tsx](../frontend/admin-web/src/pages/Stations.tsx) / [Alerts.tsx](../frontend/admin-web/src/pages/Alerts.tsx)）

- **设备管理**：顶部提供「在线 / 离线 / 故障 / 禁用」一键快筛胶囊；每张设备卡片内嵌 `MobilePortMatrix`、信号与最后心跳摘要、设备号一键复制；底栏提供「编辑」「计费方案」「禁用/启用（经 `MobileConfirmSheet` 二次确认，明确说明不影响已在充订单）」。
- **站点管理**：卡片显示站点状态、联系电话与保障开关摘要；提供**一键地图导航**（基于站点经纬度拉起通用地图导航/选择面板）与**一键拨号（`tel:`）**；点击站点进入全屏站点工作台，顶部切换「基础信息 / 站点设备 / 计费方案」。
- **告警中心**：默认提供「待处理」高优快筛胶囊；卡片左侧以严重度竖条区分紧急级别；底部一键「确认告警」（确认后即时更新状态并刷新红点计数）及「查设备」快捷跳转。

### 3. 客服与售后快捷流（[Orders.tsx](../frontend/admin-web/src/pages/Orders.tsx) / [Casework.tsx](../frontend/admin-web/src/pages/Casework.tsx) / [ChargeUsers.tsx](../frontend/admin-web/src/pages/ChargeUsers.tsx)）

- **充电订单与支付订单**：订单卡片聚焦「订单号（可复制）+ 业务/支付双状态 + 站点设备端口 + 充电时长/电量/总费用」4 要素；点击整卡进入全屏栈式订单详情，完整保留功率曲线 SVG、费用拆解、套餐明细、退款记录，并在吸底栏挂载「人工退款 / 退保」；点击关联用户或站点直接在全屏栈内下钻。
- **反馈与报修（Casework）**：顶部两段切换（严格遵循 `feedback.read` / `fault.read` 权限按需加载）；现场上传照片以 3 列缩略图排列并支持点击全屏缩放；回复反馈、指派巡检人员、标记修复均使用 `BottomSheet` 完成，处理时间轴采用紧凑竖轴卡片呈现。
- **充电用户**：保留手机号完整/片段搜索；用户卡片直接展示余额、冻结金额、累计消费与**一键拨号按钮（`tel:`）**；点击进入全屏用户档案（含充值记录与订单跳转）。

### 4. 财务双人审核移动流（[Billing.tsx](../frontend/admin-web/src/pages/Billing.tsx) 及各子队列）

- 顶部横向可滚动分段胶囊切换「钱包风控 / 退款审核 / 计量核实 / 发票审核 / 账单查询」，仅渲染账号持有的子队列并只在切换时触发请求。
- **双人分离防呆提示**：在发票审核与计量复核卡片中显式标出首审人与复核人状态；若当前操作员为首审人，底栏置灰提示「您已完成首审，等待其他财务人员复核」。
- **吸底审批确认 Sheet**：通过 / 驳回均进入 `MobileConfirmSheet`，高亮展示单号、用户 ID 与审核金额，必填项（如 HTTPS 发票链接、驳回理由）校验完整，并在提交前后严格核对 `adminSession.epoch()` 与权限判定函数（如 `canReviewInvoice`、`canReviewMeter`）。

---

## 六、全量 20 个业务页面与公共页分级重构矩阵

### Tier 1：高频核心页（9 个 · 深度移动工作流重构）

| 页面 | 路由 | 移动重构要点 |
| :--- | :--- | :--- |
| **移动工作台** | `/` | Hero 主卡 + 角色待办条 + 2 列 KPI + 单图分段切换 7 天趋势 |
| **充电订单** | `/orders` | 状态快筛胶囊 + 移动时间筛选 + 4 要素卡片 + 全屏栈式详情（功率曲线/关联跳转） |
| **支付订单** | `/payment-orders` | 支付状态快筛 + 交易号/订单号一键复制 + 支付明细卡片 + 全屏详情 |
| **站点管理** | `/stations` | 状态快筛 + 站点卡片（导航/拨号）+ 全屏站点工作台 + 新建站点底部 Sheet |
| **设备管理** | `/devices` | 在线/状态快筛 + 5 列可点击端口矩阵 + 启停确认 Sheet + 全屏编辑 |
| **告警中心** | `/alerts` | 待处理一键快筛 + 严重度色条卡片 + 一键确认 + 跳关联设备 |
| **反馈报修** | `/casework` | 反馈/报修分段 + 图片全屏看图 + 底部回复/派单/修复 Sheet + 竖向时间轴 |
| **财务管理** | `/billing` | 5 子队列横向胶囊 + 钱包风控/退款/计量/发票双人审核专用卡片与吸底审批 Sheet + 账单快筛 |
| **充电用户** | `/users` | 手机号片段搜索 + 一键拨号 + 全屏用户档案与充值记录 |

### Tier 2：低频 / 重配置页（11 个 · 精简移动卡片与轻量表单适配，全量可用）

| 页面 | 路由 | 移动适配策略 |
| :--- | :--- | :--- |
| **计费模板** | `/templates` | 模板列表改为卡片流 + 点击进入全屏详情；分时与阶梯编辑表单转为单列紧凑分组卡片（优化现有窄屏分时样式与触控热区），顶部附「复杂多时段建议桌面端编辑」温和提示 |
| **充电保险配置** | `/insurance-settings` | 单列配置分组卡片 + 大触控开关 + 吸底保存操作栏 |
| **在线卡** | `/online-cards` | 卡号一键复制 + 状态快筛 + 卡片流 + 底部 Sheet 绑定与状态维护 |
| **优惠券** | `/coupons` | 模板/活动双分段胶囊 + 面额视觉卡片 + 底部 Sheet 创建与向指定用户发券 |
| **公告** | `/announcements` | 公告列表卡片 + 全屏新建/编辑公告表单 |
| **数据导出** | `/exports` | 导出任务状态卡片 + 一键下载 + 底部 Sheet 创建导出（日期改用 `MobileDateRangeField`） |
| **厂商** | `/vendors` | 厂商卡片 + 启停确认 Sheet + 底部 Sheet 新增/编辑 |
| **管理员** | `/admin-users` | 管理员卡片 + 角色徽标 + 底部 Sheet 新建/编辑/重置密码/停用 |
| **角色权限** | `/roles` | 角色切换卡片 + 按模块折叠的权限清单（Accordion），替代宽权限矩阵表 |
| **审计日志** | `/audit-logs` | 倒序日志卡片 + 全屏 JSON 快照对比视图（等宽折行防横向撑破） |
| **运行诊断** | `/diagnostics` | 运行摘要卡片 + 诊断项折叠卡片流 |

### 公共入口与安全页

- **登录页（[Login.tsx](../frontend/admin-web/src/pages/Login.tsx)）**：窄屏下改为全屏自适应布局（取消固定 `360px` 卡片潜在溢出，顶部品牌标识 + 居中表单 + 48px 主登录按钮 + 主题切换）。
- **账号安全（[Security.tsx](../frontend/admin-web/src/pages/Security.tsx)）**：归入二级子页（顶部返回栏 + 单列改密表单 + 吸底保存）。

---

## 七、关键技术约束与业务红线

1. **追加分页与实时轮询协同（`useMobileListPagination`）**
   - [Orders.tsx](../frontend/admin-web/src/pages/Orders.tsx)（5 秒）与 [Devices.tsx](../frontend/admin-web/src/pages/Devices.tsx)（60 秒）存在后台定时轮询。
   - 移动端采用「点击加载更多」追加模式后，Hook 需以行唯一键（如 `order_id`、`id`）做原地合并更新：后台静默轮询刷新时仅更新当前已加载范围内的记录状态，**严禁清空已翻出的后续页或打断用户当前滚动位置**；筛选条件或手动下拉/点击刷新时才清空重置到 `page=1`，并配合 `AbortController` 与 `generation` 丢弃过期响应。
2. **双人审核与会话代际校验**
   - 所有移动端审批与高危操作必须沿用 `adminSession.epoch()` 防跨标签切号检验，以及 `canReviewInvoice` / `canReviewMeter` 等角色权限双校验逻辑，不得绕过前端防呆与后端审计约束。
3. **严格按权限延迟请求**
   - `useMobileBadges`、多页签容器（`Casework`、`Billing`、`Coupons`）及跨页快捷跳转必须先检查 `holdsPermission`，杜绝因预取或误展示入口导致的 `403` 请求。
4. **桌面端零回归保障**
   - 保持 `frontend/admin-web/tests/` 中现有全部单测与组件测试通过；在组件测试夹具中补充桌面/移动双视口 `matchMedia` 模拟，为双形态切换、角色动态底栏、红点权限边界及核心移动页面补充 Vitest 测试。

---

## 八、分阶段实施计划与 GitHub Issues

整体方案拆分为 4 个独立可合并的阶段（每阶段均需通过 `npm test && npm run lint && npm run build` 验证，并遵循仓库 Squash & Merge 规范）：

| 阶段 | 范围与核心交付 | 关联 Issue |
| :--- | :--- | :--- |
| **阶段 1（P0）** | 双形态视图底座（`AdminViewportContext`）、动态底栏外壳（`MobileLayout` / `MobileTabBar` / `MobileHub` / `useMobileBadges`）、8 个自研移动基础组件与 `mobile.css`、`/login` 与 `/security` 适配及单元测试 | [#205](https://github.com/Yangshifu1024/WattHarbor/issues/205) |
| **阶段 2（P0）** | 角色化移动工作台（`MobileDashboard`）与现场运维核心流（`Alerts`、`Devices` 端口矩阵与启停、`Stations` 导航/拨号与全屏工作台） | [#206](https://github.com/Yangshifu1024/WattHarbor/issues/206) |
| **阶段 3（P0）** | 订单、客服售后与财务双人审核核心流（`Orders`、`PaymentOrders`、`Casework`、`ChargeUsers`、`Billing` 5 子队列） | [#207](https://github.com/Yangshifu1024/WattHarbor/issues/207) |
| **阶段 4（P1）** | 全部 11 个 Tier 2 低频配置页移动卡片与轻量表单适配、以及 375×812 / 390×844 亮暗双主题 × 4 角色全链路浏览器验收 | [#208](https://github.com/Yangshifu1024/WattHarbor/issues/208) |
