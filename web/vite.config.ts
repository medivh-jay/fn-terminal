import { defineConfig } from 'vite';
export default defineConfig({
  base: '/app/com-medivh-terminal/',
  build: { outDir: '../internal/server/static', emptyOutDir: true },
  server: {
    proxy: {
      '/app/com-medivh-terminal/api': 'http://127.0.0.1:8088',
      '/app/com-medivh-terminal/ws': { target: 'ws://127.0.0.1:8088', ws: true },
    },
  },
});
