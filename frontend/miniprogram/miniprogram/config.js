// 小程序环境配置：按微信运行时 envVersion 区分开发、体验与正式版。
// 正式版（release）强制关闭开发登录与模拟支付；本地覆盖可复制 config.local.example.js 为 config.local.js。

const ENV_DEFAULTS = {
  // 本地开发默认连接本地 Docker Compose 的 Central 入口；可在 config.local.js 覆盖。
  develop: {
    apiBase: 'http://127.0.0.1:8080/api/v1',
    developmentLogin: true,
  },
  // 体验版默认走正式微信登录，发布前请将 apiBase 替换为实际 HTTPS 域名。
  trial: {
    apiBase: 'https://api.example.com/api/v1',
    developmentLogin: false,
  },
  // 正式版强制使用真实微信登录与微信支付，禁止任何本地配置开启开发登录。
  release: {
    apiBase: 'https://api.example.com/api/v1',
    developmentLogin: false,
  },
};

function readEnvVersion(wxApi) {
  try {
    const info = wxApi && typeof wxApi.getAccountInfoSync === 'function' ? wxApi.getAccountInfoSync() : null;
    const version = info && info.miniProgram && info.miniProgram.envVersion;
    if (version === 'develop' || version === 'trial' || version === 'release') return version;
  } catch (_) {
    // 忽略不支持 getAccountInfoSync 的运行环境。
  }
  return 'develop';
}

function readLocalOverrides(requireFn) {
  // 拼接路径避免微信开发者工具静态分析因 gitignored 本地文件不存在而报错。
  const localPath = './config.' + 'local.js';
  try {
    const mod = requireFn(localPath);
    return mod && typeof mod === 'object' ? mod : {};
  } catch (_) {
    return {};
  }
}

function resolveConfig(options = {}) {
  const wxApi = options.wx || (typeof wx !== 'undefined' ? wx : null);
  const requireFn = options.require || (typeof require === 'function' ? require : null);
  const envVersion = options.envVersion || readEnvVersion(wxApi);
  const defaults = ENV_DEFAULTS[envVersion] || ENV_DEFAULTS.release;
  const local = options.local || (requireFn ? readLocalOverrides(requireFn) : {});

  let apiBase = typeof local.apiBase === 'string' && local.apiBase ? local.apiBase : defaults.apiBase;
  let developmentLogin =
    typeof local.developmentLogin === 'boolean' ? local.developmentLogin : defaults.developmentLogin;

  if (envVersion === 'develop' && wxApi && typeof wxApi.getStorageSync === 'function') {
    try {
      const storedBase = wxApi.getStorageSync('cp_dev_api_base');
      if (typeof storedBase === 'string' && storedBase) apiBase = storedBase;
      const storedMode = wxApi.getStorageSync('cp_dev_login_mode');
      if (storedMode === 'wechat') developmentLogin = false;
      else if (storedMode === 'development') developmentLogin = true;
    } catch (_) {
      // 忽略存储读取异常。
    }
  }

  // 安全不变量：release 正式版绝不允许开启开发登录。
  if (envVersion === 'release') {
    developmentLogin = false;
  }

  return {
    envVersion,
    apiBase: apiBase.replace(/\/$/, ''),
    developmentLogin,
  };
}

module.exports = {
  ENV_DEFAULTS,
  resolveConfig,
};
