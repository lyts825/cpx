package build

import (
	"os"
	"path/filepath"
	"strings"

	"kaede/internal/model"
)

// ActiveArtifactPaths 查询上次发布的构建视图，分别返回主产物与导入库路径。
// 参数无效、视图不可读或文件缺失时对应路径为空，调用方可据此省略未构建的条目。
func ActiveArtifactPaths(root string, graph model.Graph, nodeID, name, kind, profile string) (output, importLibrary string) {
	if !model.SupportedTarget(graph.Target) || !model.ValidName(profile) || !model.ValidName(name) {
		return "", ""
	}
	mode := filepath.Join(root, ".kaede", "view", graph.Target, profile)
	generation, err := readCurrentView(mode)
	if err != nil || generation == "" {
		return "", ""
	}
	dir := filepath.Join(mode, generation)
	if strings.ContainsRune(generation, '-') {
		dir = filepath.Join(dir, "products")
	}
	view, err := os.OpenRoot(dir)
	if err != nil {
		return "", ""
	}
	defer view.Close()
	u := &unit{key: nodeID + "/" + name, name: name, kind: kind}
	main, implib := outputNames(graph.Target, u)
	rootUnit := &unit{key: graph.Root + "/" + graph.TargetName}
	// 根目标直接使用约定的输出名，依赖静态库则按单元分目录存放以隔离同名归档。
	if main != "" && kind == "staticlib" && u.key != rootUnit.key {
		main = filepath.Join("archive", storageStem(u), filepath.Base(main))
	}
	file := func(path string) string {
		if path == "" {
			return ""
		}
		path = filepath.Join(storageStem(rootUnit), path)
		info, err := view.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return ""
		}
		return filepath.Join(dir, path)
	}
	return file(main), file(implib)
}
