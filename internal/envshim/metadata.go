// Package envshim 实现环境目录中的独立工具入口，
// 负责读取环境和组件索引、检查状态并转交编译、链接或包查询命令。
package envshim

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"kaede/internal/model"
	"kaede/internal/platform"
)

// MetadataFile 是环境的根元数据文件，也是发布事务最后切换的标记。
const MetadataFile = "cpx-env.json"

// InstallFile 是安装清单的兼容路径，未使用代次索引的旧环境从这里读取。
const InstallFile = "share/cpx/install.json"

// Tool 保存工具链根内的程序路径与默认参数，参数中的工具链占位符在启动前展开。
type Tool struct {
	Path string   `json:"path"`
	Args []string `json:"args,omitempty"`
}

// Toolchain 提供独立工具入口所需的工具身份、定位信息和每种驱动的调用方式。
type Toolchain struct {
	Digest         string   `json:"digest"`
	Flavor         string   `json:"flavor"`
	CompilerTarget string   `json:"compiler_target"`
	CacheDir       string   `json:"cache_dir"`
	Root           string   `json:"root,omitempty"`
	CC             Tool     `json:"cc"`
	CXX            Tool     `json:"cxx"`
	AR             Tool     `json:"ar"`
	Linker         Tool     `json:"linker"`
	RuntimeDirs    []string `json:"runtime_dirs"`
}

// Metadata 描述当前环境的绑定目标、依赖选择、隔离和布局策略。
// 代次与摘要把该记录绑定到组件索引和归属清单，项目环境还记录检查过期状态所需的输入身份。
//
// FilesSHA256 校验文件归属清单，InstallSHA256 校验组件索引，LockSHA256 对应依赖锁。
// ProjectRoot 记录从环境目录到工程根的相对路径。恢复工程选项时，
// FeaturesSelected 用来区分未指定特性与显式给出空列表。
type Metadata struct {
	Generation        string            `json:"generation,omitempty"`
	FilesSHA256       string            `json:"files_sha256,omitempty"`
	Environment       string            `json:"environment,omitempty"`
	WorkspaceSHA256   string            `json:"workspace_sha256,omitempty"`
	EnvironmentSHA256 string            `json:"environment_sha256,omitempty"`
	Origins           map[string]string `json:"origins,omitempty"`
	FeaturesSelected  bool              `json:"features_selected,omitempty"`
	AutoPrompt        bool              `json:"auto_prompt,omitempty"`
	Format            int               `json:"format"`
	Kind              string            `json:"kind"`
	Version           string            `json:"cpx_version"`
	ProjectRoot       string            `json:"project_root,omitempty"`
	Member            string            `json:"member"`
	Target            string            `json:"target"`
	Profile           string            `json:"profile"`
	Prebuilt          string            `json:"prebuilt,omitempty"`
	Features          []string          `json:"features"`
	AllFeatures       bool              `json:"all_features"`
	NoDefaultFeatures bool              `json:"no_default_features"`
	Conditions        map[string]string `json:"conditions"`
	Dev               bool              `json:"dev"`
	IncludeSelf       bool              `json:"include_self"`
	Toolchain         Toolchain         `json:"toolchain"`
	LockSHA256        string            `json:"lock_sha256"`
	InstallSHA256     string            `json:"install_sha256"`
	CRT               string            `json:"crt,omitempty"`
	CXXRuntime        string            `json:"cxx_runtime"`
	Isolation         string            `json:"isolation"`
	Layout            string            `json:"layout"`
	Prompt            string            `json:"prompt"`
	DirectComponents  []string          `json:"direct_components"`
	RegistryDir       string            `json:"registry_dir,omitempty"`
}

// Edge 描述组件间的依赖关系，WholeArchive 表示该目标需要整库链接。
type Edge struct {
	Package, Target string
	WholeArchive    bool
}

// ID 将依赖边转换为与组件索引一致的包名和目标名组合。
func (e Edge) ID() string { return e.Package + "/" + e.Target }

// Interface 汇总一个组件提供的编译和链接接口，保留公开与私有依赖的区别及各自顺序。
type Interface struct {
	Name, Kind, Library, ImportLibrary    string
	IncludeDirs, Defines, SystemLibraries []string
	Public, Private                       []Edge
	CXXStandard                           int
	CXX                                   bool
	CABI                                  bool `json:",omitempty"`
}

