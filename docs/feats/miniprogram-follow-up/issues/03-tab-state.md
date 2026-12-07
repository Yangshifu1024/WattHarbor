Status: needs-triage

# 首页与我的导航保活

- 目标：评估微信端原生 tabBar 或等效方案，切换首页与我的时保留必要的页面状态。
- 依赖：明确需保留的状态与刷新时机，确认微信端与 H5 的导航和返回行为。
- 验收：双端核对一级页切换、次级页返回和扫码入口；切换账号不保留上一账号内容。

2026-12-06 真机观察项见[微信商户与真机验收清单](../../first-release/wechat-merchant-checklist.md#订阅消息与导航保活)。当前 `app.config.ts` 没有微信原生 tabBar。是否改成原生 tabBar 尚未决定，状态保持 `needs-triage`。
