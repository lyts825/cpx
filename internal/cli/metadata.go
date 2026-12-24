package cli

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/build"
	"kaede/internal/env"
	"kaede/internal/envshim"
	"kaede/internal/model"
	"kaede/internal/toolchain"
	"kaede/internal/wasirun"
)

// metadataResult 为外部工具提供带版本号的工作区和依赖图数据。
// 环境与运行时字段仅在对应的格式版本中填充。
type metadataResult struct {
	Environment   *metadataEnvironment `json:"environment,omitempty"`
	SchemaVersion int                  `json:"schema_version"`
	Workspace     metadataWorkspace    `json:"workspace"`
	Graphs        []metadataGraph      `json:"graphs"`
}

// metadataEnvironment 将当前环境选择与磁盘状态放在一起。
// 只有匹配且可用的已创建环境才附带安装索引和组件数据。
type metadataEnvironment struct {
	Selection    *environmentSelection `json:"selection"`
	Path         string                `json:"path"`
	StaleReasons []string              `json:"stale_reasons,omitempty"`
	State        string                `json:"state"`
	Lock         string                `json:"lock_sha256,omitempty"`
	Generation   string                `json:"generation,omitempty"`
	Toolchain    *metadataToolchain    `json:"toolchain,omitempty"`
	Index        string                `json:"index,omitempty"`
	IndexSHA256  string                `json:"index_sha256,omitempty"`
	Direct       []string              `json:"direct,omitempty"`
	Installation *envshim.Installation `json:"installation,omitempty"`
}

// metadataToolchain 以工具链类型、编译目标和内容摘要描述环境实际绑定的编译器。
type metadataToolchain struct {
	Flavor string `json:"flavor"`
	Target string `json:"compiler_target"`
	Digest string `json:"digest"`
}

// environmentMetadata 检查所选项目环境的归属、时效和配置。
// 不存在、已过期及与本次选择不同分别返回可区分的状态。
func environmentMetadata(root string, o options) (*metadataEnvironment, error) {
	if o.selection == nil {
		if err := o.selectEnvironment(root); err != nil {
			return nil, err
		}
		if o.selection == nil {
			return nil, usageError("metadata 需要指定工作区")
		}
	}
	dest := o.selectedEnv(root)
	item := &metadataEnvironment{Path: dest, State: "absent", Selection: o.selection}
	if _, err := os.Stat(filepath.Join(dest, envshim.MetadataFile)); errors.Is(err, os.ErrNotExist) {
		return item, nil
	} else if err != nil {
		return nil, err
	}
	release, err := envshim.ReadLease(dest)
	if err != nil {
		return nil, err
	}
	defer release()
	info, err := env.Inspect(dest, toolchain.BundleDigest())
	if err != nil {
		return nil, err
	}
	if info.Kind != "project" || filepath.Clean(filepath.Join(dest, info.ProjectRoot)) != root {
		return nil, fmt.Errorf("ENV_MISMATCH: %s does not belong to this workspace", dest)
	}
	item.Lock = info.LockSHA256
	item.Generation = info.Generation
	item.Toolchain = &metadataToolchain{Flavor: info.Toolchain.Flavor, Target: info.Toolchain.CompilerTarget, Digest: info.Toolchain.Digest}
	s := o.selection.Settings
	// 先判断已登记环境本身是否过期，再比较本次命令的选择，
	// 避免把临时切换配置误报为已安装环境损坏。
	switch {
	case info.Stale:
		item.State = "stale"
		item.StaleReasons = info.StaleReasons
		return item, nil
	case info.Target != s.Target || info.Profile != s.Profile || o.values["workspace-package"] != "" && info.Member != o.values["workspace-package"] ||
		!maps.Equal(info.Conditions, o.conditions) || !slices.Equal(info.Features, o.features) ||
		info.NoDefaultFeatures != (o.values["no-default-features"] != "") || info.AllFeatures != (o.values["all-features"] != ""):
		item.State = "different-selection"
		return item, nil
	}
	install, err := envshim.LoadInstallation(dest, info.Metadata)
	if err != nil {
		return nil, err
	}
	item.State = "materialized"
	item.Index, item.IndexSHA256 = info.IndexFile(), info.InstallSHA256
	item.Installation, item.Direct = &install, info.DirectComponents
	return item, nil
}

// metadataWorkspace 记录工程根、声明的成员路径和可选的命名环境列表。
type metadataWorkspace struct {
	Root         string   `json:"root"`
	Members      []string `json:"members"`
	Environments []string `json:"environments,omitempty"`
}

// metadataGraph 为依赖树的公共图字段补充生效配置和包级构建信息，
// 可通过节点 ID 关联两类数据。
type metadataGraph struct {
	treeGraphResult
	Profile  string            `json:"profile"`
	Packages []metadataPackage `json:"packages"`
}

