// Package sdk 验证可迁移的 cpx 安装前缀，
// 将其中的文件清单、组件接口与构建记录转换为可供构建使用的预编译包。
package sdk

import (
	"fmt"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"kaede/internal/model"
	"kaede/internal/platform"
	"github.com/Masterminds/semver/v3"
)

// 安装前缀内的三份记录分别声明文件归属、消费接口和构建来源，
// 导出端与验证端需要约定相同的相对路径。
const (
	OwnerPath        = ".cpx-install.json"
	InstallPath      = "share/cpx/install.json"
	BuildReceiptPath = "share/cpx/build-receipt.json"
)

// ownerRecord 对应安装根目录的归属记录，记录自身的内容摘要用于标识整代 SDK。
type ownerRecord struct {
	Format int         `json:"format"`
	Files  []ownerFile `json:"files"`
}

// ownerFile 区分安装前缀内的文件名、内容摘要和权限。文件与目录的冲突在读取时统一检查。
type ownerFile struct {
	Path   string      `json:"path"`
	SHA256 string      `json:"sha256"`
	Mode   fs.FileMode `json:"mode"`
}

// installRecord 保存组件共用的目标、工具链和配置，作为构建记录与组件 ABI 的对照依据。
type installRecord struct {
	Format         int                `json:"format"`
	Target         string             `json:"target"`
	Profile        string             `json:"profile"`
	Toolchain      string             `json:"toolchain"`
	CompilerTarget string             `json:"compiler_target,omitempty"`
	Components     []installComponent `json:"components"`
}

// installComponent 关联单个已安装组件的来源版本、编译设置、消费接口、运行时文件和模块。
type installComponent struct {
	BinaryABI             *model.BinaryABI       `json:"binary_abi,omitempty"`
	Export                *model.TargetExport    `json:"export,omitempty"`
	Package               string                 `json:"package"`
	Version               string                 `json:"version"`
	ABI                   string                 `json:"abi,omitempty"`
	Revision              int                    `json:"revision,omitempty"`
	Features              []string               `json:"features,omitempty"`
	Runtime               string                 `json:"cxx_runtime,omitempty"`
	RuntimeFiles          []string               `json:"runtime_files,omitempty"`
	Licenses              []string               `json:"licenses,omitempty"`
	DefaultExport         *bool                  `json:"default_export,omitempty"`
	ProfileSettingsSHA256 string                 `json:"profile_settings_sha256,omitempty"`
	Modules               []model.PrebuiltModule `json:"modules,omitempty"`
	Options               installOptions         `json:"compiler_options"`
	Interface             installInterface       `json:"interface"`
}

// installInterface 描述消费方可见的包含目录、宏、库文件和有序依赖边，
// 保留格式 1 的字段名称。
type installInterface struct {
	Name, Kind, Library, ImportLibrary    string
	IncludeDirs, Defines, SystemLibraries []string
	Public, Private                       []model.PrebuiltDependency
	CXX, CABI                             bool
	CXXStandard                           int
	// 旧版 Windows 和 Linux 导出器始终把 Frameworks 写成 null。严格读取时保留这个字段，
	// 拒绝非空内容，新 SDK 可省略它。
	LegacyPlaceholder *struct{} `json:"Frameworks,omitempty"`
}

// installOptions 接收安装清单中的编译选项。布尔指针用于区分显式设置与沿用缺省值。
type installOptions struct {
	CStandard        string   `json:"c_standard,omitempty"`
	CXXStandard      string   `json:"cxx_standard,omitempty"`
	DebugInfo        string   `json:"debug_info,omitempty"`
	Optimization     string   `json:"optimization,omitempty"`
	CPU              string   `json:"cpu,omitempty"`
	Exceptions       *bool    `json:"exceptions,omitempty"`
	RTTI             *bool    `json:"rtti,omitempty"`
	Warnings         string   `json:"warnings,omitempty"`
	WarningsAsErrors *bool    `json:"warnings_as_errors,omitempty"`
	Visibility       string   `json:"visibility,omitempty"`
	Assertions       *bool    `json:"assertions,omitempty"`
	Sanitize         []string `json:"sanitize,omitempty"`
	LTO              string   `json:"lto,omitempty"`
	Strip            string   `json:"strip,omitempty"`
	GCSections       *bool    `json:"gc_sections,omitempty"`
}

