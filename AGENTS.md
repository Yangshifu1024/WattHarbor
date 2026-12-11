# WattHarbor 仓库开发约定

## Git 提交规范

- 提交消息遵循 Conventional Commits。标题格式为 `type(scope): 中文摘要`，省略作用域时用 `type: 中文摘要`。类型和作用域用英文，摘要和可选正文用中文。
- 示例为 `docs: 精简仓库开发约定` 和 `fix(db): 修复订单状态更新`。
- PR 默认以 `main` 为目标分支。若依赖未合并的 PR，可暂以上游分支为目标，在正文注明依赖和合并顺序，上游合并后将目标切回 `main`。
- 按 [PR 模板](.github/pull_request_template.md) 说明目标、主要改动与验证结果，并关联对应 Issue。
- 合并 PR 时使用 Squash and merge，将每个 PR 压缩为目标分支上的一个提交。
- 只读 Git 命令可直接执行。提交、建分支、切换分支、合并、变基、重置、回滚、拣选、标记和推送均需用户明确授权。未授权时交付工作区改动。
- 提交前按改动范围执行下文的验证，由持续集成兜底校验。禁止提交构建产物、依赖目录、真实配置、凭证、数据库备份或临时脚本。仓库内临时文件放在 `.tmp/`。

## 规则与资料入口

