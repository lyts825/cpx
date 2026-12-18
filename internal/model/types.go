// Package model 定义工程清单、注册表配方和解析后的依赖图。
// 解析入口把多种 TOML 写法转为统一结构，求解和构建阶段只消费通过校验的字段。
package model

// Manifest 复用工程与配方共有的目标、依赖和特性声明。
// 具体允许哪些表由解析入口决定。部分字段只用于本地选择，序列化为 JSON 时会省略。
// 普通依赖面向目标平台，开发依赖用于开发场景，构建依赖提供在主机上运行的工具。
// PairedDependencies 以主机工具名为键，指向需要与它配套的目标库，供跨平台求解时检查。
type Manifest struct {
	Format             int                    `toml:"format"`
	Environments       map[string]Environment `toml:"environments,omitempty" json:"-"`
	Project            *Project               `toml:"project,omitempty" json:"-"`
	Package            Package                `toml:"package"`
	Port               Port                   `toml:"port"`
	Workspace          Workspace              `toml:"workspace"`
	Targets            []Target               `toml:"targets"`
	Dependencies       map[string]Dependency  `toml:"dependencies"`
	DevDependencies    map[string]Dependency  `toml:"dev-dependencies" json:",omitempty"`
	BuildDependencies  map[string]Dependency  `toml:"build-dependencies"`
	Overrides          map[string]Dependency  `toml:"overrides"`
	Patches            map[string][]Patch     `toml:"patches"`
	Features           map[string][]string    `toml:"features"`
	MutexFeatures      [][]string             `toml:"mutex-features"`
	Profiles           map[string]Profile     `toml:"profiles"`
	Source             Source                 `toml:"source"`
	Build              Build                  `toml:"build"`
	Artifacts          []PrebuiltArtifact     `toml:"artifacts,omitempty" json:",omitempty"`
	Supports           []map[string]string    `toml:"supports"`
	PairedDependencies map[string]string      `toml:"paired-dependencies"`
	Registries         map[string]Registry    `toml:"registries,omitempty" json:"-"`
	Mirrors            map[string]string      `toml:"mirrors,omitempty" json:"-"`
}

// 工程入口有三种选择。cpx 使用自身清单，cmake-native 在进程内读取受支持的 CMake 声明，
// cmake-external 使用外部配置流程。
const (
	BuildSystemCPX           = "cpx"
	BuildSystemCMakeNative   = "cmake-native"
	BuildSystemCMakeExternal = "cmake-external"
)

// Project 指定工程使用的构建系统。指针区分未设置和显式给出的空字符串。
type Project struct {
	BuildSystem *string `toml:"build-system,omitempty"`
}

// Package 保存本地包身份及发布信息。Include 和 Exclude 控制打包范围，
// 与各构建目标的源文件匹配规则分开处理。
type Package struct {
	Name        string   `toml:"name"`
	Version     string   `toml:"version"`
	Edition     string   `toml:"edition"`
	ABI         string   `toml:"abi"`
	License     string   `toml:"license,omitempty" json:",omitempty"`
	LicenseFile string   `toml:"license-file,omitempty" json:",omitempty"`
	Description string   `toml:"description,omitempty" json:",omitempty"`
	Repository  string   `toml:"repository,omitempty" json:",omitempty"`
	Include     []string `toml:"include,omitempty" json:",omitempty"`
	Exclude     []string `toml:"exclude,omitempty" json:",omitempty"`
}

// Port 描述注册表配方。Version 对应上游版本，Revision 允许同一版本保留多次配方修订。
type Port struct {
	Description string `toml:"description,omitempty" json:",omitempty"`
	License     string `toml:"license,omitempty" json:",omitempty"`
	LicenseFile string `toml:"license-file,omitempty" json:",omitempty"`
	Repository  string `toml:"repository,omitempty" json:",omitempty"`
	Name        string `toml:"name"`
	Version     string `toml:"version"`
	ABI         string `toml:"abi"`
	Revision    int    `toml:"revision"`
	Edition     string `toml:"edition"`
}

// Dependency 表示一条尚未求解的依赖请求。来源和版本用于筛选候选，
// When 和 Optional 控制是否启用，Public 控制依赖如何向下游传播。
// 特性参与包级求解，组件选择该依赖提供的具体库目标。
//
// Path 指向本地包目录，Prefix 指向已安装的 SDK。直接下载时用 URL 定位归档，
// 用 SHA256 核对原始字节。可选的 Port 指向工作区中的配方目录。
type Dependency struct {
	Registry     string            `toml:"registry"`
	Version      string            `toml:"version"`
	Path         string            `toml:"path,omitempty"`
	Prefix       string            `toml:"prefix,omitempty" json:",omitempty"`
	URL          string            `toml:"url,omitempty" json:"-"`
	SHA256       string            `toml:"sha256,omitempty" json:",omitempty"`
	Port         string            `toml:"port,omitempty" json:",omitempty"`
	Features     []string          `toml:"features"`
	Components   []string          `toml:"components,omitempty" json:",omitempty"`
	Public       bool              `toml:"public"`
	Optional     bool              `toml:"optional"`
	When         map[string]string `toml:"when"`
	WholeArchive bool              `toml:"whole-archive" json:"-"`
	Workspace    bool              `toml:"workspace,omitempty" json:",omitempty"`
}

