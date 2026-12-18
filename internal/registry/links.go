package registry

import (
	"fmt"
	"path"
	"sort"
	"strings"
)

// maxLinkHops 为单个路径设定链接展开次数上限，限制循环引用和异常深的链接链占用的解析时间。
const maxLinkHops = 128

// linkParts 按原顺序拆分受长度限制的相对目标。保留点和双点分量，
// 留给实际路径解析过程判断是否越界。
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

// resolveLink 按文件系统访问顺序逐段展开链接。若预先清理路径，
// 链接后的双点分量可能在错误的父目录中生效。
func (t tree) resolveLink(name string) (string, error) {
	link := t[name]
	parts, err := linkParts(link.Target)
	if err != nil {
		return "", err
	}
	var directory []string
	// 符号链接相对所在目录解析，TAR 硬链接目标以归档根为起点。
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
			// 嵌套解析遇到硬链接时也要回到根目录。先处理新目标，再继续原路径尚未处理的分量。
			if entry.Kind == hardlinkEntry {
				directory = nil
			}
			parts = append(target, parts...)
		}
	}
	return strings.Join(directory, "/"), nil
}

// children 建立从目录到直接子项的有序映射，以空字符串代表根，供环检测和复制布局遍历复用。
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

// resolveLinks 解析所有链接并确保硬链接最终指向文件。
// 单个目标能解析成功仍可能存在跨目录的递归引用，需再遍历整个目录关系。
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
	// active 表示当前递归路径，重复进入说明存在环。done 表示已经完整检查过的目录，
	// 多个别名可复用结果。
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

// copyLayout 模拟 Windows 普通用户可见的副本布局，返回目标条目以及需要复制的文件来源。
// 原始相对链接文本仍留在逻辑树中参与摘要计算。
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
		// 多个目录别名可能让有限的原始条目重复展开，单独限制由别名新增的条目数。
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