- 回复、注释和文档使用中文。
- 实现以 Go 源码、Laravel Go 路由注册、Go 迁移（`backend/migrations/`）、Compose 和测试为准；Central 接口面按 `internal/central/{adminapi,userapi,internalapi}` 互不引用解耦，角色权限采用 `shipfastlabs/grant` 静态 Go 枚举（`internal/domain/identity/rbac/`）配合 `role_assignments`。本地运行见 [README](README.md#本地运行)，生产部署见 [部署指南](docs/deployment.md)，数据维护见 [运维脚本](scripts/README.md)。
- 新增规则按本文件的主题归类，保持精简；行为、运行契约或链接变化时同步更新受影响文档，完成任务后更新对应 GitHub Issue 的状态与验证证据。
- 依赖方向、数据归属等无法自动判定的约束由评审核对。

## 架构与编码

- Gateway 与 Central 分别部署，Simulator 供开发与验收。应用入口负责装配和生命周期，业务按用例归属组织。初始化失败时释放已打开的资源，退出时先取消并等待请求、会话和任务，再关闭连接池。
- 后端目录分层为 `cmd`（入口）、`internal/{central,gateway}`（进程组合根与接口面）、`internal/domain`（业务模块）、`internal/integration`（外部适配器）、`internal/platform`（基础设施）、`internal/kit`（纯工具）、`internal/protocol`、`internal/simulator` 与 `internal/devtools`；依赖方向及“接口包（`*api`）不得直接执行 SQL”由 [架构守卫](backend/internal/archtest/arch_test.go) 断言。
- 领域规则与契约保持纯计算，I/O、框架调用和表映射由适配层负责。处理器负责鉴权、绑定、调用用例及响应映射。表访问和业务写入由所属用例负责，SQL 和列映射集中在所属仓储或持久化模型。新增跨用例依赖需记录理由、数据归属和事务边界，由评审核对依赖方向及循环；架构和归属由评审核对。
- 充电的启动、停止和结束用例保持独立，共用计量转换和纯领域规则。用例定义所需的窄接口，由入口注入实现。服务间调用使用专用客户端，保留内部令牌校验。业务用例和前端不得持有服务令牌，后台任务经所属用例及既有内部接口执行业务操作。
- 数据结构命名：请求与入参用 `Request` 后缀，响应与出参（含列表元素、视图）用 `Reply` 后缀，业务实体与表映射模型用 `Entity` 后缀，如 `LoginRequest`、`LoginReply`、`UserEntity`，未导出类型同理；禁用 `Input`、`Params`、`Result`、`Response`、`View`、`DTO`、`Row`、`Record` 等替代后缀，由 [架构守卫](backend/internal/archtest/arch_test.go) 断言。只改类型名，JSON 字段保持不变。
- 变更接口时同步核对注册、调用方、鉴权、错误映射、JSON 字段、类型、单位和空值语义，并更新对应契约测试与受影响的文档。新增环境变量须核对加载、消费、Compose 注入及模板。
- 新增和修改的代码使用简练准确的中文注释，不逐行复述语法；说明字段来源、单位、范围与空值语义，以及函数契约、错误和副作用。涉及事务、锁顺序、幂等、取消、资源生命周期与反直觉业务决策时，在代码附近说明约束和依据，并与表/字段 `COMMENT` 及 `Request`/`Reply` 保持一致。
- Go 工具链以 `backend/go.mod` 为准，Gateway TCP 网关使用 `gnet/v2`。`frontend/admin-web` 与 `frontend/user-h5` 为独立 React/Vite 前端，安装依赖使用 `npm ci` 与已提交锁文件；`frontend/miniprogram` 为零编译原生微信小程序，新增页面须同时更新 `frontend/miniprogram/miniprogram/app.json` 与 `frontend/user-h5` 路由。

## 数据与业务安全

- 已发布的 Go 迁移（`backend/migrations/`，基于 `go.laravel.com/schema`）按版本保留。修改表结构时，在 `backend/migrations/` 添加后续迁移文件并同步登记到 `backend/migrations/migrations.go` 的 `All` 切片中。验证空库初始化及从上一发布版本升级。表和字段保留有效的 MySQL `COMMENT`，并核对分区、联合键和唯一索引。现有数据默认保留，涉及不兼容变更先备份并设计迁移。MySQL DDL 失败后核对实际结构，再继续迁移或恢复。
- 枚举取值按 `backend/migrations/` 迁移定义和应用类型核对，保留 MySQL `ENUM` 声明顺序的语义；仓库内 Markdown 文档不得重述数据库枚举的完整取值列表。
- 查询的 `IN` 列表逐值绑定。
- 金额用整数分，费率沿用十进制规则。计量注明单位，缺失证据显式表示。数据库时间按 UTC 解析，业务日界和 DC589 本地时间用北京时间。公开接口、Redis 会话和前端的大整数用户 ID 使用十进制字符串。
- 计费使用冻结资费与实际计量，缺少跨费率边界实测值时进入复核。资金、状态、幂等凭据、审计与 Outbox 保持既有事务边界和锁顺序。重试复用业务标识与已分配编号，未知外部结果保留查询和补偿路径。微信支付通知须先验签、解密并核对商户、应用、订单、渠道交易号及金额，再入账。
- 服务端实时核验权限、资源归属和数据范围，列表、详情、导出与写入采用一致条件。保留人工审核的人员分离和审计要求。日志禁止记录凭据、验证码和设备敏感数据。
- Gateway 负责设备接入，Simulator 通过 Web 控制台选择协议驱动，目前支持 DC589。新增协议时分别接入 Gateway 与 Simulator，帧格式、码值和单位换算放在可共享的协议模块。修改 DC589 先读 [协议规范](docs/protocols/dc589.md)，核对 BCD 兼容、设备及端口与命令会话匹配、持久化与确认顺序，以及迟到回执对端口占用的影响。离线或缺失功率不得视为零功率。

## 开发环境与验证

- 联调使用 [现有 Compose 开发栈](README.md#本地运行)，以 `/health/ready` 判定就绪。按任务启停容器，保留数据和依赖卷。前端渲染使用容器入口并查看浏览器控制台。一次性临时服务须避开已有端口，用后停止；禁止另起常驻宿主机服务或重复拉起交互式模拟器。
- 重建数据卷、`down -v`、重置开发库或清空 Redis 等破坏性动作需用户明确授权。模拟设备和模拟支付仅覆盖模拟链路。
- 后端业务改动跑 `make check`，无需连接数据库或启动容器。
- 依赖变化在 `backend/` 核对 `go.mod` 与 `go.sum` 并执行 `make vuln`；装配或构建变化构建受影响入口。
- 公开 JSON 变化加跑 `make test-contract`。
- 前端按 [开发与验证](README.md#开发与验证) 执行检查和目标构建。
- 数据库投影、枚举参数、状态写入、资金、行锁、唯一键及幂等改动，从仓库根目录加跑 `bash scripts/db/test-integration.sh`。
- Go 真库及并发集成测试使用隔离单库 `wattharbor` 和 Redis，禁止对开发栈执行未授权破坏性重置。缺少连接或观测权限时明确报告。测试写入优先回滚，持久夹具按完整主键清理并检查残留。
- 并发测试使用独立连接和确定性闸门，按 `FROM` 精确匹配目标表，用 `performance_schema` 确认等待。对承重的行锁、唯一键、隔离级别及幂等判断，移除相应保护后核实相关测试会失败。
- MySQL `REPEATABLE READ` 下，持有行锁后进行的普通聚合仍可能使用旧快照。额度判断须使用当前读，或在锁内维护已占用额度。依赖 `READ COMMITTED` 的重放路径须有测试固定隔离级别。
- 修改 `deploy/composer/compose.prod.yaml` 或 `deploy/caddy/Caddyfile` 时核对服务端口与网络隔离（内网接口及指标不对外暴露）、数据库运行账号最小权限、非模板凭据（含 `JWT_SECRET` 与微信密钥长度），并运行 `docker compose ... config --quiet` 与 Caddy 语法校验。
- 纯文档、注释和文案改动核对事实、引用、链接和差异。交付时报告实际执行的验证、剩余限制和未提交改动。
- 修改 `.github/workflows/` 时保持发布与 CI 隔离：`publish-images.yml` 仅由 `tags: ['v*']` 触发（禁止 `branches:` 与 `queue:`）、并发组固定 `ghcr-publish` 且 `cancel-in-progress: false`，用 `docker buildx bake` 发布；其余 CI 工作流不得包含 `tags:` 或 `docker buildx bake`。
- 各 CI 工作流按目录独立触发：`ci-backend.yml` 覆盖 `backend/**`、`Makefile`、`scripts/**` 并运行 `golangci/golangci-lint-action`、`make check`、`make test-contract`、`make vuln`、`make build-all` 及运维脚本语法检查（`bash -n`）与生产 Compose 校验（`compose.prod.yaml config --quiet`），不引用 `frontend/`；`ci-admin-web.yml` 与 `ci-user-h5.yml` 分别只覆盖各自目录并运行 `npm test`、`npm run lint`、`npm run build`，互不引用其他前端目录；`ci-miniprogram.yml` 只覆盖 `frontend/miniprogram/**` 并运行 `npm test`、`npm run check`。

## 技能与协作

- 按任务选择适用技能，优先加载用户指定的技能，调用示例工具前核对可用性。历史 Go 资料位于 [技能目录](.agents/skills/)。
- 用户要求委派时，先读对应的角色定义。[需求分析](.agents/agents/manager.md)、[代码评审](.agents/agents/reviewer.md) 或 [测试](.agents/agents/tester.md) 均有独立定义。明确任务、验收、文件范围和环境，避免修改同一文件或互相干扰的测试；主代理核对结果与证据。

### Issue tracker

- 所有议题统一保存在 GitHub Issues（通过 `gh` 查询与维护，创建时按 [Issue 模板](.github/ISSUE_TEMPLATE/work_item.md) 填写），本地不再保存议题文件；计划写明目标、依赖与验收标准，验收后在对应 Issue 记录结果。

### Triage labels

- 使用 `needs-triage`、`needs-info`、`ready-for-agent`、`ready-for-human`、`wontfix`。

### Domain docs

- 项目采用单上下文；领域术语边界与不可逆、反直觉的架构取舍直接记录在对应源码注释中。
