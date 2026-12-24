//go:build !kaede_bundle

package toolchain

// embeddedBundle 在未启用 kaede_bundle 的开发构建中保持为空，
// 使打开内置工具链的请求报告缺少发行资源。
var embeddedBundle string

// embeddedIndex 与发布构建共用索引入口。开发构建没有可信索引时不从本地缓存推断。
var embeddedIndex string

// embeddedTree 是完整目录树索引的空值，与工具链归档和关键文件索引同时缺省。
var embeddedTree string
