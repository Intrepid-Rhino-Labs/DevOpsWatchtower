import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'
import tailwindcss from '@tailwindcss/vite'

// WATCHTOWER_API points the dev proxy at a dev server on another port.
const api = process.env.WATCHTOWER_API ?? 'http://localhost:7799'

export default defineConfig({
  plugins: [vue(), tailwindcss()],
  build: { outDir: 'dist', emptyOutDir: true, assetsDir: 'assets' },
  server: { proxy: { '/api': api, '/__test': api, '/auth/link': { target: api, bypass: (req) => (req.method === 'GET' ? req.url : undefined) } } },
})
