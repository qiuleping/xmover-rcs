import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'

// D16-2 构建链：产物写入 web/map-editor/dist，由 embed.go 经 go:embed 编入 rcs-api。
// base 使用相对路径，使同一份产物既可挂载在 /ui/next/，也可在 RCS_MAP_UI=new 时挂载 /ui/。
export default defineConfig({
  base: './',
  plugins: [vue()],
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    sourcemap: false,
  },
})
