import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

// Vite 构建配置。
//
// 说明：
//   - base 使用相对路径 './'，构建产物可以被 go:embed 内嵌进控制面二进制，
//     通过任意前缀路径访问都不需要改写资源地址。
//   - dev 阶段通过 proxy 把 /api 转发到本地控制面，避免跨域。
export default defineConfig({
  plugins: [react()],
  base: './',
  build: {
    // 产物目录名与 go:embed 的 embed.FS 目录对应。
    outDir: 'dist',
    emptyOutDir: true,
  },
  server: {
    port: 5173,
    proxy: {
      '/api': {
        target: 'http://127.0.0.1:8081',
        changeOrigin: true,
      },
    },
  },
})
