package cli

import (
	"io"
	"strings"

	"cpx/internal/model"
)

type treeResult struct {
	Command string            `json:"command"`
	Package string            `json:"package,omitempty"`
	Depth   *int              `json:"depth,omitempty"`
	Invert  bool              `json:"invert,omitempty"`
	Graphs  []treeGraphResult `json:"graphs"`
}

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

type invertedNodeResult struct {
	ID         string               `json:"id"`
	Name       string               `json:"name,omitempty"`
	Version    string               `json:"version,omitempty"`
	Repeated   bool                 `json:"repeated,omitempty"`
	Dependents []invertedNodeResult `json:"dependents,omitempty"`
}

type treeMatchResult struct {
	Node treeNodeResult   `json:"node"`
	Path []treeEdgeResult `json:"path"`
}

type treeNodeResult struct {
	ID           string           `json:"id"`
	Name         string           `json:"name,omitempty"`
	Version      string           `json:"version,omitempty"`
	Features     []string         `json:"features,omitempty"`
	Dependencies []treeEdgeResult `json:"dependencies,omitempty"`
	Patches      *treePatches     `json:"patches,omitempty"`
}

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

type treePatches struct {
	SHA256              []string `json:"sha256"`
	OverlaySHA256       string   `json:"overlay_sha256,omitempty"`
	OriginalTreeSHA256  string   `json:"original_tree_sha256"`
	EffectiveTreeSHA256 string   `json:"effective_tree_sha256"`
}

func printTreeJSON(out io.Writer, graphs []model.Graph, name string) error {
	return printTreeJSONWithOptions(out, graphs, name, treeOptions{})
}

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

func treeGraph(graph model.Graph) treeGraphResult {
	return treeGraphResult{Root: graph.Root, TargetName: graph.TargetName, Host: graph.Host, Target: graph.Target, Conditions: graph.Conditions}
}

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

func treeEdge(from string, edge model.Edge) treeEdgeResult {
	return treeEdgeResult{From: from, To: edge.ID, Name: edge.Name, Context: edge.Context, Request: edge.Request,
		Override: edge.Override, Public: edge.Public, Dev: edge.Dev, Features: edge.Features, Components: edge.Components}
}
