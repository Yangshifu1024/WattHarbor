const fs = require('node:fs');
const path = require('node:path');

const root = path.resolve(__dirname, '..');
const miniprogramRoot = path.join(root, 'miniprogram');

function controllerPath(relative) {
  return path.join(miniprogramRoot, relative.replace(/\.ts$/, '.js'));
}

function controllerSource(filename) {
  return fs.readFileSync(filename, 'utf8');
}

function sessionSource() {
  // app.js 顶部会 require('./config')，沙箱求值时通过传入的 require 或直接内联 config 逻辑提供。
  return fs.readFileSync(path.join(miniprogramRoot, 'app.js'), 'utf8');
}

module.exports = { controllerPath, controllerSource, sessionSource, miniprogramRoot };
