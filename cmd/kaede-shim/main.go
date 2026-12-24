// Command kaede-shim 是虚拟环境中的独立工具入口，按调用名选择实际工具。
package main

import (
	"os"

	"kaede/internal/envshim"
)

// main 原样转交启动路径和参数，让代理定位所属环境，并把执行结果传回调用方。
func main() { os.Exit(envshim.Main(os.Args)) }