// buildReceipt 将安装清单的摘要与实际构建目标及动作关联，
// 读取时检查两份文档指向同一次安装。
type buildReceipt struct {
	Format         int                `json:"format"`
	InstallSHA256  string             `json:"install_sha256"`
	Target         string             `json:"target"`
	Profile        string             `json:"profile"`
	Toolchain      string             `json:"toolchain"`
	CompilerTarget string             `json:"compiler_target,omitempty"`
	Actions        []receiptAction    `json:"actions"`
	Generated      []generatedHeader  `json:"generated_headers,omitempty"`
	Prebuilt       []prebuiltEvidence `json:"prebuilt_components,omitempty"`
}

// prebuiltEvidence 记录复用的组件和原始 SDK 摘要，供核对组件来源。
type prebuiltEvidence struct {
	Component string `json:"component"`
	SHA256    string `json:"sha256"`
}

// receiptAction 保存可迁移的动作描述，包含工具身份、逻辑参数和输入输出关系。
type receiptAction struct {
	Component   string           `json:"component"`
	Kind        string           `json:"kind"`
	ToolID      string           `json:"tool_id"`
	Directory   string           `json:"directory"`
	Arguments   []string         `json:"arguments"`
	Environment []string         `json:"environment,omitempty"`
	Features    []string         `json:"features,omitempty"`
	Settings    []receiptSetting `json:"settings,omitempty"`
	Inputs      []receiptInput   `json:"inputs,omitempty"`
	SearchRoots []string         `json:"search_roots,omitempty"`
	Outputs     []string         `json:"outputs,omitempty"`
}

// receiptSetting 是动作携带的一项设置，独立存储名称和值以保持同名设置的顺序。
type receiptSetting struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// receiptInput 用输入类型与逻辑路径区分构建动作所需的文件。
type receiptInput struct {
	Kind string `json:"kind"`
	Path string `json:"path"`
}

// receiptProbe 记录配置头中宏的探测值及生成方式，便于追溯生成结果。
type receiptProbe struct {
	Macro string `json:"macro"`
	Value string `json:"value"`
	Style string `json:"style,omitempty"`
}

// generatedHeader 记录配置头或生成器输出的摘要，公开头还可按安装路径与文件清单交叉校验。
type generatedHeader struct {
	Component   string         `json:"component"`
	Path        string         `json:"path"`
	InstallPath string         `json:"install_path,omitempty"`
	SHA256      string         `json:"sha256"`
	Public      bool           `json:"public"`
	Probes      []receiptProbe `json:"probes,omitempty"`
	Template    string         `json:"template,omitempty"`
	TemplateSHA string         `json:"template_sha256,omitempty"`
}

