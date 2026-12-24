//go:build !kaede_bundle

package env

// shimBundle 在开发构建中留空，使环境安装流程改用显式指定或当前运行的可执行文件。
const shimBundle = ""
