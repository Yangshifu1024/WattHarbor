# 议题索引

- [首发上线验收](first-release/spec.md)：微信单次扫码充电、钱包充值和在线卡的首发范围及验收证据。真实商户与真机步骤见[验收清单](first-release/wechat-merchant-checklist.md)，本地夹具不代替该项通过。
- [小程序后续工作](miniprogram-follow-up/spec.md)：下单用券、订阅消息、导航保活与实机验收。
- [审查后续分诊](review-follow-up/spec.md)：尚缺测量或产品决策的事项，不是已确认缺陷或发布承诺。
- [Go 后端整体重构](go-backend-refactor/spec.md)：后端从 Rust 迁回 Go 1.27+（Laravel Go + `shipfastlabs/grant` + `gnet/v2`），采用三域解耦、双端口隔离与并行交叉验收方案。
- Rust 后端重构已实施，旧 Go 后端源码已清退。真实商户、实机和生产切换待验收。[重构方案](rust-backend-refactor/spec.md) · [Rust 技术选型](rust-backend-refactor/technology-stack.md) · [全量验证](rust-backend-refactor/spec.md#全量功能验证)

议题格式见[跟踪约定](../agents/issue-tracker.md)。已完成的旧路线图和报告可在 Git 历史中查阅，不作为现行规则。部署与真实链路验收见[运行手册](../operations.md#上线验收)。