// projectInstall 将通过文件校验的安装记录投影为预编译组件。
// 依次核对安装身份、单个接口、组件依赖图及构建记录。
func projectInstall(pkg *model.PrebuiltPackage, dirs map[string]bool, install installRecord, receipt *buildReceipt) error {
	if install.Format != 1 || len(install.Components) == 0 || !model.SupportedTarget(install.Target) ||
		!model.ValidName(install.Profile) || install.Toolchain == "" {
		return fmt.Errorf("invalid SDK installation identity")
	}
	if receipt != nil && (receipt.Format != 1 || receipt.InstallSHA256 != pkg.Files[InstallPath].SHA256 ||
		receipt.Target != install.Target || receipt.Profile != install.Profile || receipt.Toolchain != install.Toolchain ||
		receipt.CompilerTarget != install.CompilerTarget) {
		return fmt.Errorf("SDK build receipt does not authenticate the installation manifest and target")
	}
	pkg.Target, pkg.Profile, pkg.Toolchain, pkg.CompilerTarget = install.Target, install.Profile, install.Toolchain, install.CompilerTarget
	pkg.Components = make(map[string]model.PrebuiltComponent, len(install.Components))
	packageID := make(map[string]installComponent)
	names := make(map[string]bool)
	for _, item := range install.Components {
		iface := item.Interface
		id := item.Package + "/" + iface.Name
		folded := strings.ToLower(id)
		_, versionErr := semver.StrictNewVersion(item.Version)
		if !model.ValidName(item.Package) || !model.ValidName(iface.Name) || versionErr != nil ||
			item.Revision < 0 || names[folded] || item.ABI != "" && item.ABI != "c" && item.ABI != "c++" && item.ABI != "cxx" {
			return fmt.Errorf("invalid SDK component %q", id)
		}
		if item.ProfileSettingsSHA256 != "" && !digestValid(item.ProfileSettingsSHA256) {
			return fmt.Errorf("invalid SDK profile settings digest on %q", id)
		}
		names[folded] = true
		// 同一包可以导出多个组件，但包名拼写、版本、修订号和 ABI 必须一致。
		if prior, ok := packageID[strings.ToLower(item.Package)]; ok && (prior.Package != item.Package ||
			prior.Version != item.Version || prior.Revision != item.Revision || prior.ABI != item.ABI) {
			return fmt.Errorf("inconsistent SDK package identity %q", item.Package)
		}
		packageID[strings.ToLower(item.Package)] = item
		if err := validateInterface(pkg, dirs, item); err != nil {
			return fmt.Errorf("SDK component %s: %w", id, err)
		}
		if err := model.ValidateTargetExport(item.Export); err != nil {
			return fmt.Errorf("SDK component %q: %w", id, err)
		}
		if abi := item.BinaryABI; abi != nil {
			if install.Target == model.MSVCTarget && !slices.Contains([]string{"MT", "MD", "MDd"}, abi.CRT) || install.Target != model.MSVCTarget && abi.CRT != "" {
				return fmt.Errorf("invalid CRT on SDK component %q", id)
			}
			if iface.Kind == "header-only" || abi.Target != install.Target || abi.Toolchain != install.Toolchain ||
				abi.Runtime != item.Runtime || abi.CABI != iface.CABI || abi.Linkage+"lib" != iface.Kind {
				return fmt.Errorf("inconsistent binary ABI on SDK component %q", id)
			}
		}
		pkg.Components[id] = model.PrebuiltComponent{
			BinaryABI: item.BinaryABI,
			Export:    item.Export,
			Package:   item.Package, Name: iface.Name, Version: item.Version, ABI: item.ABI, Kind: iface.Kind,
			Revision: item.Revision, CXXStandard: iface.CXXStandard, CXX: iface.CXX, CABI: iface.CABI,
			Library: iface.Library, ImportLibrary: iface.ImportLibrary, Runtime: item.Runtime,
			Includes: iface.IncludeDirs, Defines: iface.Defines, SystemLibraries: iface.SystemLibraries,
			RuntimeFiles: item.RuntimeFiles, Licenses: item.Licenses, Features: item.Features, Public: iface.Public, Private: iface.Private,
			DefaultExport:         item.DefaultExport,
			Modules:               item.Modules,
			ProfileSettingsSHA256: item.ProfileSettingsSHA256,
			Options: model.PrebuiltOptions{CStandard: item.Options.CStandard, CXXStandard: item.Options.CXXStandard,
				CPU: item.Options.CPU, LTO: item.Options.LTO, Exceptions: item.Options.Exceptions, RTTI: item.Options.RTTI,
				Assertions: item.Options.Assertions, Sanitize: item.Options.Sanitize},
		}
	}
	// 先建完所有组件索引再检查依赖，允许声明向后引用。active 只表示当前路径，
	// complete 用于复用已验证结果。
	active, complete := make(map[string]bool), make(map[string]bool)
	var verifyComponent func(id string) error
	verifyComponent = func(id string) error {
		if active[id] {
			return fmt.Errorf("SDK component dependency cycle at %q", id)
		}
		if complete[id] {
			return nil
		}
		active[id] = true
		item := pkg.Components[id]
		for _, list := range [][]model.PrebuiltDependency{item.Public, item.Private} {
			for _, dep := range list {
				targetID := dep.Package + "/" + dep.Target
				target, ok := pkg.Components[targetID]
				if !ok || dep.WholeArchive && target.Kind != "staticlib" && target.Kind != "lib" {
					return fmt.Errorf("invalid SDK component dependency %q -> %s/%s", id, dep.Package, dep.Target)
				}
				if err := verifyComponent(targetID); err != nil {
					return err
				}
			}
		}
		delete(active, id)
		complete[id] = true
		return nil
	}
	for _, id := range slices.Sorted(maps.Keys(pkg.Components)) {
		if err := verifyComponent(id); err != nil {
			return err
		}
	}
	if receipt == nil {
		return nil
	}
	for _, action := range receipt.Actions {
		if _, ok := pkg.Components[action.Component]; !ok || action.Kind == "" || action.ToolID == "" {
			return fmt.Errorf("invalid SDK build action for %q", action.Component)
		}
	}
	for _, evidence := range receipt.Prebuilt {
		if _, ok := pkg.Components[evidence.Component]; !ok || !digestValid(evidence.SHA256) {
			return fmt.Errorf("invalid prebuilt SDK evidence for %q", evidence.Component)
		}
	}
	// 私有生成头无需安装，公开头则必须在文件清单中找到内容相同的文件。
	for _, header := range receipt.Generated {
		if _, ok := pkg.Components[header.Component]; !ok || !digestValid(header.SHA256) ||
			header.Public && pkg.Files[header.InstallPath].SHA256 != header.SHA256 {
			return fmt.Errorf("invalid generated header receipt for %q", header.Component)
		}
	}
	return nil
}

