import react from '@vitejs/plugin-react';
import { defineConfig } from 'vite';

// Keep the browser Host so cookie-authenticated writes pass same-origin checks.
export default defineConfig({
  plugins: [react()],
  server: {
    proxy: {
      '/v1': { target: 'http://127.0.0.1:8090', changeOrigin: false },
    },
  },
});
