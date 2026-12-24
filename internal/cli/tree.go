package cli

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"kaede/internal/model"
)

// treeOptions 控制依赖树的展开方向和深度。hasDepth 单独记录用户是否指定深度，
// 允许零表示只显示起点。
type treeOptions struct {
	maxDepth int
	hasDepth bool
	invert   bool
}

// printTree 使用默认的正向、无限深度选项输出全部目标图。
func printTree(out io.Writer, graphs []model.Graph) error {
	return printTreeWithOptions(out, graphs, "", treeOptions{})
}

// printTreeWithOptions 根据查询和方向选择正向依赖树、引入路径或反向依赖树。
// 普通树先在内存中生成完整报告，图校验成功后才写入输出流。
func printTreeWithOptions(out io.Writer, graphs []model.Graph, query string, opt treeOptions) error {
	if len(graphs) == 0 {
		return usageError("没有可展示的依赖图")
	}
	if opt.invert {
		return printInvertedTree(out, graphs, query, opt)
	}
	if query != "" {
		return printWhy(out, graphs, query, opt)
	}
	var report strings.Builder
	for i, graph := range orderedTrees(graphs) {
		if i != 0 {
			fmt.Fprintln(&report)
		}
		if err := writeTreeGraph(&report, graph, opt); err != nil {
			return err
		}
	}
	written, err := io.WriteString(out, report.String())
	if err == nil && written != report.Len() {
		return io.ErrShortWrite
	}
	return err
}

// orderedTrees 复制图列表后按根节点和解析范围稳定排序，
// 避免展示层改变调用方后续使用的顺序。
func orderedTrees(graphs []model.Graph) []model.Graph {
	ordered := slices.Clone(graphs)
	slices.SortStableFunc(ordered, func(a, b model.Graph) int {
		if order := strings.Compare(a.Root, b.Root); order != 0 {
			return order
		}
		return strings.Compare(whyScope(a), whyScope(b))
	})
	return ordered
}

// writeTreeGraph 为单个目标图输出解析范围和树形分支，用星号标明已展开过的共享依赖。
func writeTreeGraph(out *strings.Builder, graph model.Graph, opt treeOptions) error {
	fmt.Fprintln(out, whyScope(graph))
	return walkTreeWithDepth(graph, opt, func(id, branch string, node *model.Node, repeated bool, _ []model.Edge) {
		label := treeNodeLabel(id, node)
		if repeated {
			label += " (*)"
		}
		fmt.Fprintf(out, "%s%s\n", branch, label)
	})
}

// walkTree 以默认深度遍历根节点可达的依赖，向回调传递树形缩进以及可继续展开的边。
func walkTree(graph model.Graph, visit func(id, branch string, node *model.Node, repeated bool, edges []model.Edge)) error {
	return walkTreeWithDepth(graph, treeOptions{}, visit)
}

// walkTreeWithDepth 按节点身份排序后深度优先遍历。根深度为零，
// 达到上限时仍核对直接依赖是否存在，但不再向下展示。
func walkTreeWithDepth(graph model.Graph, opt treeOptions, visit func(id, branch string, node *model.Node, repeated bool, edges []model.Edge)) error {
	scope := whyScope(graph)
	if graph.Root == "" || graph.Nodes[graph.Root] == nil {
		return fmt.Errorf("GRAPH_INVALID: %s 缺少根包", scope)
	}
	// 未登记的节点首次展开。再次遇到某个节点时，true 表示仍在当前路径上，形成依赖环。
	// false 表示已经访问完毕，只需标记共享依赖，无需再次展开。
	visiting := make(map[string]bool)
	var writeNode func(id, branch, indent string, depth int) error
	writeNode = func(id, branch, indent string, depth int) error {
		node := graph.Nodes[id]
		if active, seen := visiting[id]; seen {
			if active {
				return fmt.Errorf("GRAPH_INVALID: %s 存在经过 %s 的依赖环", scope, id)
			}
			visit(id, branch, node, true, nil)
			return nil
		}
		visiting[id] = true
		edges := slices.SortedFunc(slices.Values(node.Deps), func(a, b model.Edge) int {
			return strings.Compare(a.ID, b.ID)
		})
		for _, edge := range edges {
			if edge.ID == "" || graph.Nodes[edge.ID] == nil {
				return fmt.Errorf("GRAPH_INVALID: %s 缺少 %s 引入的 %s", scope, id, edge.ID)
			}
		}
		if opt.hasDepth && depth >= opt.maxDepth {
			visit(id, branch, node, false, nil)
			visiting[id] = false
			return nil
		}
		visit(id, branch, node, false, edges)
		for i, edge := range edges {
			connector, continuation := "├── ", "│   "
			if i == len(edges)-1 {
				connector, continuation = "└── ", "    "
			}
			if err := writeNode(edge.ID, indent+connector, indent+continuation, depth+1); err != nil {
				return err
			}
		}
		visiting[id] = false
		return nil
	}
	return writeNode(graph.Root, "", "", 0)
}