// macroName 限定预编译组件提供的宏名，只检查标识符部分，宏值由后续逻辑单独处理。
var macroName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// moduleName 按点分隔的标识符检查 C++ 模块名称，允许冒号引出的模块分区，
// 并保留合法的 Unicode 名称。
var moduleName = regexp.MustCompile(`^[\pL_][\pL\pM\p{Nd}_]*(\.[\pL_][\pL\pM\p{Nd}_]*)*(:[\pL_][\pL\pM\p{Nd}_]*(\.[\pL_][\pL\pM\p{Nd}_]*)*)?$`)

// validateInterface 核实组件类型与安装布局，
// 要求二进制、包含目录、许可和模块都能追溯到已验证的文件树。
func validateInterface(pkg *model.PrebuiltPackage, dirs map[string]bool, item installComponent) error {
	iface := item.Interface
	if iface.LegacyPlaceholder != nil {
		return fmt.Errorf("unexpected non-null reserved SDK interface field")
	}
	switch iface.Kind {
	case "header-only":
		if iface.Library != "" || iface.ImportLibrary != "" {
			return fmt.Errorf("header-only component names a binary")
		}
	case "staticlib", "lib", "sharedlib":
		if !strings.HasPrefix(iface.Library, "lib/") && !strings.HasPrefix(iface.Library, "bin/") {
			return fmt.Errorf("component binary must be beneath lib/ or bin/")
		}
	default:
		return fmt.Errorf("unsupported library kind %q", iface.Kind)
	}
	if iface.ImportLibrary != "" && (iface.Kind != "sharedlib" || model.OSForTarget(pkg.Target) != "windows" ||
		!strings.HasPrefix(iface.ImportLibrary, "lib/")) {
		return fmt.Errorf("unexpected import library")
	}
	for _, file := range []string{iface.Library, iface.ImportLibrary} {
		if file != "" && pkg.Files[file].SHA256 == "" {
			return fmt.Errorf("unowned binary %q", file)
		}
	}
	for _, dir := range iface.IncludeDirs {
		if !strings.HasPrefix(dir, "include/") || !dirs[dir] {
			return fmt.Errorf("unowned include directory %q", dir)
		}
	}
	for _, file := range item.RuntimeFiles {
		if !(strings.HasPrefix(file, "lib/") || strings.HasPrefix(file, "bin/")) || pkg.Files[file].SHA256 == "" {
			return fmt.Errorf("unowned runtime file %q", file)
		}
	}
	for _, file := range item.Licenses {
		if !strings.HasPrefix(file, "share/licenses/") || pkg.Files[file].SHA256 == "" {
			return fmt.Errorf("unowned license file %q", file)
		}
	}
	for _, define := range iface.Defines {
		name, value, _ := strings.Cut(define, "=")
		if !macroName.MatchString(name) || strings.ContainsAny(value, "\x00\r\n") {
			return fmt.Errorf("invalid SDK compile definition %q", define)
		}
	}
	for _, name := range iface.SystemLibraries {
		value, ok := platform.ParseSystemLibrary(name)
		if !ok || value != name {
			return fmt.Errorf("invalid SDK system interface name %q", name)
		}
	}
	// 同一组件不能重复声明模块，模块分区也不能单独标成公开入口。
	modules := make(map[string]bool)
	for _, module := range item.Modules {
		extension := strings.ToLower(path.Ext(module.Source))
		if iface.Kind == "header-only" || !moduleName.MatchString(module.Name) || modules[module.Name] ||
			module.Public && strings.Contains(module.Name, ":") ||
			extension != ".cppm" && extension != ".ixx" && extension != ".mpp" ||
			!digestValid(module.SHA256) || pkg.Files[module.Source].SHA256 != module.SHA256 {
			return fmt.Errorf("invalid SDK module %q at %q", module.Name, module.Source)
		}
		modules[module.Name] = true
	}
	return nil
}
