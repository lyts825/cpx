package resolve

import (
	"bytes"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"cpx/internal/model"
	"github.com/pelletier/go-toml/v2/unstable"
)

// An unqualified dependency can be made explicit only if all of its known
// workspace edges came from the requested registry. A private namesake in a
// different member must never be rebound just because its name matches.
func lockedOrigins(lock *lockFile) map[[2]string]string {
	result := map[[2]string]string{}
	for _, sol := range lock.Solutions {
		for _, e := range sol.Edges {
			parent := strings.TrimPrefix(e.From, "host:")
			if !strings.HasPrefix(parent, "workspace:") {
				continue
			}
			pkg := strings.TrimPrefix(parent, "workspace:")
			id := strings.TrimPrefix(e.To, "host:")
			source, _, ok := strings.Cut(id, "/")
			if !ok || !model.ValidName(source) {
				source = "-"
			}
			for _, owner := range []string{pkg, "*"} {
				k := [2]string{owner, e.Name}
				if old, ok := result[k]; ok && old != source {
					result[k] = "-"
				} else {
					result[k] = source
				}
			}
		}
	}
	return result
}

func (m *migrationRequest) edits(root string, data, originalLock []byte) (*manifestEdit, error) {
	lock, err := parseLock(originalLock)
	if err != nil {
		return nil, err
	}
	w, err := loadWorkspace(root, data, nil)
	if err != nil {
		return nil, err
	}
	if w.hash != lock.ManifestSHA256 || !hasSolutions(lock, w.jobs) {
		return nil, fmt.Errorf("LOCK_STALE: refresh cpx.lock with the original registry before migration")
	}
	for name := range w.manifest.Patches {
		if strings.HasPrefix(name, m.from+"/") {
			return nil, fmt.Errorf("SOURCE_CONFLICT: patches for %s must be reviewed against the destination recipe before migrating", name)
		}
	}
	origins := lockedOrigins(lock)
	var first *manifestEdit
	for _, dir := range sortedKeys(w.members) {
		name := relative(root, filepath.Join(dir, "cpx.toml"))
		path, err := checkedEditPath(root, name)
		if err != nil {
			return nil, err
		}
		before, err := readOptional(path)
		if err != nil {
			return nil, err
		}
		if dir == root && !equalContent(before, data) {
			return nil, errWorkspaceChanged
		}
		after, err := m.rewrite(before, origins)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if bytes.Equal(before, after) {
			continue
		}
		e := &manifestEdit{path: name, before: before, after: after}
		if first == nil {
			first = e
			first.others = map[string]*manifestEdit{}
		} else {
			first.others[name] = e
		}
	}
	if first == nil {
		return nil, fmt.Errorf("SOURCE_CONFLICT: no workspace dependency is bound to registry %q", m.from)
	}
	return first, nil
}

type migrationField struct {
	group, name string
}

// Rewrite just the registry string (or insert a missing one) in the TOML
// syntax tree. Preserve comments, dependencies, condition maps, and CRLF.
func (m *migrationRequest) rewrite(data []byte, origins map[[2]string]string) ([]byte, error) {
	doc, err := model.ParseManifest(data)
	if err != nil {
		return nil, fmt.Errorf("MANIFEST_INVALID: %w", err)
	}
	fields := map[migrationField]bool{}
	for group, deps := range map[string]map[string]model.Dependency{
		"dependencies": doc.Dependencies, "dev-dependencies": doc.DevDependencies,
		"build-dependencies": doc.BuildDependencies, "overrides": doc.Overrides,
		"workspace.dependencies": doc.Workspace.Dependencies,
	} {
		owner := doc.Package.Name
		if group == "workspace.dependencies" {
			owner = "*"
		}
		for name, dep := range deps {
			implicit := dep.Registry == "" && group != "overrides" && !dep.Workspace && dep.Prefix == "" && dep.URL == "" && dep.Path == "" && origins[[2]string{owner, name}] == m.from
			if dep.Registry == m.from || implicit {
				fields[migrationField{group, name}] = implicit
			}
		}
	}
	if len(fields) == 0 {
		return data, nil
	}
	var edits []manifestSpan
	var visit func(*unstable.Node, []string, bool)
	visit = func(node *unstable.Node, base []string, inline bool) {
		if node.Kind != unstable.KeyValue {
			return
		}
		keys := append(slices.Clone(base), tomlKeys(node)...)
		v := node.Value()
		if v.Kind == unstable.InlineTable {
			members := v.Children()
			for members.Next() {
				visit(members.Node(), keys, true)
			}
			return
		}
		if (len(keys) == 3 || len(keys) == 4) && keys[0] == "workspace" && keys[1] == "dependencies" {
			keys = append([]string{"workspace.dependencies"}, keys[2:]...)
		}
		if (len(keys) != 2 && len(keys) != 3) || v.Kind != unstable.String {
			return
		}
		k := migrationField{keys[0], keys[1]}
		implicit, ok := fields[k]
		if !ok {
			return
		}
		start, end := int(v.Raw.Offset), int(v.Raw.Offset+v.Raw.Length)
		value := strconv.Quote(m.to)
		switch {
		case !implicit && len(keys) == 3 && keys[2] == "registry" && string(v.Data) == m.from:
			edits = append(edits, manifestSpan{start, end, value})
		case implicit && len(keys) == 2:
			edits = append(edits, manifestSpan{start, end, "{ registry = " + value + ", version = " + string(data[start:end]) + " }"})
		case implicit && len(keys) == 3 && keys[2] == "version":
			start = expressionOffset(node)
			last := start
			iter := node.Key()
			for iter.Next() {
				last = int(iter.Node().Raw.Offset)
			}
			suffix := ", "
			if !inline {
				suffix = manifestNewline(data) + string(data[manifestLineStart(data, start):start])
			}
			edits = append(edits, manifestSpan{start, start, string(data[start:last]) + "registry = " + value + suffix})
		default:
			return
		}
		delete(fields, k)
	}
	var table []string
	var parser unstable.Parser
	parser.Reset(data)
	for parser.NextExpression() {
		node := parser.Expression()
		switch node.Kind {
		case unstable.Table, unstable.ArrayTable:
			table = tomlKeys(node)
		case unstable.KeyValue:
			visit(node, table, false)
		}
	}
	if err := parser.Error(); err != nil {
		return nil, err
	}
	if len(fields) != 0 {
		return nil, fmt.Errorf("MANIFEST_INVALID: could not locate every registry declaration in the original manifest")
	}
	var buf bytes.Buffer
	last := 0
	for _, edit := range edits {
		buf.Write(data[last:edit.start])
		buf.WriteString(edit.text)
		last = edit.end
	}
	buf.Write(data[last:])
	if _, err := model.ParseManifest(buf.Bytes()); err != nil {
		return nil, fmt.Errorf("MANIFEST_INVALID: migrated manifest: %w", err)
	}
	return buf.Bytes(), nil
}
