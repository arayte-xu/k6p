// Package web 把控制台静态资源编译进二进制，部署时不需要额外的 nginx 或 CDN。
package web

import "embed"

// FS 是内嵌的控制台资源。
//
//go:embed index.html app.js style.css
var FS embed.FS