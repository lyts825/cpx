package build

import _ "embed"

// The consumer's CMake reads the SDK interface at configure time. cpx only
// installs this file and never invokes CMake during a build or export.
//
//go:embed cmake/cpxConfig.cmake
var cmakeConfig []byte