// Workspace 汇总成员目录、共享依赖和求解矩阵。成员通过 workspace 显式继承共享声明。
type Workspace struct {
	Members        []string              `toml:"members"`
	ResolveTargets []ResolveTarget       `toml:"resolve-targets"`
	DefaultTarget  string                `toml:"default-target"`
	Dependencies   map[string]Dependency `toml:"dependencies" json:",omitempty"`
}

// ResolveTarget 定义一次求解的输入组合。Host 负责运行构建工具，Target 是最终产物的平台，
// 同一平台组合还可按根特性和自定义条件区分。
type ResolveTarget struct {
	Host         string            `toml:"host"`
	Target       string            `toml:"target"`
	RootFeatures []string          `toml:"root-features"`
	Conditions   map[string]string `toml:"conditions"`
}

// Target 描述包内一个构建目标。名称用于包内依赖和导出，Kind 决定产物类型。
// 可选布尔值用指针区分沿用配置与显式关闭。
// Dependencies 保留声明顺序。LocalDependencies 用键是否存在标识表形式的本地依赖，
// 对应的布尔值表示该依赖是否公开。
//
// When 决定整个目标是否可用，Platform 中匹配的分支再补充源码、宏和依赖。
// IncludeDirs 仅供自身编译，PublicHeaders 中的目录还会提供给使用方。
// Assets 随产物分发，Embedded 在编译期嵌入数据。
type Target struct {
	WASI                  *WASIPermissions  `toml:"wasi,omitempty" json:",omitempty"`
	Export                *TargetExport     `toml:"export,omitempty" json:",omitempty"`
	ConsumerTest          bool              `toml:"consumer-test,omitempty" json:",omitempty"`
	Name                  string            `toml:"name"`
	PCH                   string            `toml:"pch,omitempty" json:",omitempty"`
	Kind                  string            `toml:"kind"`
	DefaultExport         *bool             `toml:"default-export,omitempty" json:",omitempty"`
	When                  map[string]string `toml:"when"`
	Sources               []string          `toml:"sources"`
	Exclude               []string          `toml:"exclude"`
	CStandard             string            `toml:"c-standard"`
	CXXStandard           string            `toml:"cxx-standard"`
	Optimization          string            `toml:"optimization"`
	Warnings              string            `toml:"warnings"`
	WarningsAsErrors      *bool             `toml:"warnings-as-errors"`
	Exceptions            *bool             `toml:"exceptions"`
	RTTI                  *bool             `toml:"rtti"`
	Visibility            string            `toml:"visibility"`
	Subsystem             string            `toml:"subsystem"`
	DebugInfo             string            `toml:"debug-info"`
	PublicHeaders         []string          `toml:"public-headers"`
	PublicHeaderMap       map[string]string `toml:"public-header-map" json:",omitempty"`
	Synthesize            []Synthesis       `toml:"synthesize" json:",omitempty"`
	Generate              []Generator       `toml:"generate" json:",omitempty"`
	IncludeDirs           []string          `toml:"includes"`
	Defines               []string          `toml:"defines"`
	PublicDefines         []string          `toml:"public-defines"`
	SystemLibraries       []string          `toml:"system-libraries"`
	Dependencies          []string          `toml:"dependencies"`
	LocalDependencies     map[string]bool   `toml:"-"`
	LocalWholeArchive     map[string]bool   `toml:"-"`
	Assets                []Asset           `toml:"assets"`
	Embedded              *EmbeddedAssets   `toml:"-" json:",omitempty"`
	Platform              []Platform        `toml:"platform"`
	CABI                  *CABIContract     `toml:"c-abi"`
	Configure             []Configure       `toml:"configure" json:",omitempty"`
	PrebuiltLibrary       string            `toml:"prebuilt-library,omitempty" json:",omitempty"`
	PrebuiltImportLibrary string            `toml:"prebuilt-import-library,omitempty" json:",omitempty"`
	PrebuiltRuntimeFiles  []string          `toml:"prebuilt-runtime-files,omitempty" json:",omitempty"`
}

// Platform 保存命中 When 后要应用的目标增量，便于共用主体配置并按平台补充源码与链接项。
type Platform struct {
	When              map[string]string `toml:"when"`
	Assets            []Asset           `toml:"assets"`
	Sources           []string          `toml:"sources"`
	Exclude           []string          `toml:"exclude"`
	SystemLibraries   []string          `toml:"system-libraries"`
	IncludeDirs       []string          `toml:"includes"`
	Defines           []string          `toml:"defines"`
	PublicDefines     []string          `toml:"public-defines"`
	Dependencies      []string          `toml:"dependencies"`
	LocalDependencies map[string]bool   `toml:"-"`
	LocalWholeArchive map[string]bool   `toml:"-"`
}

