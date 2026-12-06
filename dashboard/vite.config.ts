import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

// https://vite.dev/config/
export default defineConfig({
  plugins: [react()],
  server: {
    proxy: {
      // The Go service (internal/api).
      '/api': 'http://127.0.0.1:6942',
    },
  },
  build: {
    // Served by the Go service as its dashboard directory.
    outDir: '../.local/dist',
    emptyOutDir: true,
  },
})
