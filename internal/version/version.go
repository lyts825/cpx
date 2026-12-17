// Package version 提供各平台共用的程序版本和版本分支标识。
package version

import (
	_ "embed"
	"strings"
)

// Edition 区分个人版和团队版，防止两者连接到同一个用户级构建服务。
const Edition = "personal"

//go:embed VERSION
var release string

// String 读取编译时嵌入的版本号，去掉版本文件末尾的换行，供命令和元数据共用。
func String() string { return strings.TrimSpace(release) }
