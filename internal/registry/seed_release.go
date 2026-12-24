//go:build kaede_registry

package registry

import _ "embed"

// embeddedRegistry 保存发行版附带的离线镜像，首次访问时按普通镜像流程检查和导入。
//
//go:embed bundles/kaede-registry.zip
var embeddedRegistry string
