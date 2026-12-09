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
    rolldownOptions: {
      output: {
        codeSplitting: {
          groups: [
            { name: 'react', test: /\/node_modules\/(react|react-dom|react-router-dom|react-router)\//, priority: 30 },
            { name: 'antd-icons', test: /\/node_modules\/(@ant-design\/icons|@ant-design\/icons-svg)\//, priority: 25 },
            { name: 'rc-vendor', test: /\/node_modules\/(@rc-component|rc-)\//, priority: 20, maxSize: 450_000 },
            { name: 'antd', test: /\/node_modules\/antd\//, priority: 15, maxSize: 450_000 },
          ],
        },
      },
    },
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
