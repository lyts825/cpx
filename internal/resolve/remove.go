package resolve

import (
	"bytes"
	"fmt"
	"slices"
	"strings"

	"kaede/internal/model"
	"github.com/pelletier/go-toml/v2/unstable"
)

// manifestSpan 表示按原文件字节偏移替换的左闭右开区间，text 为空时即删除。
type manifestSpan struct {
	start, end int
	text       string
}

// inlineField 记录内联表每个字段的起点和去留，以便成段删除时正确处理相邻逗号。
type inlineField struct {
	start  int
	remove bool
}

// dependencyExpression 暂存待删除的表达式及应保留的注释。
// 下一条表达式出现后才能确定当前内容的完整范围。
type dependencyExpression struct {
	start, comment int
	whole          bool
	fields         []inlineField
	comments       []string
}

// removeFromManifest 在内存中移除一个普通依赖，复用批量编辑时的名称检查。
func removeFromManifest(data []byte, name string) ([]byte, error) {
	return removeManifestDependencies(data, []string{name})
}

// removeManifestDependencies 从普通依赖表批量移除声明，不影响同一清单中的开发依赖。
func removeManifestDependencies(data []byte, names []string) ([]byte, error) {
	return removeManifestDependencyGroup(data, names, false)
}

// removeManifestDependencyGroup 先根据原始声明校验整批名称，拒绝未知或重复请求，
// 再一次性计算替换区间。
func removeManifestDependencyGroup(data []byte, names []string, dev bool) ([]byte, error) {
	for _, name := range names {
		if !model.ValidName(name) {
			return nil, fmt.Errorf("USAGE: invalid dependency name %q", name)
		}
	}
	manifest, err := model.ParseManifest(data)
	if err != nil {
		return nil, err
	}
	declared := DependencyNames(dependencyGroup(manifest, dev))
	dependencies := make(map[string]bool, len(names))
	for _, name := range names {
		dependency := declared[strings.ToLower(name)]
		if dependency == "" {
			return nil, fmt.Errorf("MANIFEST_INVALID: dependency %q is not declared", name)
		}
		if dependencies[dependency] {
			return nil, fmt.Errorf("USAGE: dependency %q is requested more than once", name)
		}
		dependencies[dependency] = true
	}
	return removeDependencyDeclarations(data, dependencyTable(dev), dependencies)
}

// removeDependencyDeclarations 解析表头、点分键和内联表，将删除范围映射回原始字节。
// 先收集所有编辑再顺序复制未改动的片段，后续偏移不会因前面的删除而失效。
func removeDependencyDeclarations(data []byte, field string, dependencies map[string]bool) ([]byte, error) {
	parser := unstable.Parser{KeepComments: true}
	parser.Reset(data)
	var table []string
	var pending *dependencyExpression
	var edits []manifestSpan
	var err error
	for parser.NextExpression() {
		node := parser.Expression()
		start := manifestLineStart(data, expressionOffset(node))
		// 下一条表达式的行首给出了上一条的结束边界，文件末尾还需单独处理最后一条。
		edits, err = appendRemoval(edits, data, pending, start)
		if err != nil {
			return nil, err
		}
		pending = nil
		switch node.Kind {
		case unstable.Table, unstable.ArrayTable:
			table = tomlKeys(node)
			if dependencyKey(table, field, dependencies) {
				pending = removeExpression(node, start)
			}
		case unstable.KeyValue:
			key := tomlKeys(node)
			if dependencyKey(append(slices.Clone(table), key...), field, dependencies) {
				pending = removeExpression(node, start)
			} else if len(table) == 0 && slices.Equal(key, []string{field}) && node.Value().Kind == unstable.InlineTable {
				pending = removeInlineDependencies(node, start, dependencies)
			}
		}
	}
	if err := parser.Error(); err != nil {
		return nil, err
	}
	edits, err = appendRemoval(edits, data, pending, len(data))
	if err != nil {
		return nil, err
	}
	if len(edits) == 0 {
		return nil, fmt.Errorf("MANIFEST_INVALID: could not locate requested dependencies in TOML: %s", strings.Join(sortedKeys(dependencies), ", "))
	}
	var out bytes.Buffer
	cursor := 0
	for _, edit := range edits {
		out.Write(data[cursor:edit.start])
		out.WriteString(edit.text)
		cursor = edit.end
	}
	out.Write(data[cursor:])
	return out.Bytes(), nil
}

// tomlKeys 按语法节点读取每一级键名，避免误拆引号内的点号。
func tomlKeys(node *unstable.Node) []string {
	var names []string
	keys := node.Key()
	for keys.Next() {
		names = append(names, string(keys.Node().Data))
	}
	return names
}

// dependencyKey 只匹配指定表下的目标依赖，包括它的嵌套字段。
func dependencyKey(keys []string, field string, names map[string]bool) bool {
	return len(keys) >= 2 && keys[0] == field && names[keys[1]]
}

