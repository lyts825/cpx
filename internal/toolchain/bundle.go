//go:build cpx_bundle

package toolchain

import _ "embed"

//go:embed bundles/toolchain.tar.zst
var embeddedBundle string

//go:embed bundles/cpx-toolchain.json
var embeddedIndex string

//go:embed bundles/cpx-toolchain-tree.json.zst
var embeddedTree string