// Asset 从包根目录按文件名或模式选择分发资源。To 为空时保留各文件相对包根的路径。
type Asset struct {
	From string `toml:"from"`
	To   string `toml:"to"`
}

// Synthesis 列出合成一个翻译单元所需的头文件和私有宏，宏的作用域限于该单元。
type Synthesis struct {
	Name     string   `toml:"name"`
	Language string   `toml:"language"`
	Defines  []string `toml:"defines"`
	Includes []string `toml:"includes"`
}

// Profile 汇总编译、链接和运行库选项。Name 取自配置表的键，
// 不作为独立字段读写，合并前保留尚未指定的开关。
// Linkage 决定通用 lib 目标生成静态库还是共享库。
// CXXRuntime 单独控制 C++ 运行库的链接方式，CRT 指定 MSVC 运行库选项。
type Profile struct {
	CStandard        string   `toml:"c-standard"`
	CXXStandard      string   `toml:"cxx-standard"`
	DebugInfo        string   `toml:"debug-info"`
	Optimization     string   `toml:"optimization"`
	Linkage          string   `toml:"linkage"`
	CXXRuntime       string   `toml:"cxx-runtime"`
	CRT              string   `toml:"crt,omitempty" json:",omitempty"`
	CPU              string   `toml:"cpu"`
	Exceptions       *bool    `toml:"exceptions"`
	RTTI             *bool    `toml:"rtti"`
	Warnings         string   `toml:"warnings"`
	WarningsAsErrors *bool    `toml:"warnings-as-errors"`
	Sanitize         []string `toml:"sanitize"`
	LTO              string   `toml:"lto"`
	Strip            string   `toml:"strip"`
	GCSections       *bool    `toml:"gc-sections"`
	Defines          []string `toml:"defines"`
	Assertions       *bool    `toml:"assertions"`
	Name             string   `toml:"-" json:"-"`
}

// Source 描述取回和还原源码所需的输入。SHA256 校验下载内容，TreeSHA256 校验展开后的树，
// 有补丁时再用 PatchedTreeSHA256 校验应用补丁后的结果。
type Source struct {
	Kind              string       `toml:"kind"`
	SHA256            string       `toml:"sha256"`
	TreeSHA256        string       `toml:"tree-sha256"`
	PatchedTreeSHA256 string       `toml:"patched-tree-sha256"`
	Patches           []string     `toml:"patches"`
	StripComponents   int          `toml:"strip-components"`
	URLs              []string     `toml:"urls"`
	IncludeFiles      []string     `toml:"include-files"`
	Files             []SourceFile `toml:"files"`
}

// SourceFile 为多文件来源中的单个文件固定相对路径和摘要，多个地址可提供同一份内容。
type SourceFile struct {
	Path   string   `toml:"path"`
	SHA256 string   `toml:"sha256"`
	URLs   []string `toml:"urls"`
}

// Build 指定配方采用的构建驱动，决定是否需要源码、预编译产物或两者。
type Build struct {
	Driver string `toml:"driver"`
}

// Graph 表示选定主机、目标和条件后得到的依赖图。Root 与边上的 ID 都指向 Nodes 的键，
// TargetName 是请求构建的目标名，Target 是平台标识。
type Graph struct {
	Root       string
	TargetName string
	Nodes      map[string]*Node
	Host       string
	Target     string
	Conditions map[string]string
}

// Node 保存求解选中的包及构建时可用的输入。
// 同名包可能分别用于主机和目标，沿边查找时应使用 ID。
// NativeSourcePinned 表示已有锁记录固定了原生配方的源码归档和源码树。
// 预编译组件无法使用时，自动回退到源码构建需要这项保证。
type Node struct {
	ID              string
	Dir             string
	Manifest        *Manifest
	Deps            []Edge
	Features        []string
	SourcePatches   *SourcePatches
	WorkspaceMember bool `json:"-"`
	// 指向已验证的 SDK 及为当前节点选中的包。
	Prebuilt           *PrebuiltPackage
	NativeSourcePinned bool

	// 只有在本次求解中已把注册表源码还原到 Dir 并校验后，才能记录此摘要。
	SourceTreeSHA256 string
	// 仅当依赖图存活期间已验证的源码始终不可变时，才可复用上述结果。
	SourceTreeImmutable bool
}

// Edge 保留从请求到实际选择的映射。Context 区分主机和目标，
// Request、Override 留给锁文件和诊断解释选择依据。
type Edge struct {
	ID         string
	Name       string
	Context    string
	Request    string
	Override   string
	Public     bool
	Dev        bool `json:",omitempty"`
	BuildOnly  bool `json:"-"`
	Features   []string
	Components []string `json:",omitempty"`
}