// metadataPackage 区分包声明的可选特性与节点实际启用的特性，
// 并给出工作区归属、目标及预编译状态。
type metadataPackage struct {
	ID                 string            `json:"id"`
	PairedDependencies map[string]string `json:"paired_dependencies,omitempty"`
	Directory          string            `json:"directory,omitempty"`
	WorkspaceMember    bool              `json:"workspace_member"`
	DeclaredFeatures   []string          `json:"declared_features"`
	Targets            []metadataTarget  `json:"targets"`
	Prebuilt           metadataPrebuilt  `json:"prebuilt"`
}

// metadataTarget 描述应用平台条件与配置后的目标接口，
// 区分公开和私有编译选项、链接输入、运行文件及导出声明。
type metadataTarget struct {
	Name            string              `json:"name"`
	Kind            string              `json:"kind"`
	PublicIncludes  []string            `json:"public_includes"`
	PrivateIncludes []string            `json:"private_includes"`
	PublicDefines   []string            `json:"public_defines"`
	PrivateDefines  []string            `json:"private_defines"`
	CXXStandard     string              `json:"cxx_standard,omitempty"`
	Output          string              `json:"output,omitempty"`
	Library         string              `json:"library,omitempty"`
	ImportLibrary   string              `json:"import_library,omitempty"`
	RuntimeFiles    []string            `json:"runtime_files,omitempty"`
	Export          *model.TargetExport `json:"export,omitempty"`
	Runtime         *metadataRuntime    `json:"runtime,omitempty"`
}

// metadataRuntime 说明应用可以请求的运行能力。这里只展示声明，不授予实际访问权限，
// 也不包含用户授权的宿主路径或环境变量值。
type metadataRuntime struct {
	Runner      string                 `json:"runner"`
	ABI         string                 `json:"abi,omitempty"`
	Threads     bool                   `json:"threads,omitempty"`
	Permissions *model.WASIPermissions `json:"permissions,omitempty"`
	Descriptor  string                 `json:"descriptor,omitempty"`
}

// runtimeMetadata 仅为程序和测试目标提供运行方式。
// WASI 目标还列出 ABI、线程模式、权限声明和已经存在的描述文件。
func runtimeMetadata(triple string, t metadataTarget, permissions *model.WASIPermissions) *metadataRuntime {
	if t.Kind != "bin" && t.Kind != "test" {
		return nil
	}
	if !model.IsWASI(triple) {
		return &metadataRuntime{Runner: "native"}
	}
	if permissions == nil {
		permissions = &model.WASIPermissions{}
	}
	r := &metadataRuntime{Runner: "kaede-vm", ABI: wasirun.ABI, Permissions: permissions, Threads: triple == model.WASIThreadsTarget}
	if t.Output != "" {
		if st, err := os.Lstat(t.Output + ".json"); err == nil && st.Mode().IsRegular() {
			r.Descriptor = t.Output + ".json"
		}
	}
	return r
}

