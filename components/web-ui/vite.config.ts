import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';
import path from 'path';

export default defineConfig({
  plugins: [react()],
  resolve: {
    alias: {
      '@': path.resolve(__dirname, './src'),
    },
  },
  server: {
    port: 5173,
    // Binds every interface by default so the Web-UI is reachable from other
    // machines on the network. Set OPENVELO_BIND_HOST to pin a specific
    // address (e.g. 127.0.0.1 to keep the dev server loopback-only).
    host: process.env.OPENVELO_BIND_HOST || '0.0.0.0',

    proxy: {
      // noVNC WebSocket bridge (server.ts handleVncUpgrade). Must precede
      // '/api', which is HTTP-only: Vite uses the first matching key.
      '/api/vnc': {
        target: 'ws://127.0.0.1:3000',
        ws: true,
      },
      '/api': {
        target: 'http://127.0.0.1:3000',
        timeout: 600_000,
        proxyTimeout: 600_000,
      },
      '/ws': {
        target: 'ws://127.0.0.1:3000',
        ws: true,
      },
    },
  },
  build: {
    outDir: 'dist',
  },
});
