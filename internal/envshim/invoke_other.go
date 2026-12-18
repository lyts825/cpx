//go:build !unix

package envshim

// invoke 在非 Unix 平台以子进程运行选定工具，等待结束后返回其退出状态。
func invoke(file string, args, env []string) int { return child(file, args, env) }
