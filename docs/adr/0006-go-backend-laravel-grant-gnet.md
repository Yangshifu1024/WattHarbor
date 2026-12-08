---
status: accepted
---

# 后端由 Rust 整体重构为 Go（Laravel Go + Grant + gnet）

## 背景

WattHarbor 现行后端采用 Rust 交付 `gateway`、`central` 与 `simulator` 三个可执行应用。随着业务扩展，团队希望统一使用 Go（1.27+）生态，以 Laravel Go（`go.laravel.com`）承载 Web 与应用装配、使用 `shipfastlabs/grant` 收敛后台 RBAC 权限、并使用 `panjf2000/gnet/v2` 承载高并发 DC589/TCP 设备长连接网关。

在演进方式与边界划分上，需要在“一步拆分为多独立微服务”与“模块化单体”、“动态角色管理”与“`grant` 枚举角色”、“原地覆盖”与“同仓并行交叉验证”之间作出明确取舍。

## 决策

1. **同仓并行迁回 Go 1.27+**：在完成全量交叉联调与真库并发验收前，新建 `backend-go/` 与现有 `backend/` Rust 工作区并行演进，逐步接管 Simulator、Gateway 与 Central，待全链路验收通过后再切换部署与门禁并清理 Rust 代码。
2. **代码三域解耦、部署维持两进程（方案 C）**：将原 Central 在代码层严格拆分为互不依赖的 `internal/app/management`、`internal/app/user`、`internal/app/central` 三个装配面与共享业务核心 `internal/core`，继续由单一 `central` 二进制交付并保持同库事务与锁序；后续若出现独立扩容或故障隔离需求，可直接为三个装配面新增独立入口而无需重写业务逻辑。
3. **保留双端口安全隔离并统一接入 Laravel Go**：Central 保留公开 `:8080` 与受控内网 `:8081` 两个独立 `http.Handler` 与监听器（公开端口不暴露内部路由与 `/metrics`）；Gateway 的 DC589/TCP `:9100` 使用 `panjf2000/gnet/v2`（Reactor 仅拆包 + 每连接串行 Actor + `AsyncWrite`），受控内网 HTTP `:8082` 亦接入 Laravel Go。
4. **采用 `shipfastlabs/grant` 原生静态角色模型（方案 A）**：将后台权限码与内置角色收敛为 Go 代码枚举，角色分配存于 `role_assignments`，`admin_data_scope` 保留为独立的数据范围过滤层；取消运行时自定义角色创建/编辑，后台角色页同步调整为只读查看。

## 取舍与代价

- **代价**：`go.laravel.com` 与 `shipfastlabs/grant` 目前处于 pre-1.0 阶段，存在小版本 API 调整风险；放弃运行时自定义角色编辑能力；并行迁移期间需同步维护隔离验收标准，防止新旧实现漂移。
- **收益**：避免因强拆独立数据库微服务而引入分布式事务与跨服务锁协调风险；借助 `backend/` 现有 Rust 实现作为稳定基线进行逐进程交叉联调；同时将 Laravel Go 框架依赖隔离在传输与装配层，核心用例保持纯 Go 与显式事务语义，降低框架升级耦合。

## 被否决的替代方案

1. **直接拆分为 `management`、`user`、`central`、`gateway` 四个独立微服务**：后台审核、用户退款、钱包风控、方案发布与在线卡扣款高度依赖同一 MySQL 实例上的显式行锁序与 `READ COMMITTED` / `REPEATABLE READ` 原子事务，拆库或强行经由 HTTP 串联只会制造分布式单体与更高的故障复杂度。
2. **在 `grant` 之外长期保留 DB 动态角色 CRUD 双写层**：权限真相源分裂为“代码枚举 + 数据库动态授权”两套机制，会削弱 `grant` 类型安全校验与 `auth.Policy` 的简洁性。
