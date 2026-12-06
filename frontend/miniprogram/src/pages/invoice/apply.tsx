import { PageHeader } from "../../runtime/ui";
import { Fragment } from "react";
import { Button, Input, Picker, View } from "@tarojs/components";
import { useController } from "../../runtime";
import { inlineStyle, StationMap } from "../../runtime/components";
import controller from "./apply.controller";
import "./apply.css";

export default function PageView() {
const { data, event } = useController(controller);
const { orders, orderLabels, orderIndex, selected, invoiceTypeIndex, invoiceTypes, title, taxNo, email, loading, loadingMore, loadingDetail, submitting, needsLogin, error, notice, hasMore } = data;
return (<><View className="container account-page"><PageHeader title="申请发票" />{!!(needsLogin) && (<View className="card"><View>{"登录后申请发票"}</View>
<Button className="account-action" type="primary" onClick={event("login", {})}>{"微信登录"}</Button></View>)}
{!!(!(needsLogin)) && (<View className="card"><View className="heading">{"申请充电订单发票"}</View>
<View className="page-footnote">仅列出已完成且费用大于零的订单，可继续加载更早的订单</View><Picker range={orderLabels} value={orderIndex} onChange={event("onOrderSelect", {})}><View className="field">{orderIndex >= 0 ? orderLabels?.[orderIndex] : '选择已完成的充电订单'}</View></Picker>
{!!(hasMore) && (<Button className="account-action" onClick={event("loadMore", {})} loading={loadingMore} disabled={loading || loadingMore || loadingDetail || submitting}>{"加载更多"}</Button>)}
{!!(loadingDetail) && (<View className="text-secondary">{"正在核对实付金额…"}</View>)}
{!!(selected) && (<View className="invoice-amount">{"订单实付金额：¥"}
{selected?.amountText}</View>)}
<Picker range={invoiceTypes} value={invoiceTypeIndex} onChange={event("onType", {})}><View className="field">{"发票类型："}
{invoiceTypes?.[invoiceTypeIndex]}
{" ▾"}</View></Picker>
<Input placeholder="发票抬头" maxlength={128} value={title} onInput={event("onTitle", {})}></Input>
{!!(invoiceTypeIndex === 1) && (<Input placeholder="纳税人识别号" maxlength={32} value={taxNo} onInput={event("onTaxNo", {})}></Input>)}
<Input placeholder="接收邮箱（选填）" maxlength={128} value={email} onInput={event("onEmail", {})}></Input>
<Button className="account-action" type="primary" onClick={event("submit", {})} loading={submitting} disabled={submitting || loadingDetail || !selected}>{"提交申请"}</Button></View>)}
{!!(loading) && (<View className="card">{"正在读取已完成订单…"}</View>)}
{!!(error) && (<View className="card error"><View>{error}</View>
<Button className="account-action" onClick={event("loadOrders", {})} disabled={loading || submitting}>{"重试"}</Button></View>)}
{!!(notice) && (<View className="card success">{notice}</View>)}
{!!(!loading && !loadingMore && !error && !needsLogin && !orders?.length && !hasMore) && (<View className="card">{"没有可申请开票的已完成订单"}</View>)}
{!!(!loading && !loadingMore && !error && !needsLogin && !orders?.length && hasMore) && (<View className="card">{"当前页暂无可申请开票的订单，可点击“加载更多”继续查找"}</View>)}</View>
</>);
}
