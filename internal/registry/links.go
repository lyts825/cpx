package registry

import (
	"fmt"
	"path"
	"sort"
	"strings"
)

const maxLinkHops = 128

func linkParts(target string) ([]string, error) {
	if len(target) > 1<<16 {
		return nil, fmt.Errorf("link target is too long")
	}
	parts := strings.Split(target, "/")
	for _, component := range parts {
		if component != "." && component != ".." && !safeComponent(component) {
			return nil, fmt.Errorf("unsafe relative link target %q", target)
		}
	}
	return parts, nil
}

// resolveLink follows components in filesystem order. Cleaning the target first
// would elide a link before .. has been interpreted in its resolved directory.
func (t tree) resolveLink(name string) (string, error) {
	link := t[name]
	parts, err := linkParts(link.Target)
	if err != nil {
		return "", err
	}
	var directory []string
	if parent := path.Dir(name); parent != "." && link.Kind == symlinkEntry {
		directory = strings.Split(parent, "/")
	}
	hops := 1
	for len(parts) > 0 {
		part := parts[0]
		parts = parts[1:]
		switch part {
		case ".":
			continue
		case "..":
			if len(directory) == 0 {
				return "", fmt.Errorf("link leaves the archive root")
			}
			directory = directory[:len(directory)-1]
			continue
		}
		current := strings.Join(append(directory, part), "/")
		entry, present := t[current]
		if !present {
			return "", fmt.Errorf("link references missing path %q", current)
		}
		switch entry.Kind {
		case directoryEntry:
			directory = append(directory, part)
		case fileEntry:
			if len(parts) > 0 {
				return "", fmt.Errorf("link traverses regular file %q", current)
			}
			return current, nil
		case symlinkEntry, hardlinkEntry:
			if hops >= maxLinkHops {
				return "", fmt.Errorf("cyclic or too deep link at %q", current)
			}
			hops++
			target, err := linkParts(entry.Target)
			if err != nil {
				return "", err
			}
			if entry.Kind == hardlinkEntry {
				directory = nil
			}
			parts = append(target, parts...)
		}
	}
	return strings.Join(directory, "/"), nil
}

func (t tree) children() map[string][]string {
	children := make(map[string][]string)
	for name := range t {
		parent := path.Dir(name)
		if parent == "." {
			parent = ""
		}
		children[parent] = append(children[parent], name)
	}
	for _, siblings := range children {
		sort.Strings(siblings)
	}
	return children
}

func (t tree) resolveLinks() (map[string]string, error) {
	resolved := make(map[string]string)
	for _, name := range t.names() {
		entry := t[name]
		if entry.Kind != symlinkEntry && entry.Kind != hardlinkEntry {
			continue
		}
		target, err := t.resolveLink(name)
		if err != nil {
			return nil, fmt.Errorf("invalid archive link %q -> %q: %w", name, entry.Target, err)
		}
		if entry.Kind == hardlinkEntry && t[target].Kind != fileEntry {
			return nil, fmt.Errorf("hard link %q must resolve to a regular file", name)
		}
		resolved[name] = target
	}
	if len(resolved) == 0 {
		return resolved, nil
	}
	children := t.children()
	active := make(map[string]bool)
	done := make(map[string]bool)
	var visit func(directory string) error
	visit = func(directory string) error {
		if active[directory] {
			return fmt.Errorf("directory link cycle at %q", directory)
		}
		if done[directory] {
			return nil
		}
		active[directory] = true
		for _, child := range children[directory] {
			switch t[child].Kind {
			case directoryEntry:
				if err := visit(child); err != nil {
					return err
				}
			case symlinkEntry:
				if target := resolved[child]; target == "" || t[target].Kind == directoryEntry {
					if err := visit(target); err != nil {
						return fmt.Errorf("invalid directory link %q: %w", child, err)
					}
				}
			}
		}
		delete(active, directory)
		done[directory] = true
		return nil
	}
	if err := visit(""); err != nil {
		return nil, err
	}
	return resolved, nil
}

// copyLayout models the ordinary-user Windows view. The logical digest still
// includes the original relative link targets.
func (t tree) copyLayout(resolved map[string]string) (tree, map[string]string, error) {
	if len(resolved) == 0 {
		return t, nil, nil
	}
	const maxAliasEntries = 250_000
	children := t.children()
	visible := make(tree, len(t))
	copies := make(map[string]string)
	var visit func(source, destination string) error
	visit = func(source, destination string) error {
		if target, link := resolved[source]; link {
			source = target
		}
		if len(visible) >= len(t)+maxAliasEntries {
			return fmt.Errorf("directory aliases expand beyond %d additional entries", maxAliasEntries)
		}
		entry := t[source]
		visible[destination] = entry
		switch {
		case entry.Kind == fileEntry && source != destination:
			copies[destination] = source
		case entry.Kind == directoryEntry:
			for _, child := range children[source] {
				if err := visit(child, path.Join(destination, path.Base(child))); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, child := range children[""] {
		if err := visit(child, child); err != nil {
			return nil, nil, err
		}
	}
	return visible, copies, nil
}
