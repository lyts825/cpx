package registry

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// 这些单字符类型标识也参与逻辑目录树摘要计算。硬链接只在解包过程中使用，
// 写入最终清单前归并为文件内容。
const (
	directoryEntry = "D"
	fileEntry      = "F"
	symlinkEntry   = "L"
	hardlinkEntry  = "H"
)

// treeEntry 描述跨平台逻辑条目。常规文件只保留摘要与执行位，符号链接保留目标原文，
// 目录只需记录类型。
type treeEntry struct {
	Kind       string `json:"kind"`
	SHA256     string `json:"sha256,omitempty"`
	Executable bool   `json:"executable,omitempty"`
	Target     string `json:"target,omitempty"`
}

// tree 将以斜杠分隔的包内相对路径映射到逻辑条目，与宿主如何保存链接和权限分开。
type tree map[string]treeEntry

// names 返回按原始路径排序的独立列表，为摘要计算与逐项检查提供稳定顺序。
func (t tree) names() []string {
	names := make([]string, 0, len(t))
	for name := range t {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// treeDigest 依次写入类型、路径及该类型特有的数据，字段间以 NUL 分隔。
// 时间戳、宿主目录和非执行权限不影响逻辑身份。
func treeDigest(t tree) string {
	hash := sha256.New()
	for _, name := range t.names() {
		entry := t[name]
		fmt.Fprintf(hash, "%s\x00%s\x00", entry.Kind, name)
		switch entry.Kind {
		case fileEntry:
			exec := '0'
			if entry.Executable {
				exec = '1'
			}
			fmt.Fprintf(hash, "%s\x00%c\x00", entry.SHA256, exec)
		case symlinkEntry:
			fmt.Fprintf(hash, "%s\x00", entry.Target)
		}
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// portablePath 要求路径符合 fs.FS 的相对路径格式，
// 且每一级名称都可在受支持的宿主上安全使用。
func portablePath(name string) bool {
	if !fs.ValidPath(name) || name == "." {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if !safeComponent(part) {
			return false
		}
	}
	return true
}

// safeComponent 拒绝非法编码、控制字符、保留标点、尾随点或空格，以及 Windows 设备名。
// 带扩展名的设备名也会被识别。
func safeComponent(part string) bool {
	if part == "" || !utf8.ValidString(part) || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") ||
		strings.ContainsAny(part, `<>:"/\|?*`) || strings.ContainsFunc(part, unicode.IsControl) {
		return false
	}
	base, _, _ := strings.Cut(strings.ToUpper(part), ".")
	base = strings.TrimRight(base, " ")
	switch base {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return false
	}
	if strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT") {
		switch base[3:] {
		case "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³":
			return false
		}
	}
	return true
}

// foldPath 将每个字符映射到 Unicode 简单大小写折叠环中最小的码点，
// 使等价拼写得到相同的冲突检查键。
func foldPath(name string) string {
	return strings.Map(func(r rune) rune {
		smallest := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			smallest = min(smallest, next)
		}
		return smallest
	}, name)
}

// checkPath 记录折叠键对应的原名，防止不同拼写在目标文件系统上指向同一条目。
// 完全相同的重复名称由调用方按类型处理。
func checkPath(names map[string]string, name string) error {
	if !portablePath(name) {
		return fmt.Errorf("unsafe path %q", name)
	}
	key := foldPath(name)
	if other, exists := names[key]; exists && other != name {
		return fmt.Errorf("path name collision between %q and %q", other, name)
	}
	names[key] = name
	return nil
}

// fileMode 根据逻辑执行位产生统一文件权限，不沿用归档中的其他权限位。
func fileMode(entry treeEntry) fs.FileMode {
	if entry.Executable {
		return 0o755
	}
	return 0o644
}

// copyPort 将本地配方中的普通目录和文件复制到新位置，检查名称冲突与覆盖层配额，
// 拒绝链接和其他特殊对象。
func copyPort(source fs.FS, destination string) error {
	names := make(map[string]string)
	var overlay overlayBudget
	return fs.WalkDir(source, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if err := checkPath(names, name); err != nil {
			return err
		}
		overlayFile, err := overlay.record(name, entry.IsDir())
		if err != nil {
			return err
		}
		target := filepath.Join(destination, filepath.FromSlash(name))
		if entry.IsDir() {
			return os.Mkdir(target, 0o755)
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("unsupported entry in recipe tree: %s", name)
		}
		file, err := source.Open(name)
		if err != nil {
			return err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("not a regular recipe file: %s", name)
		}
		mode := fileMode(treeEntry{Executable: info.Mode().Perm()&0o111 != 0})
		if !overlayFile {
			return copyRegular(file, target, mode)
		}
		before, err := entry.Info()
		if err != nil || !before.Mode().IsRegular() || !os.SameFile(before, info) {
			return fmt.Errorf("recipe overlay file %q changed while opening", name)
		}
		input, err := overlay.limit(name, file, info.Size())
		if err != nil {
			return err
		}
		if err := copyRegular(input, target, mode); err != nil {
			return err
		}
		// 限量读取器预留了一个探测字节，恰好剩余一字节才表示实际大小与打开时一致。
		if input.N != 1 {
			return fmt.Errorf("recipe overlay file %q changed size while copying", name)
		}
		return nil
	})
}

// scanTree 按给定的链接与只读策略扫描目录，返回可用于计算逻辑摘要的条目集合。
func scanTree(dir string, links, sealed bool) (tree, error) {
	return scanTreeReading(dir, links, sealed, "", nil)
}

// scanTreeReading 遍历并计算逻辑树，按需保留指定文件的原始字节。
// 解析清单与树摘要使用同一次读取结果，避免二次打开读到不同内容。
func scanTreeReading(dir string, links, sealed bool, capture string, data *[]byte) (tree, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("invalid tree directory %s", dir)
	}
	if sealed {
		if err := verifySourceProtection(dir, info.Mode()); err != nil {
			return nil, err
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	entries := make(tree)
	names := make(map[string]string)
	var overlay overlayBudget
	err = fs.WalkDir(root.FS(), ".", func(name string, info fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if err := checkPath(names, name); err != nil {
			return err
		}
		var overlayFile bool
		// 捕获配方清单时还要核对覆盖层的条目数和大小。普通源码扫描不套用配方目录的特殊限制。
		if capture == "port.toml" {
			overlayFile, err = overlay.record(name, info.IsDir())
			if err != nil {
				return err
			}
		}
		if sealed && info.Type()&fs.ModeSymlink == 0 {
			stat, err := info.Info()
			if err != nil {
				return err
			}
			if err := verifySourceProtection(filepath.Join(dir, filepath.FromSlash(name)), stat.Mode()); err != nil {
				return err
			}
		}
		switch {
		case info.IsDir():
			entries[name] = treeEntry{Kind: directoryEntry}
		case info.Type().IsRegular():
			file, err := root.Open(filepath.FromSlash(name))
			if err != nil {
				return err
			}
			defer file.Close()
			stat, err := file.Stat()
			if err != nil {
				return err
			}
			if !stat.Mode().IsRegular() {
				return fmt.Errorf("not a regular file: %s", name)
			}
			var actual string
			if name == capture {
				*data, err = io.ReadAll(file)
				actual = digestBytes(*data)
			} else if overlayFile {
				before, statErr := root.Lstat(filepath.FromSlash(name))
				if statErr != nil || !before.Mode().IsRegular() || !os.SameFile(before, stat) {
					return fmt.Errorf("recipe overlay file %q changed while opening", name)
				}
				input, err := overlay.limit(name, file, stat.Size())
				if err != nil {
					return err
				}
				actual, err = hashFile(input)
				if err != nil {
					return err
				}
				if input.N != 1 {
					return fmt.Errorf("recipe overlay file %q changed size while verifying", name)
				}
			} else {
				actual, err = hashFile(file)
			}
			if err != nil {
				return err
			}
			entries[name] = treeEntry{Kind: fileEntry, SHA256: actual, Executable: stat.Mode().Perm()&0o111 != 0}
		case links && info.Type()&fs.ModeSymlink != 0:
			target, err := root.Readlink(filepath.FromSlash(name))
			if err != nil {
				return err
			}
			entries[name] = treeEntry{Kind: symlinkEntry, Target: target}
		default:
			return fmt.Errorf("unsupported tree entry: %s", name)
		}
		return nil
	})
	return entries, err
}

// verifySource 在不保留文件句柄的情况下验证源码对象的封存状态、逻辑树和实际目录布局。
func verifySource(dir, expected string) error {
	return verifyPinnedSource(dir, expected, nil)
}

// verifyPinnedSource 按是否需要构建期保护选择读取方式。先验证 tree.json 对应的逻辑身份，
// 再核对宿主实际呈现的文件与目录。
func verifyPinnedSource(dir, expected string, pins *sourcePins) error {
	var data []byte
	var pinnedRoot *os.File
	var err error
	if pins != nil {
		data, pinnedRoot, err = pins.openTree(dir)
	} else {
		if err := verifySourceEnvelope(dir); err != nil {
			return err
		}
		data, err = readRegular(dir, "tree.json")
	}
	if err != nil {
		return err
	}
	logical, err := decodeSourceTree(data, expected)
	if err != nil {
		return err
	}
	return verifySourceLayout(dir, logical, pins, pinnedRoot)
}

// decodeSourceTree 检查源码清单的路径冲突、父目录关系和各类条目的字段组合，
// 重算树摘要并与预期值比对。
func decodeSourceTree(data []byte, expected string) (tree, error) {
	var logical tree
	if err := json.Unmarshal(data, &logical); err != nil {
		return nil, err
	}
	names := make(map[string]string)
	for _, name := range logical.names() {
		if err := checkPath(names, name); err != nil {
			return nil, err
		}
		if parent := path.Dir(name); parent != "." && logical[parent].Kind != directoryEntry {
			return nil, fmt.Errorf("missing tree directory %q", parent)
		}
		entry := logical[name]
		switch {
		case entry.Kind == directoryEntry && entry.Target == "" && entry.SHA256 == "" && !entry.Executable:
		case entry.Kind == fileEntry && entry.Target == "" && validDigest(entry.SHA256):
		case entry.Kind == symlinkEntry && entry.SHA256 == "" && !entry.Executable:
		default:
			return nil, fmt.Errorf("invalid source tree entry %q", name)
		}
	}
	if actual := treeDigest(logical); logical == nil || actual != expected {
		return nil, fmt.Errorf("source tree SHA-256 mismatch: expected %s, got %s", expected, actual)
	}
	return logical, nil
}

// verifySourceLayout 从逻辑树推导当前系统应看到的布局。
// Windows 用文件副本表示链接且不核对执行位，所有平台都检查条目内容及总数。
func verifySourceLayout(dir string, logical tree, pins *sourcePins, pinnedRoot *os.File) error {
	resolved, err := logical.resolveLinks()
	if err != nil {
		return err
	}
	visible := logical
	if runtime.GOOS == "windows" {
		visible, _, err = logical.copyLayout(resolved)
		if err != nil {
			return err
		}
	}
	var actual tree
	if pins != nil {
		actual, err = pins.scanTree(pinnedRoot)
	} else {
		actual, err = scanTree(filepath.Join(dir, "tree"), runtime.GOOS != "windows", true)
	}
	if err != nil {
		return err
	}
	for _, name := range visible.names() {
		entry := visible[name]
		if runtime.GOOS == "windows" {
			entry.Executable = false
		}
		if actual[name] != entry {
			return fmt.Errorf("materialized source differs at %q", name)
		}
	}
	if len(visible) != len(actual) {
		return fmt.Errorf("unexpected entries in materialized source tree")
	}
	return nil
}
