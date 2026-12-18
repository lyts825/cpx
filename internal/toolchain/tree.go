package toolchain

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"
)

// 分别限制成员数量、单文件大小、索引大小、解压总量和路径长度。
// 下方类型名与发布清单中的字符串逐字对应。
const (
	maxMembers      = 200000
	maxMemberSize   = 1 << 30
	maxTreeSize     = 64 << 20
	maxExpandedSize = 4 << 30
	maxBundleSize   = 1 << 30
	maxPathLength   = 4096
	treeFile        = "file"
	treeDir         = "dir"
	treeSymlink     = "symlink"
	treeHardlink    = "hardlink"
)

// member 描述一个归档成员。常规文件携带长度和完整 SHA-256，链接保存原始目标文本，
// 目录没有文件负载。
type member struct {
	Path   string `json:"path"`
	Type   string `json:"type"`
	Mode   uint32 `json:"mode"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Link   string `json:"link"`
}

// treeIndex 保留归档顺序，
// 同时用 paths 做精确路径查询、用 links 统计每个常规文件额外的硬链接数。
// size 只累计实际文件内容。
type treeIndex struct {
	entries []member
	paths   map[string]int
	links   map[string]uint32
	size    int64
}

// readTree 先验证压缩索引的摘要，再限量解压并逐项解析。检查完字段、成员和链接关系后，
// 还要与独立的工具索引交叉核对。
func readTree(ctx context.Context, metadata *index) (*treeIndex, error) {
	if err := authenticate(ctx, metadata.release.tree, metadata.release.treeDigest, "tree index", maxTreeSize); err != nil {
		return nil, err
	}
	reader, err := openZstd(metadata.release.tree, maxTreeSize, 1)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	stream := &boundedStream{ctx: ctx, source: reader, limit: maxTreeSize}
	jsonReader := json.NewDecoder(stream)
	jsonReader.DisallowUnknownFields()
	if tok, err := jsonReader.Token(); err != nil || tok != json.Delim('{') {
		return nil, fmt.Errorf("expected a toolchain tree index object: %v", err)
	}
	tree := &treeIndex{paths: make(map[string]int), links: make(map[string]uint32)}
	foldNames := runtime.GOOS == "windows"
	folded := make(map[string]struct{})
	haveFormat, haveEntries := false, false
	for jsonReader.More() {
		key, err := jsonReader.Token()
		if err != nil {
			return nil, err
		}
		switch key {
		case "format":
			var format int
			if err := jsonReader.Decode(&format); err != nil || haveFormat || format != 1 {
				return nil, fmt.Errorf("invalid toolchain tree index format")
			}
			haveFormat = true
		case "entries":
			if haveEntries {
				return nil, fmt.Errorf("duplicate toolchain tree entries")
			}
			haveEntries = true
			if tok, err := jsonReader.Token(); err != nil || tok != json.Delim('[') {
				return nil, fmt.Errorf("expected an array of toolchain tree entries: %v", err)
			}
			for jsonReader.More() {
				if len(tree.entries) >= maxMembers {
					return nil, fmt.Errorf("too many toolchain tree entries")
				}
				var item member
				if err := jsonReader.Decode(&item); err != nil {
					return nil, err
				}
				// 文件系统可能忽略大小写，Windows 上额外检查大小写折叠后的重名，
				// 避免两个归档成员写入同一位置。
				if foldNames {
					name := strings.ToLower(item.Path)
					if _, exists := folded[name]; exists {
						return nil, fmt.Errorf("case-folded duplicate toolchain path %q", item.Path)
					}
					folded[name] = struct{}{}
				}
				if err := tree.add(item); err != nil {
					return nil, err
				}
			}
			if _, err := jsonReader.Token(); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unexpected toolchain tree field %q", key)
		}
	}
	if _, err := jsonReader.Token(); err != nil {
		return nil, err
	}
	if err := jsonReader.Decode(new(json.RawMessage)); err != io.EOF {
		return nil, fmt.Errorf("trailing data in toolchain tree index: %v", err)
	}
	if !haveFormat || !haveEntries || len(tree.entries) == 0 {
		return nil, fmt.Errorf("incomplete toolchain tree index")
	}
	// 符号链接可指向后续才出现的成员，等整棵逻辑目录树建立后再统一解析。
	for _, entry := range tree.entries {
		if entry.Type == treeSymlink {
			if _, err := tree.resolve(entry.Path); err != nil {
				return nil, err
			}
		}
	}
	if err := tree.checkIndex(metadata); err != nil {
		return nil, err
	}
	return tree, nil
}

// validPath 只接受规范的本地相对路径，保留顶层安装标记和索引名。
// Windows 还排除尾随点或空格可能造成的重名。
func validPath(name string) bool {
	if len(name) == 0 || len(name) > maxPathLength || name == "." || path.Clean(name) != name ||
		!validLinkText(name) || !filepath.IsLocal(filepath.FromSlash(name)) {
		return false
	}
	top, _, _ := strings.Cut(name, "/")
	if runtime.GOOS == "windows" {
		for component := range strings.SplitSeq(name, "/") {
			if component != strings.TrimRight(component, ". ") {
				return false
			}
		}
	}
	return !strings.EqualFold(top, readyName) && !strings.EqualFold(top, leaseName) &&
		!strings.EqualFold(top, indexName)
}

// validLinkText 核对链接文本的长度、编码及字符范围。相对链接可以包含父目录分量，
// 是否越界由 resolve 逐级判断。
func validLinkText(name string) bool {
	return name != "" && len(name) <= maxPathLength && utf8.ValidString(name) &&
		!path.IsAbs(name) && !strings.ContainsAny(name, "\\:<>|\"?*") &&
		strings.IndexFunc(name, unicode.IsControl) < 0
}

// find 在已登记的逻辑成员中按原路径精确查找，不访问宿主文件系统，也不展开链接。
func (tree *treeIndex) find(name string) (member, bool) {
	i, ok := tree.paths[name]
	if !ok {
		return member{}, false
	}
	return tree.entries[i], true
}

// add 逐项校验并登记目录树。父目录和硬链接的常规文件目标必须先出现，
// 只有常规文件可以声明内容大小和摘要。
func (tree *treeIndex) add(item member) error {
	if !validPath(item.Path) || item.Mode > 0o777 {
		return fmt.Errorf("invalid toolchain path or mode for %q", item.Path)
	}
	if _, exists := tree.paths[item.Path]; exists {
		return fmt.Errorf("duplicate toolchain path %q", item.Path)
	}
	if parent := path.Dir(item.Path); parent != "." {
		dir, exists := tree.find(parent)
		if !exists || dir.Type != treeDir {
			return fmt.Errorf("toolchain entry %q must follow its directory %q", item.Path, parent)
		}
	}
	if item.Type != treeFile && (item.Size != 0 || item.SHA256 != "") {
		return fmt.Errorf("unexpected file data for toolchain entry %q", item.Path)
	}
	switch item.Type {
	case treeFile:
		// 用剩余额度比较本次增量，检查通过后才累加解压大小。
		if item.Size < 0 || item.Size > maxMemberSize || item.Size > maxExpandedSize-tree.size ||
			!validDigest(item.SHA256) || item.Link != "" {
			return fmt.Errorf("invalid toolchain file entry %q", item.Path)
		}
		tree.size += item.Size
	case treeDir:
		if item.Link != "" {
			return fmt.Errorf("unexpected link for toolchain directory %q", item.Path)
		}
	case treeSymlink:
		if runtime.GOOS == "windows" || !validLinkText(item.Link) {
			return fmt.Errorf("invalid toolchain symlink %q to %q", item.Path, item.Link)
		}
	case treeHardlink:
		target, exists := tree.find(item.Link)
		if runtime.GOOS == "windows" || !exists || target.Type != treeFile || item.Mode != target.Mode {
			return fmt.Errorf("toolchain hard link %q must follow its regular target %q with the same mode", item.Path, item.Link)
		}
		tree.links[item.Link]++
	default:
		return fmt.Errorf("unsupported toolchain entry type %q", item.Type)
	}
	tree.paths[item.Path] = len(tree.entries)
	tree.entries = append(tree.entries, item)
	return nil
}

// resolve 在逻辑目录树中逐个分量展开路径。不能预先整体清理，
// 因为符号链接后的双点分量应相对展开后的目标解析。
func (tree *treeIndex) resolve(name string) (member, error) {
	current := make([]string, 0, 8)
	pending := strings.Split(name, "/")
	followed := 0
	selected := member{Path: ".", Type: treeDir}
	for len(pending) > 0 {
		if selected.Type != treeDir {
			break
		}
		next := pending[0]
		pending = pending[1:]
		switch next {
		case "", ".":
			continue
		case "..":
			if len(current) == 0 {
				return member{}, fmt.Errorf("toolchain link %q escapes the tree", name)
			}
			current = current[:len(current)-1]
			continue
		}
		fullPath := path.Join(strings.Join(current, "/"), next)
		found, exists := tree.find(fullPath)
		if !exists {
			return member{}, fmt.Errorf("missing toolchain link target %q for %q", fullPath, name)
		}
		if found.Type == treeSymlink {
			followed++
			if followed > 40 {
				return member{}, fmt.Errorf("too many symbolic links in toolchain path %q", name)
			}
			// 相对链接从所在目录开始解释。先处理链接目标，再继续原路径中尚未解析的后缀。
			pending = append(strings.Split(found.Link, "/"), pending...)
			continue
		}
		current = append(current, next)
		selected = found
	}
	if len(pending) != 0 {
		return member{}, fmt.Errorf("toolchain link %q traverses a nondirectory", name)
	}
	if selected.Type == treeDir {
		// 结尾的点或双点分量可能让当前目录与上次查到的条目不同，需要按最终路径重新取值。
		if len(current) == 0 {
			return member{Path: ".", Type: treeDir}, nil
		}
		selected, _ = tree.find(strings.Join(current, "/"))
	}
	if selected.Type == treeHardlink {
		selected, _ = tree.find(selected.Link)
	}
	return selected, nil
}

// checkIndex 核对关键文件的最终路径与大小、工具可执行性、许可证和运行库目录。
// 仅当文件只有一个分块时，整文件摘要才能与该分块直接比较。
func (tree *treeIndex) checkIndex(metadata *index) error {
	for name, expected := range metadata.CriticalFiles {
		file, err := tree.resolve(name)
		if err != nil || file.Type != treeFile || file.Path != expected.target(name) || file.Size != expected.Size ||
			len(expected.Chunks) == 1 && file.SHA256 != expected.Chunks[0] {
			return fmt.Errorf("toolchain tree does not match the critical file index for %q", name)
		}
	}
	for _, name := range []string{metadata.CC.Path, metadata.CXX.Path, metadata.AR.Path} {
		file, err := tree.resolve(name)
		if err != nil || file.Type != treeFile || runtime.GOOS != "windows" && file.Mode&0o100 == 0 {
			return fmt.Errorf("required executable %q is missing from the toolchain tree", name)
		}
	}
	for _, name := range metadata.Licenses {
		file, err := tree.resolve(name)
		if err != nil || file.Type != treeFile || file.Size == 0 {
			return fmt.Errorf("required license %q is missing from the toolchain tree", name)
		}
	}
	for _, name := range metadata.RuntimeDirs {
		dir, err := tree.resolve(name)
		if err != nil || dir.Type != treeDir {
			return fmt.Errorf("required runtime directory %q is missing from the toolchain tree", name)
		}
	}
	return nil
}
