//go:build unix

package envshim

import (
	"fmt"
	"os"
	"syscall"
)

// invoke 在 Unix 上用真实工具替换当前进程。成功后不再返回，只有替换失败时才打印诊断。
func invoke(file string, args, env []string) int {
	err := syscall.Exec(file, append([]string{file}, args...), env)
	fmt.Fprintln(os.Stderr, err)
	return 5
}
