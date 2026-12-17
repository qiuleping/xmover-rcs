import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'

// D16-1 地图编辑器构建配置：产物固定挂在同源 /ui/next/ 下，
// 管理接口沿用 rcs-api 的 /api/v1/sites/{siteId} 前缀（同源，免跨域）。
// RCS_MAP_UI 三态开关由 rcs-api 侧决定，前端只提供静态产物，不感知开关值。
export default defineConfig({
  base: '/ui/next/',
  plugins: [vue()],
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    // 单页产物便于 rcs-api 以嵌入资源方式托管；仍保留独立 JS/CSS 以利缓存。
    assetsInlineLimit: 4096
  },
  server: {
    port: 5174,
    proxy: {
      // 本地开发直连 rcs-api，避免浏览器跨域。
      '/api': {
        target: process.env.RCS_API_PROXY || 'http://127.0.0.1:8080',
        changeOrigin: true
      }
    }
  }
})
