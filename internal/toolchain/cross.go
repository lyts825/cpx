//go:build kaede_cross

package toolchain

import _ "embed"

// crossIndex 为跨目标工具链提供入口与关键文件索引，工具归档本身可以单独分发。
//
//go:embed bundles/cross-cpx-toolchain.json
var crossIndex string

// crossTree 固定交叉编译工具链解包后的成员清单，独立于宿主默认工具链。
//
//go:embed bundles/cross-cpx-toolchain-tree.json.zst
var crossTree string

// init 只在启用 kaede_cross 的构建中将嵌入索引与链接时注入的三个摘要配对。
func init() {
	crossRelease = distribution{index: crossIndex, tree: crossTree, digest: crossBundleSHA256,
		indexDigest: crossIndexSHA256, treeDigest: crossTreeSHA256}
}
