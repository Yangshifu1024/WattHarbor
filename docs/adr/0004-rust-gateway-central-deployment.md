---
status: accepted
---

# Rust 后端由 Gateway 和 Central 分别运行，模拟器独立交付

当前 `wattharbor` 进程统一装配五个模块，内部调用已经使用 HTTP 请求契约和服务令牌。Rust 重构将设备接入放入 `gateway`，将公开 API、业务用例及后台业务任务放入 `central`。`simulator` 作为第三个可执行应用，经真实设备协议接入 Gateway，按需在开发和验收环境运行。

拆分后，设备连接和业务服务可分别部署、重启。TCP 连接仍由 Gateway 进程持有，Gateway 重启会触发设备重连。原来的进程内调用会遇到网络超时和提交结果未知，必须复用持久化的命令、回执、投递标记及已有重试身份恢复。首轮采用现有内部 HTTP/JSON 契约和 MySQL 布局，便于 Go 与 Rust 交叉验证、分次切换及回滚。Central 内继续按业务用例管理事务。

目标架构已确认。现网和现有开发栈在实施及切换期间仍按 ADR 0003 运行，切换完成后更新其状态。实施与验收见 [Rust 后端重构方案](../feats/rust-backend-refactor/spec.md)，依赖与技术验证见 [Rust 技术选型](../feats/rust-backend-refactor/technology-stack.md)。
