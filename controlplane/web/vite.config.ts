import { defineConfig, type Plugin } from 'vite'
import react from '@vitejs/plugin-react'
import { writeFileSync, mkdirSync } from 'node:fs'
import { resolve } from 'node:path'

/**
 * 保证构建产物目录里保留 .gitkeep 占位文件。
 *
 * 为什么需要它：
 *   go:embed 要求被内嵌的目录非空，仓库里用 dist/.gitkeep 占位，
 *   保证「只 clone 不构建」时控制面也能编译。
 *   但 Vite 构建时 emptyOutDir 会清空 dist，把 .gitkeep 一并删掉，
 *   导致本地构建后 git status 出现 dist/.gitkeep 的意外删除。
 *
 * 做法：
 *   构建收尾时把 .gitkeep 写回去。
 */
function keepGitkeepPlugin(): Plugin {
  return {
    name: 'eatc-keep-gitkeep',
    // closeBundle 在产物写盘完成后触发，时机上最稳妥。
    closeBundle() {
      const outDir = resolve(__dirname, 'dist')
      mkdirSync(outDir, { recursive: true })
      writeFileSync(resolve(outDir, '.gitkeep'), '')
    },
  }
}

// Vite 构建配置。
//
// 说明：
//   - base 使用相对路径 './'，构建产物可以被 go:embed 内嵌进控制面二进制，
//     通过任意前缀路径访问都不需要改写资源地址。
//   - dev 阶段通过 proxy 把 /api 转发到本地控制面，避免跨域。
export default defineConfig({
  plugins: [react(), keepGitkeepPlugin()],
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
