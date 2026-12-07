package cli

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"cpx/internal/model"
)

type treeOptions struct {
	maxDepth int
	hasDepth bool
	invert   bool
}

func printTree(out io.Writer, graphs []model.Graph) error {
	return printTreeWithOptions(out, graphs, "", treeOptions{})
}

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

func walkTree(graph model.Graph, visit func(id, branch string, node *model.Node, repeated bool, edges []model.Edge)) error {
	return walkTreeWithDepth(graph, treeOptions{}, visit)
}

func walkTreeWithDepth(graph model.Graph, opt treeOptions, visit func(id, branch string, node *model.Node, repeated bool, edges []model.Edge)) error {
	scope := whyScope(graph)
	if graph.Root == "" || graph.Nodes[graph.Root] == nil {
		return fmt.Errorf("GRAPH_INVALID: %s 缺少根包", scope)
	}
	// Entries are true while on the current path and false once their children
	// have been printed. A cycle is an invalid graph, unlike a shared dependency.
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

func treeNodeLabel(id string, node *model.Node) string {
	if node.Manifest != nil {
		pkg := node.Manifest.Package
		if pkg.Name != "" && pkg.Version != "" {
			return fmt.Sprintf("%s@%s (%s)", pkg.Name, pkg.Version, id)
		}
	}
	return id
}