// Component 将组件来源、构建身份和产物摘要与消费接口关联，
// 供工具入口解析实际头文件及库路径。
type Component struct {
	BuildID         string                 `json:"build_id,omitempty"`
	ArtifactDigest  string                 `json:"artifact_sha256,omitempty"`
	Receipt         string                 `json:"receipt,omitempty"`
	Origin          string                 `json:"source_id,omitempty"`
	Revision        int                    `json:"revision,omitempty"`
	Features        []string               `json:"features,omitempty"`
	ABI             string                 `json:"abi,omitempty"`
	BinaryABI       *model.BinaryABI       `json:"binary_abi,omitempty"`
	Runtime         string                 `json:"cxx_runtime,omitempty"`
	RuntimeFiles    []string               `json:"runtime_files,omitempty"`
	Licenses        []string               `json:"licenses,omitempty"`
	CompilerOptions json.RawMessage        `json:"compiler_options,omitempty"`
	DefaultExport   *bool                  `json:"default_export,omitempty"`
	ProfileSHA      string                 `json:"profile_settings_sha256,omitempty"`
	Modules         []model.PrebuiltModule `json:"modules,omitempty"`
	Export          *model.TargetExport    `json:"export,omitempty"`
	Package         string                 `json:"package"`
	Version         string                 `json:"version"`
	Interface       Interface              `json:"interface"`
}

// ID 返回组件在当前安装索引中的键，区分同一包的多个目标。
func (c Component) ID() string { return c.Package + "/" + c.Interface.Name }

// Installation 保存同一代次的全部组件和共同的构建身份，既可从 SDK 清单读取，
// 也可从环境索引读取。
type Installation struct {
	Generation     string      `json:"generation,omitempty"`
	Target         string      `json:"target,omitempty"`
	Profile        string      `json:"profile,omitempty"`
	Toolchain      string      `json:"toolchain,omitempty"`
	CompilerTarget string      `json:"compiler_target,omitempty"`
	Format         int         `json:"format"`
	Components     []Component `json:"components"`
}

// Digest 计算原始字节的 SHA-256，使用与环境元数据一致的小写十六进制格式。
func Digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

// isDigest 检查代次和组件摘要是否为完整的小写十六进制值。
func isDigest(value string) bool {
	_, err := hex.DecodeString(value)
	return len(value) == 64 && err == nil && value == strings.ToLower(value)
}

// IndexFile 为已校验的代次选择组件索引路径，旧环境没有代次字段时回退到安装清单。
func (m Metadata) IndexFile() string {
	if m.Generation == "" {
		return InstallFile
	}
	return path.Join("generations", m.Generation[:20], "components.json")
}

// relative 验证记录中的文件名为规范的本地相对路径，禁止卷名和上级目录越界。
func relative(name string) bool {
	return name != "." && filepath.IsLocal(filepath.FromSlash(name)) &&
		!strings.ContainsAny(name, "\\:\x00") && path.Clean(name) == name
}

// LoadMetadata 限量读取环境元数据，检查格式、环境类型、工具路径和各组摘要。
// 缺少环境与内容损坏分别报告。
func LoadMetadata(root string) (Metadata, error) {
	var m Metadata
	data, err := readLimit(filepath.Join(root, MetadataFile), 1<<20)
	if os.IsNotExist(err) {
		return m, fmt.Errorf("ENV_NOT_FOUND: %s", root)
	}
	if err != nil {
		return m, fmt.Errorf("ENV_CORRUPT: %w", err)
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, fmt.Errorf("ENV_CORRUPT: %w", err)
	}
	_, digestErr := hex.DecodeString(m.Toolchain.Digest)
	if m.Format != 1 || !slices.Contains([]string{"project", "standalone", "ephemeral"}, m.Kind) ||
		(m.Generation != "" || m.FilesSHA256 != "") && (!isDigest(m.Generation) || !isDigest(m.FilesSHA256)) ||
		m.WorkspaceSHA256 != "" && (m.Kind != "project" || !isDigest(m.WorkspaceSHA256)) ||
		m.Environment != "" && (m.Kind != "project" || !model.ValidEnvironmentName(m.Environment) || len(m.EnvironmentSHA256) != 64) ||
		!slices.Contains([]string{"strict", "inherit"}, m.Isolation) ||
		!slices.Contains([]string{"flat", "isolated"}, m.Layout) ||
		!slices.Contains([]string{"", "auto", "never", "only"}, m.Prebuilt) ||
		m.Target == "" || m.Profile == "" || digestErr != nil || len(m.Toolchain.Digest) != 64 ||
		m.Toolchain.Root != "" && !filepath.IsAbs(m.Toolchain.Root) ||
		m.ProjectRoot != "" && filepath.IsAbs(m.ProjectRoot) {
		return m, fmt.Errorf("ENV_CORRUPT: 环境元数据无效")
	}
	for _, tool := range []Tool{m.Toolchain.CC, m.Toolchain.CXX, m.Toolchain.AR, m.Toolchain.Linker} {
		if !relative(tool.Path) {
			return m, fmt.Errorf("ENV_CORRUPT: 工具路径 %q 无效", tool.Path)
		}
	}
	return m, nil
}

