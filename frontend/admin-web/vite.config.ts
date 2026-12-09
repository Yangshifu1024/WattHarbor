import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';
import path from 'node:path';

export default defineConfig({
  plugins: [react()],
  base: '/admin/',
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    sourcemap: false,
    // 依赖 App.tsx 的 React.lazy 由 Rolldown 按真实依赖图自然分包，禁止按 maxSize 硬拆 @rc-component/antd，以免触发循环依赖初始化异常。
  },
  resolve: {
    alias: {
      '@': path.resolve(import.meta.dirname, 'src'),
    },
  },
  server: {
    port: 5173,
    strictPort: true,
    watch: process.env.DEV_USE_POLLING === 'true'
      ? { usePolling: true, interval: 500 }
      : undefined,
    // 后台只代理 /api/v1/admin/*，服务间接口不对浏览器开放。
    proxy: {
      '/api/v1/admin': {
        target: process.env.DEV_API_PROXY_TARGET || process.env.VITE_API_BASE || 'http://127.0.0.1:8080',
        changeOrigin: true,
      },
    },
  },
});