// expressionOffset 从注释原始位置或表达式首键取得起始偏移，确保独立注释也可作为范围边界。
func expressionOffset(node *unstable.Node) int {
	if node.Kind == unstable.Comment {
		return int(node.Raw.Offset)
	}
	keys := node.Key()
	keys.Next()
	return int(keys.Node().Raw.Offset)
}

// manifestLineStart 从字节偏移向前找到最近一次换行，首行没有前置换行时返回 0。
func manifestLineStart(data []byte, offset int) int {
	return bytes.LastIndexByte(data[:offset], '\n') + 1
}

// removeExpression 标记整条声明待移除，同时收集内部和行尾注释，稍后单独写回。
func removeExpression(node *unstable.Node, start int) *dependencyExpression {
	edit := &dependencyExpression{start: start, whole: true}
	edit.comments = expressionComments(node, nil)
	if trailing := node.Next(); trailing != nil && trailing.Kind == unstable.Comment {
		edit.comments = append(edit.comments, string(trailing.Data))
	}
	return edit
}

// removeInlineDependencies 标记内联表中命中的字段并保存其注释，
// 记录原行尾注释的位置以便准确找到右花括号。
func removeInlineDependencies(node *unstable.Node, start int, names map[string]bool) *dependencyExpression {
	edit := &dependencyExpression{start: start, comment: -1}
	fields := node.Value().Children()
	found := false
	for fields.Next() {
		field := fields.Node()
		keys := field.Key()
		keys.Next()
		remove := names[string(keys.Node().Data)]
		edit.fields = append(edit.fields, inlineField{start: int(keys.Node().Raw.Offset), remove: remove})
		if remove {
			found = true
			edit.comments = expressionComments(field, edit.comments)
		}
	}
	if !found {
		return nil
	}
	if trailing := node.Next(); trailing != nil && trailing.Kind == unstable.Comment {
		edit.comment = int(trailing.Raw.Offset)
	}
	return edit
}

// expressionComments 按语法树中的出现次序递归收集注释，
// 即使删除的是多行值也能保留其中的说明。
func expressionComments(node *unstable.Node, comments []string) []string {
	if node.Kind == unstable.Comment {
		return append(comments, string(node.Data))
	}
	children := node.Children()
	for children.Next() {
		comments = expressionComments(children.Node(), comments)
	}
	return comments
}

// appendRemoval 将待删除的表达式转换为实际字节区间。先跳过表达式之后的空行，
// 整条删除时保留注释，内联删除时还要处理花括号和分隔符。
func appendRemoval(edits []manifestSpan, data []byte, expr *dependencyExpression, next int) ([]manifestSpan, error) {
	if expr == nil {
		return edits, nil
	}
	last := next
	for last > expr.start {
		end := last
		if data[end-1] == '\n' {
			end--
		}
		start := manifestLineStart(data, end)
		if len(bytes.TrimSpace(data[start:end])) != 0 {
			break
		}
		last = start
	}
	nl := manifestNewline(data)
	comments := ""
	if len(expr.comments) != 0 {
		comments = strings.Join(expr.comments, nl) + nl
	}
	if expr.whole {
		return append(edits, manifestSpan{start: expr.start, end: last, text: comments}), nil
	}
	codeEnd := last
	if expr.comment >= 0 {
		codeEnd = expr.comment
	}
	code := bytes.TrimRight(data[expr.start:codeEnd], " \t\r\n")
	if len(code) == 0 || code[len(code)-1] != '}' {
		return nil, fmt.Errorf("MANIFEST_INVALID: could not locate the closing dependency table")
	}
	closing := expr.start + len(code) - 1
	for i := 0; i < len(expr.fields); {
		if !expr.fields[i].remove {
			i++
			continue
		}
		// 把连续删除的字段合成一段。有后继时一并删除右侧分隔符，
		// 删除尾段时一并移除左侧逗号，避免留下不完整的内联表。
		start, end := expr.fields[i].start, closing
		j := i + 1
		for j < len(expr.fields) && expr.fields[j].remove {
			j++
		}
		if j < len(expr.fields) {
			end = expr.fields[j].start
		} else if i > 0 {
			previous := expr.fields[i-1].start
			comma := bytes.LastIndexByte(data[previous:start], ',')
			if comma < 0 {
				return nil, fmt.Errorf("MANIFEST_INVALID: could not locate the dependency separator")
			}
			start = previous + comma
		}
		edits = append(edits, manifestSpan{start: start, end: end})
		i = j
	}
	if comments != "" {
		if data[last-1] != '\n' {
			comments = nl + comments
		}
		edits = append(edits, manifestSpan{start: last, end: last, text: comments})
	}
	return edits, nil
}
