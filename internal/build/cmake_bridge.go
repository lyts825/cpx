package build

import _ "embed"

// cmakeConfig 随 SDK 安装，由消费方在 CMake 配置阶段读取。
// cpx 在构建和导出期间均不执行 CMake。
//
//go:embed cmake/cpxConfig.cmake
var cmakeConfig []byte
