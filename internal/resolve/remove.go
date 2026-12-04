package resolve

import (
	"bytes"
	"fmt"
	"slices"
	"strings"

	"cpx/internal/model"
	"github.com/pelletier/go-toml/v2/unstable"
)

type manifestSpan struct {
	start, end int
	text       string
}

type inlineField struct {
	start  int
	remove bool
}

type dependencyExpression struct {
	start, comment int
	whole          bool
	fields         []inlineField
	comments       []string
}

func removeFromManifest(data []byte, name string) ([]byte, error) {
	if !model.ValidName(name) {
		return nil, fmt.Errorf("USAGE: invalid dependency name %q", name)
	}
	manifest, err := model.ParseManifest(data)
	if err != nil {
		return nil, err
	}
	var dependency string
	for declared := range manifest.Dependencies {
		if strings.EqualFold(declared, name) {
			dependency = declared
			break
		}
	}
	if dependency == "" {
		return nil, fmt.Errorf("MANIFEST_INVALID: dependency %q is not declared", name)
	}

	parser := unstable.Parser{KeepComments: true}
	parser.Reset(data)
	var table []string
	var pending *dependencyExpression
	var edits []manifestSpan
	for parser.NextExpression() {
		node := parser.Expression()
		start := manifestLineStart(data, expressionOffset(node))
		edits, err = appendRemoval(edits, data, pending, start)
		if err != nil {
			return nil, err
		}
		pending = nil
		switch node.Kind {
		case unstable.Table, unstable.ArrayTable:
			table = tomlKeys(node)
			if dependencyKey(table, dependency) {
				pending = removeExpression(node, start)
			}
		case unstable.KeyValue:
			key := tomlKeys(node)
			if dependencyKey(append(slices.Clone(table), key...), dependency) {
				pending = removeExpression(node, start)
			} else if len(table) == 0 && slices.Equal(key, []string{"dependencies"}) && node.Value().Kind == unstable.InlineTable {
				pending = removeInlineDependency(node, start, dependency)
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
		return nil, fmt.Errorf("MANIFEST_INVALID: could not locate dependency %q in TOML", dependency)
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

func tomlKeys(node *unstable.Node) []string {
	var names []string
	keys := node.Key()
	for keys.Next() {
		names = append(names, string(keys.Node().Data))
	}
	return names
}

func dependencyKey(keys []string, name string) bool {
	return len(keys) >= 2 && keys[0] == "dependencies" && keys[1] == name
}

func expressionOffset(node *unstable.Node) int {
	if node.Kind == unstable.Comment {
		return int(node.Raw.Offset)
	}
	keys := node.Key()
	keys.Next()
	return int(keys.Node().Raw.Offset)
}

func manifestLineStart(data []byte, offset int) int {
	return bytes.LastIndexByte(data[:offset], '\n') + 1
}

func removeExpression(node *unstable.Node, start int) *dependencyExpression {
	edit := &dependencyExpression{start: start, whole: true}
	edit.comments = expressionComments(node, nil)
	if trailing := node.Next(); trailing != nil && trailing.Kind == unstable.Comment {
		edit.comments = append(edit.comments, string(trailing.Data))
	}
	return edit
}

func removeInlineDependency(node *unstable.Node, start int, name string) *dependencyExpression {
	edit := &dependencyExpression{start: start, comment: -1}
	fields := node.Value().Children()
	found := false
	for fields.Next() {
		field := fields.Node()
		keys := field.Key()
		keys.Next()
		remove := string(keys.Node().Data) == name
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
