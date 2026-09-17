import react from '@vitejs/plugin-react';
import { defineConfig } from 'vite';

// dev 联调通路（#137）：本机先执行
//   kubectl -n agents port-forward svc/control-plane 8090:8090
// vite dev server 把 /v1 代理到 localhost:8090——页面代码只使用相对路径 /v1，
// 同源无 CORS；生产静态托管形态（ADR 0008 后续）沿同一反代约定。
export default defineConfig({
  plugins: [react()],
  server: {
    proxy: {
      '/v1': 'http://localhost:8090',
    },
  },
});