// printInvertedTree 分别展示各目标图中依赖指定包的上游节点。
// 未提供查询时以所有叶节点为起点，未命中时报告检查过的范围。
func printInvertedTree(out io.Writer, graphs []model.Graph, query string, opt treeOptions) error {
	var report strings.Builder
	matchedAny := false
	var checked []string
	for _, graph := range orderedTrees(graphs) {
		scope := whyScope(graph)
		checked = append(checked, scope)
		roots, parents, err := invertedGraphRoots(graph, query)
		if err != nil {
			return err
		}
		if len(roots) == 0 {
			continue
		}
		if matchedAny {
			fmt.Fprintln(&report)
		}
		matchedAny = true
		fmt.Fprintln(&report, scope)
		for _, rootID := range roots {
			writeInvertedSubtree(&report, graph, parents, rootID, opt)
		}
	}
	if !matchedAny && query != "" {
		return usageError("解析图中未找到 %q，已检查 %s", query, strings.Join(checked, "、"))
	}
	written, err := io.WriteString(out, report.String())
	if err == nil && written != report.Len() {
		return io.ErrShortWrite
	}
	return err
}

// invertedGraphRoots 将原图的每条依赖边反向登记为去重的直接依赖方列表，
// 按查询名称或叶节点规则选取反查起点。
func invertedGraphRoots(graph model.Graph, query string) ([]string, map[string][]string, error) {
	scope := whyScope(graph)
	if graph.Root == "" || graph.Nodes[graph.Root] == nil {
		return nil, nil, fmt.Errorf("GRAPH_INVALID: %s 缺少根包", scope)
	}
	parents := make(map[string][]string)
	for _, id := range slices.Sorted(maps.Keys(graph.Nodes)) {
		node := graph.Nodes[id]
		for _, edge := range node.Deps {
			if edge.ID == "" || graph.Nodes[edge.ID] == nil {
				return nil, nil, fmt.Errorf("GRAPH_INVALID: %s 缺少 %s 引入的 %s", scope, id, edge.ID)
			}
			if !slices.Contains(parents[edge.ID], id) {
				parents[edge.ID] = append(parents[edge.ID], id)
			}
		}
	}
	for id := range parents {
		slices.Sort(parents[id])
	}
	var roots []string
	for _, id := range slices.Sorted(maps.Keys(graph.Nodes)) {
		node := graph.Nodes[id]
		if query != "" {
			if matchesWhyName(query, node) {
				roots = append(roots, id)
			}
			continue
		}
		if len(node.Deps) == 0 {
			roots = append(roots, id)
		}
	}
	return roots, parents, nil
}

// writeInvertedSubtree 沿反向边递归显示依赖方。每个起点独立跟踪已访问节点，
// 分别标记当前路径上的环和其他分支中的重复节点。
func writeInvertedSubtree(out *strings.Builder, graph model.Graph, parents map[string][]string, start string, opt treeOptions) {
	visiting := make(map[string]bool)
	var walk func(id, branch, indent string, depth int)
	walk = func(id, branch, indent string, depth int) {
		node := graph.Nodes[id]
		if active, seen := visiting[id]; seen {
			suffix := " (*)"
			if active {
				suffix = " (cycle)"
			}
			fmt.Fprintf(out, "%s%s%s\n", branch, treeNodeLabel(id, node), suffix)
			return
		}
		visiting[id] = true
		fmt.Fprintf(out, "%s%s\n", branch, treeNodeLabel(id, node))
		if !opt.hasDepth || depth < opt.maxDepth {
			dependents := parents[id]
			for i, parentID := range dependents {
				connector, continuation := "├── ", "│   "
				if i == len(dependents)-1 {
					connector, continuation = "└── ", "    "
				}
				walk(parentID, indent+connector, indent+continuation, depth+1)
			}
		}
		visiting[id] = false
	}
	walk(start, "", "", 0)
}

// treeNodeLabel 同时展示清单中的包名、版本和节点身份，信息不全时直接使用解析图中的身份。
func treeNodeLabel(id string, node *model.Node) string {
	if node.Manifest != nil {
		pkg := node.Manifest.Package
		if pkg.Name != "" && pkg.Version != "" {
			return fmt.Sprintf("%s@%s (%s)", pkg.Name, pkg.Version, id)
		}
	}
	return id
}
