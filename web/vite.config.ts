import tailwindcss from '@tailwindcss/vite'
import react from '@vitejs/plugin-react'
import path from 'node:path'
import { defineConfig } from 'vite'

const rootDir = import.meta.dirname

// https://vite.dev/config/
export default defineConfig({
  plugins: [react(), tailwindcss()],
  resolve: {
    alias: {
      '@': path.resolve(rootDir, './src'),
    },
  },
  build: {
    outDir: path.resolve(rootDir, '../internal/webui/dist'),
    emptyOutDir: true,
  },
  // `npm run dev` serves the SPA with hot reload and forwards API calls to a
  // running daemon (default dashboard address).
  server: {
    proxy: {
      '/api': 'http://127.0.0.1:7391',
    },
  },
})
