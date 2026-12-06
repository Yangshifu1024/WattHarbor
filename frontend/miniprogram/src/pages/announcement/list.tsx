import { PageHeader } from "../../runtime/ui";
import { Fragment } from "react";
import { Button, View } from "@tarojs/components";
import { useController } from "../../runtime";
import controller from "./list.controller";
import "./list.css";

export default function PageView() {
  const { data, event } = useController(controller);
  const { items, hasMore, loading, loadingMore, error, loadMoreError, needsLogin } = data;
  return (<>
    <View className="container account-page">
      <PageHeader title="公告" />
      {(items || []).map((item: any, index: number) => (
        <View className="card" key={String(item?.id ?? index)}>
          <View className="title">{item?.title}</View>
          <View className="text-secondary">{item?.timeText}</View>
          <View className="announcement-content">{item?.content}</View>
        </View>
      ))}
      {!!(loading) && (<View className="card">{"正在读取公告…"}</View>)}
      {!!(error) && (
        <View className="card error">
          <View>{error}</View>
          <Button className="account-action" onClick={event("reload", {})} disabled={loading}>{"重试"}</Button>
        </View>
      )}
      {!!(loadingMore) && (<View className="card">{"正在加载更多公告…"}</View>)}
      {!!(loadMoreError) && (
        <View className="card error">
          <View>{loadMoreError}</View>
          <Button className="account-action" onClick={event("loadMore", {})} disabled={loadingMore}>{"重试加载更多"}</Button>
        </View>
      )}
      {!!(!loading && !loadingMore && !error && !loadMoreError && hasMore) && (
        <Button className="account-action" onClick={event("loadMore", {})}>{"加载更多"}</Button>
      )}
      {!!(!loading && !loadingMore && !error && !loadMoreError && items?.length > 0 && !hasMore) && (
        <View className="text-secondary" style={{ textAlign: 'center', padding: '16rpx 0' }}>{"已显示全部公告"}</View>
      )}
      {!!(!loading && !error && !items?.length && !needsLogin) && (<View className="card">{"暂无生效公告"}</View>)}
    </View>
  </>);
}
