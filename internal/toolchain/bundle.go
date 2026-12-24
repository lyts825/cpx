//go:build kaede_bundle

package toolchain

import _ "embed"

// embeddedBundle 保存发布程序自带的原始压缩归档。用字符串保留只读字节，安装时再按流解压。
//
//go:embed bundles/toolchain.tar.zst
var embeddedBundle string

// embeddedIndex 描述工具入口、运行库、许可证和关键文件分块摘要，
// 读取前须与发布时注入的摘要比对。
//
//go:embed bundles/cpx-toolchain.json
var embeddedIndex string

// embeddedTree 保存压缩的完整成员清单，供安装与全量验证逐项核对目录树。
//
//go:embed bundles/cpx-toolchain-tree.json.zst
var embeddedTree string
