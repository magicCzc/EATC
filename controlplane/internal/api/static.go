package api

import (
	"io/fs"
	"net/http"
	"path"
	"strings"
)

// StaticHandler 返回前端控制台的静态文件处理器。
//
// 参数说明：
//   - distFS: [fs.FS] 前端构建产物的文件系统，通常是 web.DistFS 的子目录
//
// 返回说明：
//   - [http.Handler] 静态文件处理器
//
// 说明：
//
//	前端是单页应用（SPA），路由由浏览器侧接管，
//	所以任何「路径对应的文件不存在」的请求都要回落到 index.html，
//	否则用户刷新 /usage 这类前端路由会直接 404。
//
//	静态资源用内容哈希命名（Vite 默认行为），可以安全地长期缓存；
//	index.html 则不能缓存，否则发版后用户拿到的还是旧页面。
func StaticHandler(distFS fs.FS) http.Handler {
	fileServer := http.FileServer(http.FS(distFS))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 只处理读方法；写方法交给具体路由，避免误把 POST 返回成首页。
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "方法不允许", http.StatusMethodNotAllowed)
			return
		}

		// 归一化路径，剔除前导斜杠并防止路径穿越。
		cleanPath := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if cleanPath == "" || cleanPath == "." {
			cleanPath = "index.html"
		}

		// 命中的静态资源直接返回。
		if _, err := fs.Stat(distFS, cleanPath); err == nil {
			if cleanPath == "index.html" {
				w.Header().Set("Cache-Control", "no-cache")
			} else {
				// Vite 产物带内容哈希，可长期缓存。
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			fileServer.ServeHTTP(w, r)
			return
		}

		// 其余路径一律回落到 index.html，交给前端路由处理。
		w.Header().Set("Cache-Control", "no-cache")
		data, err := fs.ReadFile(distFS, "index.html")
		if err != nil {
			http.Error(w, "前端资源未构建，请先在 web 目录执行 npm run build",
				http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	})
}
