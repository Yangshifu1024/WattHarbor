import { useRef, useReducer } from 'react'
import { useLoad, useDidShow, useDidHide, useUnload, usePullDownRefresh, useReachBottom } from '@tarojs/taro'

/** 生命周期可选。具体控制器还可声明任意业务方法，泛型会保留它们。 */
export interface ControllerHooks {
  /** 路由 query。缺省键表示未传，空字符串表示传了空值。 */
  onLoad?: (query: Record<string, string | undefined>) => void | Promise<unknown>
  onShow?: () => void | Promise<unknown>
  onHide?: () => void
  onUnload?: () => void
  onPullDownRefresh?: () => void | Promise<unknown>
  onReachBottom?: () => void
}

/**
 * 页面控制器。
 * data 是页面状态，创建实例时深拷贝，避免多个页面共享同一份初始值。
 * TData 保留 JS 控制器里的字段；不要求先把控制器改成 TS。
 */
export type PageController<TData extends object = object> = ControllerHooks & {
  data: TData
}

interface ControllerRuntime {
  /** 页面仍挂在 React 树中时为 true。卸载后 setData 只改数据，不再触发渲染。 */
  _reactMounted: boolean
  /**
   * 按微信 setData 的路径写入 data。
   * 键支持 a.b 与 a[0].b。中间节点为假值时换成新对象，与原先 `||=` 一致。
   * callback 在写入并请求重绘之后同步调用；没有回调时不额外返回。
   */
  setData: (patch: object, callback?: () => void) => void
}

export function defineController<T>(value: T): T { return value }

function writeDataPath(root: object, key: string, value: unknown) {
  const path = key.replace(/\[(\d+)\]/g, '.$1').split('.')
  let cursor = root as Record<string, unknown>
  for (let i = 0; i < path.length - 1; i++) {
    const part = path[i]
    if (!cursor[part]) cursor[part] = {}
    cursor = cursor[part] as Record<string, unknown>
  }
  cursor[path[path.length - 1]] = value
}

interface ControllerEvent {
  currentTarget?: { dataset?: Record<string, unknown> }
  detail?: unknown
}

interface ControllerBinding<T extends ControllerHooks & { data: object }> {
  /** 深拷贝后的页面状态，字段与传入控制器的 data 一致。 */
  data: T['data']
  /** 把视图事件转成控制器方法调用。dataset 使用渲染时的原始值，避免 data-* 把数字改成字符串。 */
  event: (name: string, dataset?: Record<string, unknown>) => (value: ControllerEvent) => unknown
  /** 控制器实例。除声明的方法外，运行中还可以挂 _generation 等字段。 */
  page: T & ControllerRuntime
}

// 每次进入页面创建新控制器，保留支付和会话的并发保护；React 渲染界面，Taro 管理页面生命周期。
export function useController<T extends ControllerHooks & { data: object }>(definition: T): ControllerBinding<T> {
  const [, redraw] = useReducer((n: number) => n + 1, 0)
  const ref = useRef<(T & ControllerRuntime) | null>(null)
  if (!ref.current) {
    const instance = {
      ...definition,
      data: JSON.parse(JSON.stringify(definition.data)) as T['data'],
      _reactMounted: true,
    } as T & ControllerRuntime
    const bag = instance as unknown as Record<string, unknown>
    for (const key of Object.keys(bag)) {
      const value = bag[key]
      if (typeof value === 'function') bag[key] = value.bind(instance)
    }
    instance.setData = (patch, callback) => {
      for (const [key, value] of Object.entries(patch)) writeDataPath(instance.data, key, value)
      if (instance._reactMounted) redraw()
      callback?.()
    }
    ref.current = instance
  }
  const page = ref.current
  useLoad(query => { page._reactMounted = true; page.onLoad?.(query) })
  useDidShow(() => { page._reactMounted = true; page.onShow?.() })
  useDidHide(() => { page.onHide?.() })
  useUnload(() => { page._reactMounted = false; page.onUnload?.() })
  usePullDownRefresh(() => { page.onPullDownRefresh?.() })
  useReachBottom(() => { page.onReachBottom?.() })
  const event = (name: string, dataset: Record<string, unknown> = {}) => (value: {
    currentTarget?: { dataset?: Record<string, unknown> }
    detail?: unknown
  }) => {
    // DOM 的 data-* 可能把数字 ID 转成字符串；向控制器传递渲染时的原始值和类型。
    const currentTarget = { ...value.currentTarget, dataset: { ...value.currentTarget?.dataset, ...dataset } }
    const handler = (page as unknown as Record<string, unknown>)[name] as ((arg: unknown) => unknown) | undefined
    return handler?.({ ...value, currentTarget, detail: value.detail || {} })
  }
  return { data: page.data, event, page }
}
