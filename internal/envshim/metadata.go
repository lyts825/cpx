// Package envshim implements the standalone environment executables.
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

	"cpx/internal/model"
	"cpx/internal/platform"
)

const MetadataFile = "cpx-env.json"
const InstallFile = "share/cpx/install.json"

type Tool struct {
	Path string   `json:"path"`
	Args []string `json:"args,omitempty"`
}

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

type Edge struct {
	Package, Target string
	WholeArchive    bool
}

func (e Edge) ID() string { return e.Package + "/" + e.Target }

type Interface struct {
	Name, Kind, Library, ImportLibrary    string
	IncludeDirs, Defines, SystemLibraries []string
	Public, Private                       []Edge
	CXXStandard                           int
	CXX                                   bool
	CABI                                  bool `json:",omitempty"`
}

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

func (c Component) ID() string { return c.Package + "/" + c.Interface.Name }

type Installation struct {
	Generation     string      `json:"generation,omitempty"`
	Target         string      `json:"target,omitempty"`
	Profile        string      `json:"profile,omitempty"`
	Toolchain      string      `json:"toolchain,omitempty"`
	CompilerTarget string      `json:"compiler_target,omitempty"`
	Format         int         `json:"format"`
	Components     []Component `json:"components"`
}

func Digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func isDigest(value string) bool {
	_, err := hex.DecodeString(value)
	return len(value) == 64 && err == nil && value == strings.ToLower(value)
}

func (m Metadata) IndexFile() string {
	if m.Generation == "" {
		return InstallFile
	}
	return path.Join("generations", m.Generation[:20], "components.json")
}

func relative(name string) bool {
	return name != "." && filepath.IsLocal(filepath.FromSlash(name)) &&
		!strings.ContainsAny(name, "\\:\x00") && path.Clean(name) == name
}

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

func (m Metadata) CacheDir() string {
	if dir := os.Getenv("CPX_CACHE_DIR"); dir != "" {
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

func (m Metadata) ToolRoot() string {
	if m.Toolchain.Root != "" {
		return m.Toolchain.Root
	}
	if m.Target == model.MSVCTarget {
		return filepath.Join(m.CacheDir(), "msvc-toolchains", m.Toolchain.Digest)
	}
	return filepath.Join(m.CacheDir(), "toolchains", m.Toolchain.Digest)
}

func Program(root, name string) string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(root, "bin", name)
}

func Index(install Installation) map[string]Component {
	index := make(map[string]Component, len(install.Components))
	for _, c := range install.Components {
		index[c.ID()] = c
	}
	return index
}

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
