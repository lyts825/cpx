package cli

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"cpx/internal/model"
)

func printTree(out io.Writer, graphs []model.Graph) error {
	if len(graphs) == 0 {
		return usageError("没有可展示的依赖图")
	}
	ordered := slices.Clone(graphs)
	slices.SortStableFunc(ordered, func(a, b model.Graph) int {
		if order := strings.Compare(a.Root, b.Root); order != 0 {
			return order
		}
		return strings.Compare(whyScope(a), whyScope(b))
	})
	var report strings.Builder
	for i, graph := range ordered {
		if i != 0 {
			fmt.Fprintln(&report)
		}
		if err := writeTreeGraph(&report, graph); err != nil {
			return err
		}
	}
	written, err := io.WriteString(out, report.String())
	if err == nil && written != report.Len() {
		return io.ErrShortWrite
	}
	return err
}

func writeTreeGraph(out *strings.Builder, graph model.Graph) error {
	scope := whyScope(graph)
	if graph.Root == "" || graph.Nodes[graph.Root] == nil {
		return fmt.Errorf("GRAPH_INVALID: %s 缺少根包", scope)
	}
	fmt.Fprintln(out, scope)
	// Entries are true while on the current path and false once their children
	// have been printed. A cycle is an invalid graph, unlike a shared dependency.
	visiting := make(map[string]bool)
	var writeNode func(id, branch, indent string) error
	writeNode = func(id, branch, indent string) error {
		node := graph.Nodes[id]
		label := treeNodeLabel(id, node)
		if active, seen := visiting[id]; seen {
			if active {
				return fmt.Errorf("GRAPH_INVALID: %s 存在经过 %s 的依赖环", scope, id)
			}
			fmt.Fprintf(out, "%s%s (*)\n", branch, label)
			return nil
		}
		fmt.Fprintf(out, "%s%s\n", branch, label)
		visiting[id] = true
		edges := slices.SortedFunc(slices.Values(node.Deps), func(a, b model.Edge) int {
			return strings.Compare(a.ID, b.ID)
		})
		for i, edge := range edges {
			if edge.ID == "" || graph.Nodes[edge.ID] == nil {
				return fmt.Errorf("GRAPH_INVALID: %s 缺少 %s 引入的 %s", scope, id, edge.ID)
			}
			connector, continuation := "├── ", "│   "
			if i == len(edges)-1 {
				connector, continuation = "└── ", "    "
			}
			if err := writeNode(edge.ID, indent+connector, indent+continuation); err != nil {
				return err
			}
		}
		visiting[id] = false
		return nil
	}
	return writeNode(graph.Root, "", "")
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
