//go:build unix

package envshim

import (
	"fmt"
	"os"
	"syscall"
)

func invoke(file string, args, env []string) int {
	err := syscall.Exec(file, append([]string{file}, args...), env)
	fmt.Fprintln(os.Stderr, err)
	return 5
}
