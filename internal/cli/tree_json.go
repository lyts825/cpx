package cli

import (
	"io"
	"strings"

	"kaede/internal/model"
)

// treeResult 封装 tree 查询条件和各目标图的 JSON 结果，
// Depth 指针用于保留显式指定的零深度。
type treeResult struct {
	Command string            `json:"command"`
	Package string            `json:"package,omitempty"`
	Depth   *int              `json:"depth,omitempty"`
	Invert  bool              `json:"invert,omitempty"`
	Graphs  []treeGraphResult `json:"graphs"`
}

// treeGraphResult 将目标图的解析范围与正向节点、反向树或命中路径组合，
// 按实际查询模式填充相应字段。
type treeGraphResult struct {
	Root       string               `json:"root"`
	TargetName string               `json:"target_name"`
	Host       string               `json:"host"`
	Target     string               `json:"target"`
	Conditions map[string]string    `json:"conditions,omitempty"`
	Nodes      []treeNodeResult     `json:"nodes,omitempty"`
	Inverted   []invertedNodeResult `json:"inverted,omitempty"`
	Matches    []treeMatchResult    `json:"matches,omitempty"`
}

// invertedNodeResult 用嵌套的依赖方列表表示一次反向遍历。重复节点仅保留身份和标记，
// 不再展开上游。
type invertedNodeResult struct {
	ID         string               `json:"id"`
	Name       string               `json:"name,omitempty"`
	Version    string               `json:"version,omitempty"`
	Repeated   bool                 `json:"repeated,omitempty"`
	Dependents []invertedNodeResult `json:"dependents,omitempty"`
}

// treeMatchResult 将命中的节点与引入它的边序列配对。根包本身命中时路径为空数组。
type treeMatchResult struct {
	Node treeNodeResult   `json:"node"`
	Path []treeEdgeResult `json:"path"`
}

// treeNodeResult 记录图中节点的有效特性和补丁来源，依赖关系使用目标 ID 引用，
// 避免复制整棵子树。
type treeNodeResult struct {
	ID           string           `json:"id"`
	Name         string           `json:"name,omitempty"`
	Version      string           `json:"version,omitempty"`
	Features     []string         `json:"features,omitempty"`
	Dependencies []treeEdgeResult `json:"dependencies,omitempty"`
	Patches      *treePatches     `json:"patches,omitempty"`
}

// treeEdgeResult 保留依赖声明的版本请求、覆盖、可见性和组件选择。
// 路径模式额外指明每条边从哪个节点出发。
type treeEdgeResult struct {
	From       string   `json:"from,omitempty"`
	To         string   `json:"to"`
	Name       string   `json:"name,omitempty"`
	Context    string   `json:"context,omitempty"`
	Request    string   `json:"request,omitempty"`
	Override   string   `json:"override,omitempty"`
	Public     bool     `json:"public,omitempty"`
	Dev        bool     `json:"dev,omitempty"`
	Features   []string `json:"features,omitempty"`
	Components []string `json:"components,omitempty"`
}

// treePatches 按应用顺序保存补丁摘要，并关联覆盖层及变更前后的源码树身份。
type treePatches struct {
	SHA256              []string `json:"sha256"`
	OverlaySHA256       string   `json:"overlay_sha256,omitempty"`
	OriginalTreeSHA256  string   `json:"original_tree_sha256"`
	EffectiveTreeSHA256 string   `json:"effective_tree_sha256"`
}

// printTreeJSON 以默认深度和正向模式输出全部依赖节点或指定名称的引入路径。
func printTreeJSON(out io.Writer, graphs []model.Graph, name string) error {
	return printTreeJSONWithOptions(out, graphs, name, treeOptions{})
}

