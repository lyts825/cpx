// Package notices 提供随可执行文件分发的第三方声明，离线查看时无需访问源码目录。
package notices

import (
	_ "embed"
	"io"
)

//go:embed THIRD_PARTY.txt
var thirdParty string

// Write 按原文输出嵌入的声明。写入失败时把错误交给命令入口处理。
func Write(w io.Writer) error {
	_, err := io.WriteString(w, thirdParty)
	return err
}
