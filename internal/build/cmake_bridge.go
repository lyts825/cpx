package build

import _ "embed"

// cmakeConfig 是 SDK 随附的 CMake 桥接文件，供使用方调用 find_package 时加载。
// 常规导出启用桥接时只将文件安装到 lib/cmake/cpx。
// export --from-cmake 还会调用外部 CMake，采集原工程的安装接口。
//
// 桥接脚本从自身位置推算安装前缀，根据 share/cpx/install.json 创建导入目标。
// 头文件路径和宏定义按字面值传递。非共享库的私有依赖通过 LINK_ONLY 传递链接需求，
// 避免将这些依赖的编译选项暴露给使用方。
//
//go:embed cmake/cpxConfig.cmake
var cmakeConfig []byte
