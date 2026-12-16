import { fileURLToPath } from 'node:url';
import react from '@vitejs/plugin-react';
import { defineConfig } from 'vitest/config';

// Keep the browser Host so cookie-authenticated writes pass same-origin checks.
export default defineConfig({
  plugins: [react()],
  resolve: {
    alias: {
      '@': fileURLToPath(new URL('./src', import.meta.url)),
    },
  },
  build: {
    rollupOptions: {
      output: {
        manualChunks(id) {
          if (!id.includes('node_modules')) return;
          if (id.includes('@codemirror') || id.includes('@lezer')) return 'codemirror';
          if (id.includes('@base-ui')) return 'base-ui';
          if (id.includes('@phosphor-icons')) return 'icons';
          if (id.includes('@tanstack') || id.includes('react-router')) return 'app-vendor';
          if (id.includes('react-dom') || id.includes('/react/')) return 'react-vendor';
        },
      },
    },
  },
  server: {
    proxy: {
      '/v1': { target: 'http://127.0.0.1:8090', changeOrigin: false },
    },
  },
  test: {
    // Self-hosted CI runners expose many host cores inside a 4-core/6-GiB slot
    // while Go and web verification run concurrently.
    maxWorkers: process.env.CI ? 3 : undefined,
    testTimeout: 15_000,
  },
});
