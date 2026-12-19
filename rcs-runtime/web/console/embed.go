// Package console 承载 RCS 调度运营工作台（控制台）的嵌入页产物。
//
// 与地图编辑器（web/map-editor）不同，控制台是「无构建」静态站点：源码即产物，
// 原生 HTML/CSS/ES Module，无 npm、无打包，直接经 go:embed 编入 rcs-api 二进制，
// 由 internal/api 挂载到 /console/。新增页面只需在 static/assets/pages/ 下增加模块。
package console

import "embed"

// StaticFS 是控制台静态站点根目录（含 index.html 与 assets/）。
// 使用 all: 前缀保证 assets 下的模块文件与点文件一并嵌入。
//
//go:embed all:static
var StaticFS embed.FS
