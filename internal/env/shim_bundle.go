//go:build cpx_bundle

package env

import _ "embed"

//go:embed bundles/cpx-shim.zst
var shimBundle string