// printTreeJSONWithOptions 根据查询模式构造一种 JSON 图表示。
// 与文本模式复用排序、路径查找和深度规则，完成整份报告后统一编码。
func printTreeJSONWithOptions(out io.Writer, graphs []model.Graph, name string, opt treeOptions) error {
	report := treeResult{Command: "tree", Package: name, Invert: opt.invert}
	if opt.hasDepth {
		d := opt.maxDepth
		report.Depth = &d
	}
	ordered := orderedTrees(graphs)
	if len(ordered) == 0 {
		return usageError("没有可展示的依赖图")
	}
	if opt.invert {
		var checked []string
		for _, graph := range ordered {
			checked = append(checked, whyScope(graph))
			roots, parents, err := invertedGraphRoots(graph, name)
			if err != nil {
				return err
			}
			if len(roots) == 0 {
				continue
			}
			entry := treeGraph(graph)
			for _, rootID := range roots {
				entry.Inverted = append(entry.Inverted, buildInvertedNodeResult(graph, parents, rootID, opt))
			}
			report.Graphs = append(report.Graphs, entry)
		}
		if len(report.Graphs) == 0 && name != "" {
			return usageError("解析图中未找到 %q，已检查 %s", name, strings.Join(checked, "、"))
		}
		return writeJSON(out, report)
	}
	if name == "" {
		for _, graph := range ordered {
			result := treeGraph(graph)
			if err := walkTreeWithDepth(graph, opt, func(id, _ string, node *model.Node, repeated bool, edges []model.Edge) {
				// 共享节点只写一条定义，其他节点通过边的目标 ID 引用它，保留多条依赖关系。
				if repeated {
					return
				}
				entry := treeNode(id, node)
				for _, edge := range edges {
					entry.Dependencies = append(entry.Dependencies, treeEdge("", edge))
				}
				result.Nodes = append(result.Nodes, entry)
			}); err != nil {
				return err
			}
			report.Graphs = append(report.Graphs, result)
		}
	} else {
		results, err := explainWhy(ordered, name, opt)
		if err != nil {
			return err
		}
		for _, result := range results {
			graph := treeGraph(result.graph)
			for _, match := range result.matches {
				id := result.graph.Root
				path := make([]treeEdgeResult, 0, len(match.path))
				for _, step := range match.path {
					path = append(path, treeEdge(step.from, step.edge))
					id = step.edge.ID
				}
				graph.Matches = append(graph.Matches, treeMatchResult{Node: treeNode(id, match.node), Path: path})
			}
			report.Graphs = append(report.Graphs, graph)
		}
	}
	return writeJSON(out, report)
}

// buildInvertedNodeResult 从一个反查起点构建嵌套的依赖方列表。
// 遇到已见节点或深度上限时停止继续递归。
func buildInvertedNodeResult(graph model.Graph, parents map[string][]string, start string, opt treeOptions) invertedNodeResult {
	visiting := make(map[string]bool)
	var walk func(id string, depth int) invertedNodeResult
	walk = func(id string, depth int) invertedNodeResult {
		node := graph.Nodes[id]
		item := invertedNodeResult{ID: id}
		if node.Manifest != nil {
			item.Name, item.Version = node.Manifest.Package.Name, node.Manifest.Package.Version
			if item.Name == "" {
				item.Name, item.Version = node.Manifest.Port.Name, node.Manifest.Port.Version
			}
		}
		if _, seen := visiting[id]; seen {
			item.Repeated = true
			return item
		}
		visiting[id] = true
		if !opt.hasDepth || depth < opt.maxDepth {
			for _, parentID := range parents[id] {
				item.Dependents = append(item.Dependents, walk(parentID, depth+1))
			}
		}
		visiting[id] = false
		return item
	}
	return walk(start, 0)
}

// treeGraph 提取根、目标、宿主及条件等公共字段，供 tree 与 metadata 共享同一套图标识。
func treeGraph(graph model.Graph) treeGraphResult {
	return treeGraphResult{Root: graph.Root, TargetName: graph.TargetName, Host: graph.Host, Target: graph.Target, Conditions: graph.Conditions}
}

// treeNode 优先使用包清单中的名称和版本，缺失时回退到配方信息，
// 并附上当前节点实际使用的特性与补丁。
func treeNode(id string, node *model.Node) treeNodeResult {
	entry := treeNodeResult{ID: id, Features: node.Features}
	if node.Manifest != nil {
		entry.Name, entry.Version = node.Manifest.Package.Name, node.Manifest.Package.Version
		if entry.Name == "" {
			entry.Name, entry.Version = node.Manifest.Port.Name, node.Manifest.Port.Version
		}
	}
	if p := node.SourcePatches; p != nil {
		entry.Patches = &treePatches{SHA256: p.SHA256, OverlaySHA256: p.OverlaySHA256, OriginalTreeSHA256: p.OriginalTreeSHA256, EffectiveTreeSHA256: p.EffectiveTreeSHA256}
	}
	return entry
}

// treeEdge 将解析边转换为对外数据结构。节点内嵌的依赖可省略来源，
// 独立的引入路径则保留来源。
func treeEdge(from string, edge model.Edge) treeEdgeResult {
	return treeEdgeResult{From: from, To: edge.ID, Name: edge.Name, Context: edge.Context, Request: edge.Request,
		Override: edge.Override, Public: edge.Public, Dev: edge.Dev, Features: edge.Features, Components: edge.Components}
}
