import { defineController, getApp, wx } from "../../runtime";
const announcementApp = getApp();
const PAGE_SIZE = 20;

/** 格式化公告发布时间为本地可读字符串；缺失 start_at 时回落空串。 */
function formatAnnouncement(item) {
  return {
    ...item,
    timeText: item?.start_at ? new Date(item.start_at).toLocaleString() : '',
  };
}

/**
 * 公开公告分页控制器。
 * 支持首屏加载、下拉刷新重置、触底/点击加载更多及按 id 去重；
 * 刷新前发起的过期响应会被 _generation 拦截，避免污染新页面状态。
 * 离开页面再进入时必须重新请求：onShow/onHide 会先推进 _generation，
 * 若刷新因 loading 直接返回，进行中的响应被丢弃后不会再发请求，页面会停在“正在读取”。
 */
export default defineController({
  _pageSize: PAGE_SIZE,
  data: {
    items: [],
    page: 0,
    total: null,
    hasMore: false,
    loading: false,
    loadingMore: false,
    error: '',
    loadMoreError: '',
    needsLogin: false,
  },
  onShow() { this._gone = false; this._generation = (this._generation || 0) + 1; return this.load(true); },
  onHide() { this._gone = true; this._generation++; },
  onUnload() { this.onHide(); },
  onPullDownRefresh() { return this.load(true).finally(() => wx.stopPullDownRefresh()); },
  onReachBottom() {
    if (this.data.hasMore && !this.data.loading && !this.data.loadingMore && !this.data.loadMoreError) {
      return this.loadMore();
    }
  },
  reload() { return this.load(true); },
  loadMore() { return this.load(false); },
  async load(reset = true) {
    // Taro 事件绑定会向方法传事件对象，仅显式传入 false 时视为加载下一页。
    const isReset = reset !== false;
    // 刷新覆盖进行中的首屏或翻页请求；只有加载下一页时才拒绝重入。
    if (!isReset && (this.data.loading || this.data.loadingMore || !this.data.hasMore)) return;
    const generation = isReset ? ++this._generation : this._generation;
    const nextPage = isReset ? 1 : this.data.page + 1;
    const pageSize = this._pageSize;
    this.setData(
      isReset
        ? { loading: true, loadingMore: false, error: '', loadMoreError: '', hasMore: false }
        : { loadingMore: true, loadMoreError: '' }
    );
    try {
      const result = await announcementApp.request(
        'GET',
        '/user/announcement/list',
        { page: nextPage, page_size: pageSize },
        false
      );
      if (this._gone || generation !== this._generation) return;
      if (!result || !Array.isArray(result.items)) throw new Error('公告列表响应异常');

      const incoming = result.items.map(formatAnnouncement);
      const existing = isReset ? [] : (this.data.items || []);
      const seen = new Set(existing.map((item) => String(item.id)));
      const appended = incoming.filter((item) => {
        const key = String(item.id);
        if (seen.has(key)) return false;
        seen.add(key);
        return true;
      });
      const nextItems = existing.concat(appended);
      const total = Number.isInteger(result.total) && result.total >= 0 ? result.total : null;
      const hasMore = total !== null
        ? nextItems.length < total && incoming.length > 0
        : incoming.length >= pageSize;

      this.setData({
        items: nextItems,
        page: nextPage,
        total,
        hasMore,
      });
    } catch (error) {
      if (this._gone || generation !== this._generation) return;
      const message = error.message || '公告读取失败';
      this.setData(isReset ? { error: message } : { loadMoreError: message });
    } finally {
      if (!this._gone && generation === this._generation) {
        this.setData(isReset ? { loading: false } : { loadingMore: false });
      }
    }
  },
});
