import Taro from '@tarojs/taro'
import { application } from './session'

export const developmentLogin = process.env.TARO_APP_LOGIN_MODE === 'development'
export const isH5 = process.env.TARO_ENV === 'h5'

// 显式引用 Taro API，让编译器加入 H5 实现；调用时读取 API，避免使用初始化前的对象。
export const wx: any = new Proxy({
  request: (options: any) => Taro.request(options),
  getStorageSync: (key: string) => Taro.getStorageSync(key),
  setStorageSync: (key: string, value: any) => Taro.setStorageSync(key, value),
  removeStorageSync: (key: string) => Taro.removeStorageSync(key),
  navigateTo: (options: any) => Taro.navigateTo(options),
  navigateBack: (options: any) => Taro.navigateBack(options),
  switchTab: (options: any) => Taro.switchTab(options),
  // 底部导航已改为自定义组件，页面之间用 reLaunch 跳转；原生 tabBar 未配置时 switchTab 会失败。
  reLaunch: (options: any) => Taro.reLaunch(options),
  showModal: (options: any) => Taro.showModal(options),
  showToast: (options: any) => Taro.showToast(options),
  stopPullDownRefresh: (options?: any) => Taro.stopPullDownRefresh(options),
  getLocation: (options: any) => Taro.getLocation(options),
  openLocation: (options: any) => Taro.openLocation(options),
  makePhoneCall: (options: any) => Taro.makePhoneCall(options),
  setClipboardData: (options: any) => Taro.setClipboardData(options),
  login(options: any) {
    if (!developmentLogin) return Taro.login(options)
    const account = Taro.getStorageSync('cp_development_account') || 'tester-1'
    const result = { code: 'dev:' + account, errMsg: 'login:ok' }
    options.success?.(result); options.complete?.(result)
    return Promise.resolve(result)
  },
  async requestPayment(options: any) {
    if (options.provider !== 'simulation') {
      if (isH5) { const error = { errMsg: 'H5 当前仅支持本地模拟支付；微信支付需在微信端配置商户' }; options.fail?.(error); return }
      return Taro.requestPayment(options)
    }
    try {
      const accepted = await Taro.showModal({ title: '开发模拟支付', content: '确认后由服务端处理真实业务回调，不会扣取真实资金。' })
      if (!accepted.confirm) throw { errMsg: 'requestPayment:fail cancel' }
      // 模拟确认走 application.request。入参 options.merchantOrderNo 是商户单号。
      // 成功时调用 options.success；取消或业务失败时调用 options.fail。访问令牌过期由会话层刷新并重试，服务间令牌不得进入前端。
      await application.request('POST', '/user/development/payments/confirm', { merchant_order_no: options.merchantOrderNo })
      options.success?.({ errMsg: 'requestPayment:ok' }); options.complete?.({})
    } catch (error: any) { options.fail?.({ errMsg: error.errMsg || error.message }); options.complete?.(error) }
  },
  // scanCode 在 H5 不打开相机。入参 options 可带 fail 与 complete。出参是被拒绝的 Promise，错误对象含 errMsg 与 message。
  // 微信端把调用转给 Taro.scanCode，并返回其 Promise。
  scanCode(options: any) {
    if (!isH5) return Taro.scanCode(options)
    const text = '当前浏览器请使用下方二维码内容输入框，可输入设备编号或端口码。'
    const error = { errMsg: text, message: text }
    const rejected = Promise.reject(error)
    // 回调式调用方不会 await 返回值。这里只标记拒绝已处理，返回的 Promise 仍然拒绝。
    rejected.catch(() => {})
    options?.fail?.(error); options?.complete?.(error)
    return rejected
  },
}, { get(target: any, key: string) { return key in target ? target[key] : (Taro as any)[key] } })