// metadataPrebuilt 区分源码构建、存在可选预编译产物和已选中具体变体。
// 仅选中时提供其根路径和摘要。
type metadataPrebuilt struct {
	Status string `json:"status"`
	Root   string `json:"root,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

// printMetadata 按目标图收集依赖与构建元数据。格式 2 在原有图结构上增加环境和运行时信息，
// 格式 1 保持原输出边界。
func printMetadata(out io.Writer, root, profileName string, graphs []model.Graph, o options) error {
	report := metadataResult{SchemaVersion: 1,
		Workspace: metadataWorkspace{Root: root, Members: []string{}},
		Graphs:    []metadataGraph{}}
	manifest, err := model.LoadManifest(root)
	if err != nil {
		return err
	}
	if o.values["format-version"] == "2" {
		report.SchemaVersion = 2
		report.Workspace.Environments = slices.Sorted(maps.Keys(manifest.Environments))
		report.Environment, err = environmentMetadata(root, o)
		if err != nil {
			return err
		}
	}
	report.Workspace.Members = append(report.Workspace.Members, manifest.Workspace.Members...)
	for _, graph := range orderedTrees(graphs) {
		profile, err := model.EffectiveWorkspaceProfile(profileName, manifest.Profiles, graph.Nodes[graph.Root].Manifest.Profiles)
		if err != nil {
			return err
		}
		result := metadataGraph{treeGraphResult: treeGraph(graph), Profile: profile.Name, Packages: []metadataPackage{}}
		profiles := map[string]model.Profile{graph.Root: profile}
		var profileErr error
		err = walkTreeWithDepth(graph, treeOptions{}, func(id, _ string, node *model.Node, repeated bool, edges []model.Edge) {
			if repeated || profileErr != nil {
				return
			}
			nodeProfile := profiles[id]
			entry := treeNode(id, node)
			for _, edge := range edges {
				entry.Dependencies = append(entry.Dependencies, treeEdge("", edge))
				if _, seen := profiles[edge.ID]; seen {
					continue
				}
				// 普通依赖沿用引入方的配置。原生生成器另起宿主构建，其依赖库也继承生成器的配置，
				// 与构建计划保持一致。
				profiles[edge.ID] = nodeProfile
				if edge.BuildOnly {
					profiles[edge.ID], profileErr = model.EffectiveWorkspaceProfile(profileName, manifest.Profiles, graph.Nodes[edge.ID].Manifest.Profiles)
					if profileErr != nil {
						return
					}
				}
			}
			result.Nodes = append(result.Nodes, entry)
			pkg := metadataPackage{ID: id, PairedDependencies: node.Manifest.PairedDependencies, Directory: node.Dir, WorkspaceMember: node.WorkspaceMember,
				DeclaredFeatures: append([]string{}, slices.Sorted(maps.Keys(node.Manifest.Features))...),
				Targets:          []metadataTarget{}, Prebuilt: metadataPrebuilt{Status: "source"}}
			if node.Prebuilt != nil {
				pkg.Prebuilt = metadataPrebuilt{Status: "selected", Root: node.Prebuilt.Root, SHA256: node.Prebuilt.SHA256}
			} else if node.Manifest.Build.Driver == "prebuilt" || len(node.Manifest.Artifacts) != 0 {
				pkg.Prebuilt.Status = "available"
			}
			nodeGraph := graph
			// 宿主工具按宿主平台筛选条件和目标。使用图的副本，避免影响后续目标平台节点的计算。
			if strings.HasPrefix(id, "host:") {
				nodeGraph.Target = graph.Host
			}
			for _, target := range node.Manifest.Targets {
				if model.MatchesFeatureConditions(target.When, nodeGraph.Host, nodeGraph.Target, nodeGraph.Conditions, node.Features) {
					item := metadataTargetFor(root, nodeGraph, node, entry.Name, target, nodeProfile)
					if report.SchemaVersion == 2 {
						item.Runtime = runtimeMetadata(nodeGraph.Target, item, target.WASI)
					}
					pkg.Targets = append(pkg.Targets, item)
				}
			}
			result.Packages = append(result.Packages, pkg)
		})
		if err != nil {
			return err
		}
		if profileErr != nil {
			return profileErr
		}
		report.Graphs = append(report.Graphs, result)
	}
	return writeJSON(out, report)
}

// metadataTargetFor 将目标声明、构建配置和匹配的平台行合并为实际编译接口，
// 再按预编译组件或当前构建视图补全产物位置。
func metadataTargetFor(root string, graph model.Graph, node *model.Node, name string, target model.Target, profile model.Profile) metadataTarget {
	t := metadataTarget{Name: target.Name, Kind: target.Kind, CXXStandard: target.CXXStandard, Export: target.Export,
		PublicIncludes: append([]string{}, target.PublicHeaders...), PrivateIncludes: append([]string{}, target.IncludeDirs...),
		PublicDefines: append([]string{}, target.PublicDefines...), PrivateDefines: append([]string{}, target.Defines...)}
	if t.Kind == "lib" {
		t.Kind = profile.Linkage + "lib"
	}
	conditions := model.TargetPlatformConditions(graph.Conditions, target, profile)
	for _, row := range target.Platform {
		if model.MatchesFeatureConditions(row.When, graph.Host, graph.Target, conditions, node.Features) {
			t.PrivateIncludes = append(t.PrivateIncludes, row.IncludeDirs...)
			t.PublicDefines = append(t.PublicDefines, row.PublicDefines...)
			t.PrivateDefines = append(t.PrivateDefines, row.Defines...)
		}
	}
	t.PrivateDefines = profile.PrivateDefines(t.PrivateDefines, t.PublicDefines)
	if node.Prebuilt != nil {
		// 选中的预编译组件提供实际安装的公开头文件、宏与库路径。声明里已有的导出设置仍优先保留。
		if component, ok := node.Prebuilt.Components[name+"/"+target.Name]; ok {
			file := func(name string) string {
				if name == "" {
					return ""
				}
				return filepath.Join(node.Prebuilt.Root, filepath.FromSlash(name))
			}
			t.Kind, t.Library, t.ImportLibrary = component.Kind, file(component.Library), file(component.ImportLibrary)
			t.PublicIncludes = t.PublicIncludes[:0]
			for _, dir := range component.Includes {
				t.PublicIncludes = append(t.PublicIncludes, file(dir))
			}
			t.PublicDefines = append(t.PublicDefines[:0], component.Defines...)
			for _, runtime := range component.RuntimeFiles {
				t.RuntimeFiles = append(t.RuntimeFiles, file(runtime))
			}
			if t.Export == nil {
				t.Export = component.Export
			}
		}
	}
	// 宿主工具和预编译组件不使用目标平台的普通构建视图，不能按该视图推断它们的输出路径。
	if node.Prebuilt == nil && !strings.HasPrefix(node.ID, "host:") {
		t.Output, t.ImportLibrary = build.ActiveArtifactPaths(root, graph, node.ID, t.Name, t.Kind, profile.Name)
		if model.LibraryTarget(t.Kind) {
			t.Library = t.Output
		}
	}
	return t
}
