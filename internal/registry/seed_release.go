//go:build cpx_registry

package registry

import _ "embed"

//go:embed bundles/cpx-registry.zip
var embeddedRegistry string
