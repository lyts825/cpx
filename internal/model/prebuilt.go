package model

import "io/fs"

// PrebuiltPackage 描述已校验的 SDK 前缀及选中的包。组件中所有资源路径都相对于 Root，
// Files 保存核验单个文件所需的信息，便于搬迁后重新检查。
type PrebuiltPackage struct {
	Root, SHA256                               string
	Target, Profile, Toolchain, CompilerTarget string
	Package                                    string
	Components                                 map[string]PrebuiltComponent
	Files                                      map[string]PrebuiltFile
	Artifact                                   *PrebuiltArtifact
	Immutable                                  bool
	LocalPrefix                                bool
}

// PrebuiltFile 保存文件内容摘要和权限，恢复 SDK 文件时两者都需要保留。
type PrebuiltFile struct {
	SHA256 string
	Mode   fs.FileMode
}

// PrebuiltComponent 描述已安装目标的编译与链接接口。公开和私有依赖分开保留，
// 以便消费方按实际链接关系传播包含目录、宏和库。
type PrebuiltComponent struct {
	BinaryABI                         *BinaryABI
	Export                            *TargetExport
	Package, Name, Version, ABI, Kind string
	Revision, CXXStandard             int
	CXX, CABI                         bool
	Library, ImportLibrary, Runtime   string
	Includes, Defines                 []string
	SystemLibraries                   []string
	RuntimeFiles, Licenses, Features  []string
	Public, Private                   []PrebuiltDependency
	Options                           PrebuiltOptions
	DefaultExport                     *bool
	ProfileSettingsSHA256             string
	Modules                           []PrebuiltModule
}

// PrebuiltModule 标识随组件提供的 C++ 模块接口源码。其原生目标文件已在库内，
// 消费方构建模块接口时需要避免重复链接同一份实现。
type PrebuiltModule struct {
	Name         string `json:"name"`
	Source       string `json:"source"`
	SHA256       string `json:"sha256"`
	Public       bool   `json:"public"`
	Preprocessed bool   `json:"preprocessed,omitempty"`
}

// PrebuiltDependency 将依赖定位到包内的具体目标，同时保留整库链接的要求。
type PrebuiltDependency struct {
	Package, Target string
	WholeArchive    bool
}

// PrebuiltOptions 保存参与安装接口兼容性判断的构建选项，指针字段区分未声明和显式关闭。
type PrebuiltOptions struct {
	CStandard, CXXStandard, CPU, LTO string
	Exceptions, RTTI, Assertions     *bool
	Sanitize                         []string
}
