//go:build cpx_bundle

package env

import _ "embed"

// shimBundle 随发行构建嵌入压缩的独立工具入口，安装时先检查摘要再解压。
//
//go:embed bundles/cpx-shim.zst
var shimBundle string
