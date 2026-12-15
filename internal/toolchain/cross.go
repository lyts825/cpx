//go:build cpx_cross

package toolchain

import _ "embed"

//go:embed bundles/cross-cpx-toolchain.json
var crossIndex string

//go:embed bundles/cross-cpx-toolchain-tree.json.zst
var crossTree string

func init() {
	crossRelease = distribution{index: crossIndex, tree: crossTree, digest: crossBundleSHA256,
		indexDigest: crossIndexSHA256, treeDigest: crossTreeSHA256}
}
