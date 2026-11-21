// Package prompts 内嵌系统提示词。
//
// 提示词统一放在本目录，按模块一个文件，便于整体维护与评审。
// 同时支持从磁盘同名目录覆盖（便于运行时调提示词而不必重新编译）。
package prompts

import "embed"

//go:embed *.md shared/*.md
var FS embed.FS