// LoadInstallation 验证组件索引的字节摘要和代次，
// 再核对组件唯一性、目录范围、依赖边及直接组件。
func LoadInstallation(root string, m Metadata) (Installation, error) {
	var install Installation
	if m.Generation != "" && !isDigest(m.Generation) {
		return install, fmt.Errorf("ENV_CORRUPT: invalid generation")
	}
	data, err := readLimit(filepath.Join(root, filepath.FromSlash(m.IndexFile())), 32<<20)
	if err != nil {
		return install, fmt.Errorf("ENV_CORRUPT: %w", err)
	}
	if Digest(data) != m.InstallSHA256 {
		return install, fmt.Errorf("ENV_CORRUPT: 安装清单摘要与环境记录不符")
	}
	if err := json.Unmarshal(data, &install); err != nil || install.Format != 1 || install.Generation != m.Generation {
		return install, fmt.Errorf("ENV_CORRUPT: 安装清单格式无效 (%v)", err)
	}
	components := Index(install)
	if len(components) != len(install.Components) {
		return install, fmt.Errorf("ENV_CORRUPT: 安装清单含重复组件")
	}
	for _, c := range install.Components {
		i := c.Interface
		prefix := ""
		// 新布局中每个组件只引用本次构建记录所在目录内的头文件和库，不能串用其他组件或代次的路径。
		if m.Generation != "" {
			if !isDigest(c.BuildID) || !isDigest(c.ArtifactDigest) || !relative(c.Receipt) || !strings.HasPrefix(c.Receipt, path.Dir(m.IndexFile())+"/pkgs/") ||
				!strings.HasSuffix(c.Receipt, "/"+c.BuildID[:20]+"/receipt.json") {
				return install, fmt.Errorf("ENV_CORRUPT: 组件收据无效 %s", c.ID())
			}
			prefix = path.Dir(c.Receipt) + "/"
		}
		for _, dir := range i.IncludeDirs {
			if !relative(dir) || prefix == "" && !strings.HasPrefix(dir, "pkgs/") || prefix != "" && !strings.HasPrefix(dir, prefix+"include/") {
				return install, fmt.Errorf("ENV_CORRUPT: 头文件目录 %q 无效", dir)
			}
		}
		for _, file := range []string{i.Library, i.ImportLibrary} {
			if file != "" && (!relative(file) || !(strings.HasPrefix(file, prefix+"lib/") || strings.HasPrefix(file, prefix+"bin/"))) {
				return install, fmt.Errorf("ENV_CORRUPT: 库路径 %q 无效", file)
			}
		}
		for _, e := range slices.Concat(i.Public, i.Private) {
			if _, ok := components[e.ID()]; !ok {
				return install, fmt.Errorf("ENV_CORRUPT: 缺少组件 %q", e.ID())
			}
		}
	}
	for _, id := range m.DirectComponents {
		if _, ok := components[id]; !ok {
			return install, fmt.Errorf("ENV_CORRUPT: 缺少直接组件 %q", id)
		}
	}
	return install, nil
}

// readLimit 要求普通文件且读取量不超过上限，避免检查文件大小之后内容增长导致超量读取。
func readLimit(file string, limit int64) ([]byte, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("文件无效或过大 %s", file)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("文件过大 %s", file)
	}
	return data, err
}

// CacheDir 按环境变量、记录的缓存位置和平台默认目录的顺序定位缓存。
func (m Metadata) CacheDir() string {
	if dir := os.Getenv("KAEDE_CACHE_DIR"); dir != "" {
		return dir
	}
	if m.Toolchain.CacheDir != "" {
		return m.Toolchain.CacheDir
	}
	dir, err := platform.DefaultCacheDir()
	if err != nil {
		return "cpx"
	}
	return dir
}

// ToolRoot 显式工具目录优先，否则按工具链摘要定位缓存。MSVC 使用独立目录。
func (m Metadata) ToolRoot() string {
	if m.Toolchain.Root != "" {
		return m.Toolchain.Root
	}
	if m.Target == model.MSVCTarget {
		return filepath.Join(m.CacheDir(), "msvc-toolchains", m.Toolchain.Digest)
	}
	return filepath.Join(m.CacheDir(), "toolchains", m.Toolchain.Digest)
}

// Program 按宿主平台生成环境 bin 目录下的程序路径，在 Windows 上补齐可执行后缀。
func Program(root, name string) string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(root, "bin", name)
}

// Index 以组件标识建立查找表。加载时还会比较表长与原列表长度以发现重复项。
func Index(install Installation) map[string]Component {
	index := make(map[string]Component, len(install.Components))
	for _, c := range install.Components {
		index[c.ID()] = c
	}
	return index
}

// PublicClosure 从直接组件按声明顺序广度优先遍历公开依赖，每个组件只贡献一次编译接口。
func PublicClosure(index map[string]Component, roots []string) []Component {
	var result []Component
	seen := make(map[string]bool)
	queue := slices.Clone(roots)
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		c := index[id]
		result = append(result, c)
		for _, dep := range c.Interface.Public {
			queue = append(queue, dep.ID())
		}
	}
	return result
}
