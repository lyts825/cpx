package cli

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"kaede/internal/model"
)

// whyStep 描述引入路径上的一步，保留来源节点和完整依赖边，以便追溯每一层声明的要求。
type whyStep struct {
	from string
	edge model.Edge
}

// whyMatch 保存一个匹配节点及其从根出发的引入路径。
// 同一节点经不同依赖边引入时可以有多次命中。
type whyMatch struct {
	node *model.Node
	path []whyStep
}

// whyResult 将命中结果保留在原目标图的范围内，防止把不同宿主、目标或条件下的依赖混在一起。
type whyResult struct {
	graph   model.Graph
	matches []whyMatch
}

// printWhy 按图逐条展示包的引入路径及最终启用的特性和补丁。命中根节点时直接标出根包。
func printWhy(out io.Writer, graphs []model.Graph, name string, opt treeOptions) error {
	results, err := explainWhy(graphs, name, opt)
	if err != nil {
		return err
	}
	var report strings.Builder
	for _, result := range results {
		fmt.Fprintln(&report, whyScope(result.graph))
		for i, match := range result.matches {
			if i > 0 {
				fmt.Fprintln(&report)
			}
			if len(match.path) == 0 {
				fmt.Fprintf(&report, "  根包 %s\n", result.graph.Root)
			}
			for _, step := range match.path {
				writeWhyStep(&report, step)
			}
			writeWhyDetails(&report, match.node)
		}
	}
	_, err = io.WriteString(out, report.String())
	return err
}

// explainWhy 广度优先搜索每张图，为每个引入方保留一条最短路径，再拼上匹配的入边。
// 深度限制作用于拼接后的完整路径。
func explainWhy(graphs []model.Graph, name string, opt treeOptions) ([]whyResult, error) {
	if name == "" {
		return nil, usageError("tree 需要包名")
	}
	var results []whyResult
	var checked []string
	for _, graph := range graphs {
		scope := whyScope(graph)
		checked = append(checked, scope)
		root := graph.Nodes[graph.Root]
		if root == nil {
			return nil, fmt.Errorf("GRAPH_INVALID: %s 缺少根包", scope)
		}
		rootMatch := matchesWhyName(name, root)
		var matching []whyStep
		// 入队去重与命中记录分开处理。包只需展开一次，但每一条指向该包的匹配边都要保留，
		// 才能解释不同依赖方的要求。
		queue := []string{graph.Root}
		parents := map[string]whyStep{graph.Root: {}}
		for i := 0; i < len(queue); i++ {
			id := queue[i]
			for _, edge := range graph.Nodes[id].Deps {
				node := graph.Nodes[edge.ID]
				if node == nil {
					return nil, fmt.Errorf("GRAPH_INVALID: %s 缺少 %s 引入的 %s", scope, id, edge.ID)
				}
				step := whyStep{from: id, edge: edge}
				if edge.Name == name || matchesWhyName(name, node) {
					matching = append(matching, step)
				}
				if _, seen := parents[edge.ID]; !seen {
					parents[edge.ID] = step
					queue = append(queue, edge.ID)
				}
			}
		}
		if !rootMatch && len(matching) == 0 {
			continue
		}
		result := whyResult{graph: graph}
		if rootMatch {
			result.matches = append(result.matches, whyMatch{node: root})
		}
		for _, arrival := range matching {
			chain := []whyStep{arrival}
			// 从引入方沿首次访问时记录的父边回溯到根，再反转为用户阅读时的依赖方向。
			for parent := arrival.from; parent != graph.Root; parent = parents[parent].from {
				chain = append(chain, parents[parent])
			}
			if opt.hasDepth && len(chain) > opt.maxDepth {
				continue
			}
			slices.Reverse(chain)
			result.matches = append(result.matches, whyMatch{node: graph.Nodes[arrival.edge.ID], path: chain})
		}
		if len(result.matches) != 0 {
			results = append(results, result)
		}
	}
	if len(results) == 0 {
		if opt.hasDepth {
			return nil, usageError("在深度 %d 内未找到 %q", opt.maxDepth, name)
		}
		if len(checked) == 0 {
			return nil, usageError("没有包含 %q 的解析图", name)
		}
		return nil, usageError("解析图中未找到 %q，已检查 %s", name, strings.Join(checked, "、"))
	}
	return results, nil
}

// whyScope 用根目标、宿主、编译目标和排序后的条件描述解析范围，供展示和图排序使用。
func whyScope(graph model.Graph) string {
	scope := fmt.Sprintf("%s/%s  host=%s target=%s", graph.Root, graph.TargetName, graph.Host, graph.Target)
	for _, key := range slices.Sorted(maps.Keys(graph.Conditions)) {
		scope += fmt.Sprintf(" %s=%q", key, graph.Conditions[key])
	}
	return scope
}

// matchesWhyName 允许按完整节点 ID、包名、配方名或去掉宿主前缀及版本的限定名查找节点。
func matchesWhyName(name string, node *model.Node) bool {
	if name == node.ID {
		return true
	}
	if node.Manifest != nil && (name == node.Manifest.Port.Name || name == node.Manifest.Package.Name) {
		return true
	}
	qualified, _, versioned := strings.Cut(strings.TrimPrefix(node.ID, "host:"), "@")
	return versioned && name == qualified
}

// writeWhyStep 展示一条边上的请求和覆盖信息，用于解释某个依赖方为何引入该包。
func writeWhyStep(out *strings.Builder, step whyStep) {
	edge := step.edge
	fmt.Fprintf(out, "  %s -> %s", step.from, edge.ID)
	if edge.Name != "" {
		fmt.Fprintf(out, "  依赖 %s", edge.Name)
	}
	if edge.Context != "" {
		fmt.Fprintf(out, "  上下文 %s", edge.Context)
	}
	if edge.Request != "" {
		fmt.Fprintf(out, "  版本要求 %s", edge.Request)
	}
	if len(edge.Features) != 0 {
		fmt.Fprintf(out, "  请求特性 %s", strings.Join(edge.Features, ", "))
	}
	if len(edge.Components) != 0 {
		fmt.Fprintf(out, "  请求组件 %s", strings.Join(edge.Components, ", "))
	}
	if edge.Override != "" {
		fmt.Fprintf(out, "  覆盖 %s", edge.Override)
	}
	fmt.Fprintln(out)
}

// writeWhyDetails 展示解析合并后的特性及源码变更，
// 按实际应用顺序输出补丁摘要和源码树身份变化。
func writeWhyDetails(out *strings.Builder, node *model.Node) {
	if len(node.Features) != 0 {
		fmt.Fprintf(out, "    已启用特性 %s\n", strings.Join(node.Features, ", "))
	}
	if p := node.SourcePatches; p != nil {
		if p.OverlaySHA256 != "" {
			fmt.Fprintf(out, "    配方 overlay SHA-256 %s\n", p.OverlaySHA256)
		}
		if len(p.SHA256) != 0 {
			fmt.Fprintf(out, "    已应用补丁 SHA-256（按应用顺序）%s\n", strings.Join(p.SHA256, " → "))
		}
		fmt.Fprintf(out, "    源码树 SHA-256 %s → %s\n", p.OriginalTreeSHA256, p.EffectiveTreeSHA256)
	}
}
