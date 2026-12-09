// 复制此文件为 config.local.js（已加入 .gitignore）即可在本地覆盖接口地址或登录模式。
// 注意：release 正式版环境下 developmentLogin 始终被 config.js 强制关闭。
module.exports = {
  apiBase: 'http://127.0.0.1:8080/api/v1',
  developmentLogin: true,
};
