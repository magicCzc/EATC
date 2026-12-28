// Package web 内嵌并导出前端控制台构建产物。
//
// 为什么要内嵌（embed）：
//   - 控制面服务编译产物是单个可执行文件，部署时不需要额外拷贝静态资源目录。
//   - 前端页面与后端 API 同源，不需要处理跨域与 CORS 配置。
//
// 使用前提：
//   - 需要先在 web 目录执行 `npm run build` 生成 dist/，
//     否则 go:embed 会因为找不到目录而编译失败。
package web

import "embed"

// DistFS 是内嵌的前端构建产物。
//
// 说明：
//   - 目录下所有文件（含 index.html、assets/）会被编译进可执行文件。
//   - 通过 api.Server 挂载到根路径，浏览器访问控制台地址即可打开。
//
//go:embed all:dist
var DistFS embed.FS
