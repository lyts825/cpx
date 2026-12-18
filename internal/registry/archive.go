package registry

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

// sourceArchiveSuffixes 列出旧式本地镜像可能使用的归档后缀，解包器仍按实际文件头选择格式。
var sourceArchiveSuffixes = []string{".zip", ".tar.gz", ".tgz", ".tar.xz", ".txz", ".tar.zst", ".tzst", ".tar"}

// extractor 记录一次解包的目标目录、已剥离的公共前缀、逻辑条目表、名称冲突表和已分配的输出字节数。
type extractor struct {
	directory string
	strip     int
	prefix    [2]string
	entries   tree
	names     map[string]string
	output    int64
}

// extractArchive 按常规压缩格式展开归档，检查原始文件和结果目录树的摘要，不附加布局变换。
func extractArchive(archive, stage string, strip int, archiveSHA, treeSHA string) error {
	return extractArchiveWithLayout(archive, stage, strip, archiveSHA, treeSHA, false, nil)
}

// extractArchiveWithLayout 先校验原始归档并读取成员，再允许 layout 选择源码根。
// 布局确定后才解析链接、比对逻辑摘要并写入源码树记录。
func extractArchiveWithLayout(archive, stage string, strip int, archiveSHA, treeSHA string, plainTar bool, layout func(*extractor) error) error {
	if strip < 0 || strip > 2 {
		return fmt.Errorf("invalid strip-components %d", strip)
	}
	file, err := openRegular(filepath.Dir(archive), filepath.Base(archive))
	if err != nil {
		return err
	}
	defer file.Close()
	actual, size, err := hashSourceArchive(file)
	if err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: archive %s: %w", archiveSHA, err)
	}
	if actual != archiveSHA {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: archive changed before extraction: expected %s, got %s", archiveSHA, actual)
	}
	var magic [6]byte
	if _, err := file.ReadAt(magic[:], 0); err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: unreadable archive signature: %w", err)
	}
	x := extractor{directory: filepath.Join(stage, "tree"), strip: strip, entries: make(tree), names: make(map[string]string)}
	if err := os.Mkdir(x.directory, 0o755); err != nil {
		return err
	}
	switch {
	case bytes.HasPrefix(magic[:], []byte("PK\x03\x04")) || bytes.HasPrefix(magic[:], []byte("PK\x05\x06")):
		err = x.readZIP(file, size)
	default:
		err = x.readArchiveTar(io.NewSectionReader(file, 0, size), magic, plainTar)
	}
	if err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: archive %s: %w", archiveSHA, err)
	}
	if layout != nil {
		if err := layout(&x); err != nil {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: archive %s: %w", archiveSHA, err)
		}
	}
	if err := x.materializeLinks(treeSHA); err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: archive %s: %w", archiveSHA, err)
	}
	return writeSourceTreeRecord(stage, x.entries)
}

// archivePath 规整归档根部的点分量并验证可移植路径。剥离目录时所有成员必须共享相同前缀，
// 仅表示被剥离目录本身的条目返回空路径。
func (x *extractor) archivePath(raw string, directory bool) (string, error) {
	name := raw
	for strings.HasPrefix(name, "./") {
		name = name[2:]
	}
	if directory {
		name = strings.TrimSuffix(name, "/")
		if name == "." || name == "" && raw == "./" {
			return "", nil
		}
	}
	if len(name) > 1024 || strings.Count(name, "/") >= 64 || !portablePath(name) {
		return "", fmt.Errorf("unsafe archive path %q", raw)
	}
	for i := range x.strip {
		prefix, remaining, present := strings.Cut(name, "/")
		if !present && !directory {
			return "", fmt.Errorf("strip-components = %d requires %d common directory components: %q", x.strip, x.strip, raw)
		}
		if x.prefix[i] == "" {
			x.prefix[i] = prefix
		} else if prefix != x.prefix[i] {
			return "", fmt.Errorf("strip-components = %d requires a common directory prefix, found %q and %q", x.strip, x.prefix[i], prefix)
		}
		if !present {
			return "", nil
		}
		name = remaining
	}
	return name, nil
}

// writeSourceTreeRecord 将跨平台的逻辑目录树单独保存为 tree.json，
// 便于以后复核宿主展开结果。
func writeSourceTreeRecord(stage string, logical tree) error {
	data, err := json.Marshal(logical)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stage, "tree.json"), data, 0o644)
}

// reserve 登记条目并递归补齐缺少的父目录。重复的目录声明可以合并，
// 文件覆盖、名称冲突和条目超限一律拒绝。
func (x *extractor) reserve(name string, entry treeEntry) error {
	if name == "" && entry.Kind == directoryEntry {
		return nil
	}
	if err := checkPath(x.names, name); err != nil {
		return err
	}
	if existing, ok := x.entries[name]; ok {
		if entry.Kind == directoryEntry && existing.Kind == directoryEntry {
			return nil
		}
		return fmt.Errorf("conflicting archive entry %q", name)
	}
	if parent := path.Dir(name); parent != "." {
		if err := x.reserve(parent, treeEntry{Kind: directoryEntry}); err != nil {
			return err
		}
	}
	if len(x.entries) >= maxSourceArchiveEntries {
		return fmt.Errorf("source archive exceeds %d entries", maxSourceArchiveEntries)
	}
	if entry.Kind == directoryEntry {
		if err := os.Mkdir(x.path(name), 0o755); err != nil {
			return x.creationError(name, err)
		}
	}
	x.entries[name] = entry
	return nil
}

// path 将已验证的逻辑路径转换为本次解包目录中的宿主路径。
func (x *extractor) path(name string) string {
	return filepath.Join(x.directory, filepath.FromSlash(name))
}

// creationError 当宿主拒绝创建条目时，用文件身份查找是否与已创建的其他名称冲突，
// 无法确认冲突时保留底层错误。
func (x *extractor) creationError(name string, err error) error {
	info, statErr := os.Lstat(x.path(name))
	if statErr == nil {
		for _, existing := range x.entries.names() {
			if existing == name {
				continue
			}
			other, err := os.Lstat(x.path(existing))
			if err == nil && os.SameFile(info, other) {
				return fmt.Errorf("path name collision between %q and %q", existing, name)
			}
		}
	}
	return fmt.Errorf("create archive path %q: %w", name, err)
}

// writeFile 先保留逻辑名称，再独占创建文件。复制过程同时计算写入内容的 SHA-256，
// 成功后补入目录树。
func (x *extractor) writeFile(name string, contents io.Reader, executable bool) error {
	entry := treeEntry{Kind: fileEntry, Executable: executable}
	if err := x.reserve(name, entry); err != nil {
		return err
	}
	hash := sha256.New()
	if err := copyRegular(io.TeeReader(contents, hash), x.path(name), fileMode(entry)); err != nil {
		return x.creationError(name, err)
	}
	entry.SHA256 = hex.EncodeToString(hash.Sum(nil))
	x.entries[name] = entry
	return nil
}

// readZIP 在限定中央目录读取量的前提下打开 ZIP，再逐个处理目录、文件与链接。
// 成员数据另按文件及总输出预算限制。
func (x *extractor) readZIP(file *os.File, size int64) error {
	input := &mirrorZIPReader{source: file, budget: mirrorZIPMaxIndex, bounded: true}
	reader, err := openMirrorIndex(input, size)
	if err != nil {
		return err
	}
	input.bounded = false
	for _, entry := range reader.File {
		mode := entry.Mode()
		name, err := x.archivePath(entry.Name, mode.IsDir())
		if err != nil {
			return err
		}
		switch {
		case mode.IsDir():
			err = x.reserve(name, treeEntry{Kind: directoryEntry})
		case mode.IsRegular(), mode&os.ModeSymlink != 0:
			err = x.readZIPFile(entry, name)
		default:
			err = fmt.Errorf("unsupported ZIP entry %q", entry.Name)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// readZIPFile 普通文件先占用展开预算再写入。符号链接只限量读取目标文本，
// 等全部成员登记后才解析。
func (x *extractor) readZIPFile(entry *zip.File, name string) error {
	if entry.UncompressedSize64 > uint64(maxSourceArchiveFile) {
		return fmt.Errorf("source archive entry %q exceeds %d bytes", name, maxSourceArchiveFile)
	}
	if entry.Mode().IsRegular() {
		if err := x.chargeOutput(name, int64(entry.UncompressedSize64)); err != nil {
			return err
		}
	}
	file, err := entry.Open()
	if err != nil {
		return err
	}
	defer file.Close()
	if entry.Mode().IsRegular() {
		return x.writeFile(name, file, entry.Mode().Perm()&0o111 != 0)
	}
	const maxLinkText = 1 << 16
	data, err := io.ReadAll(io.LimitReader(file, maxLinkText+1))
	if err != nil {
		return err
	}
	if len(data) > maxLinkText {
		return fmt.Errorf("ZIP link target is too long: %q", name)
	}
	return x.reserve(name, treeEntry{Kind: symlinkEntry, Target: string(data)})
}

// readTar 在解码总量上限内读取 TAR。文件直接写入，链接暂存为逻辑条目，
// 直到归档结束才统一解析。
func (x *extractor) readTar(source io.Reader) error {
	decoded := &tarStream{source: source, limit: maxSourceArchiveDecoded}
	reader := tar.NewReader(decoded)
	globalHeaders := 0
	for {
		start := decoded.read
		header, err := reader.Next()
		if err == io.EOF {
			// archive/tar 即使缺少一个或两个结束块也可能返回 EOF，
			// 因此还要检查本次读取量及连续零字节数。
			if decoded.read-start < 1024 || decoded.tailZeros < 1024 {
				return fmt.Errorf("tar archive is missing its end marker: %w", io.ErrUnexpectedEOF)
			}
			return decoded.checkPadding()
		}
		if err != nil {
			return err
		}
		if header.Typeflag == tar.TypeXGlobalHeader {
			// 全局 PAX 记录计入解码预算，但其伪路径不进入源码树，另设记录数量上限。
			globalHeaders++
			if globalHeaders > maxSourceArchiveEntries {
				return fmt.Errorf("tar exceeds %d PAX global headers", maxSourceArchiveEntries)
			}
			if err := validateGlobalPAX(header.PAXRecords); err != nil {
				return err
			}
			continue
		}
		name, err := x.archivePath(header.Name, header.Typeflag == tar.TypeDir)
		if err != nil {
			return err
		}
		switch header.Typeflag {
		case tar.TypeDir:
			err = x.reserve(name, treeEntry{Kind: directoryEntry})
		case tar.TypeReg, tar.TypeRegA:
			if err := x.chargeOutput(name, header.Size); err != nil {
				return err
			}
			err = x.writeFile(name, reader, header.Mode&0o111 != 0)
		case tar.TypeSymlink:
			err = x.reserve(name, treeEntry{Kind: symlinkEntry, Target: header.Linkname})
		case tar.TypeLink:
			target, pathErr := x.archivePath(header.Linkname, false)
			if pathErr != nil {
				return pathErr
			}
			err = x.reserve(name, treeEntry{Kind: hardlinkEntry, Target: target})
		default:
			err = fmt.Errorf("unsupported tar entry %q (type %q)", header.Name, header.Typeflag)
		}
		if err != nil {
			return err
		}
	}
}

// validateGlobalPAX 检查全局 PAX 元数据，禁止它为后续成员隐式指定路径、大小或稀疏布局。
func validateGlobalPAX(records map[string]string) error {
	// 标准字段合并失败时 archive/tar 可能不返回 PAXRecords，不能把这种情况当作空的合法元数据。
	if records == nil {
		return fmt.Errorf("invalid PAX global metadata: %w", tar.ErrHeader)
	}
	if records["path"] != "" || records["linkpath"] != "" || records["size"] != "" {
		return fmt.Errorf("PAX global metadata cannot set file paths or sizes")
	}
	for key, value := range records {
		if value != "" && strings.HasPrefix(key, "GNU.sparse.") {
			return fmt.Errorf("PAX global metadata cannot set sparse file layout")
		}
	}
	return nil
}

// materializeLinks 核实链接关系并把硬链接规范化为文件内容，再比对逻辑树摘要。
// Windows 展开符号链接副本，其他平台保留原始相对链接。
func (x *extractor) materializeLinks(expected string) error {
	resolved, err := x.entries.resolveLinks()
	if err != nil {
		return err
	}
	for _, name := range x.entries.names() {
		if x.entries[name].Kind != hardlinkEntry {
			continue
		}
		target := resolved[name]
		if err := x.chargeLinkedFile(name, target); err != nil {
			return err
		}
		// 无论宿主能否创建硬链接，逻辑条目都采用目标文件的摘要和执行位，使复制回退不改变内容身份。
		x.entries[name] = x.entries[target]
		if err := os.Link(x.path(target), x.path(name)); err != nil {
			if err := x.copyFile(name, target, x.entries[target]); err != nil {
				return err
			}
		}
		delete(resolved, name)
	}
	if actual := treeDigest(x.entries); expected != "" && actual != expected {
		return fmt.Errorf("source tree SHA-256 mismatch: expected %s, got %s", expected, actual)
	}
	if runtime.GOOS == "windows" {
		visible, copies, err := x.entries.copyLayout(resolved)
		if err != nil {
			return err
		}
		for _, name := range visible.names() {
			if visible[name].Kind == directoryEntry && x.entries[name].Kind != directoryEntry {
				if err := os.Mkdir(x.path(name), 0o755); err != nil {
					return x.creationError(name, err)
				}
			}
			if source, ok := copies[name]; ok {
				if err := x.chargeLinkedFile(name, source); err != nil {
					return err
				}
				if err := x.copyFile(name, source, visible[name]); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, name := range x.entries.names() {
		if link := x.entries[name]; link.Kind == symlinkEntry {
			if err := os.Symlink(link.Target, x.path(name)); err != nil {
				return fmt.Errorf("LINK_SEMANTICS_UNAVAILABLE: %q -> %q: %w", name, link.Target, err)
			}
		}
	}
	return nil
}

// chargeLinkedFile 按目标文件的实际长度计入额外输出，防止别名展开绕过文件总量限制。
func (x *extractor) chargeLinkedFile(name, target string) error {
	info, err := os.Stat(x.path(target))
	if err != nil {
		return err
	}
	return x.chargeOutput(name, info.Size())
}

// chargeOutput 在写入前核对单个文件和剩余总预算，比较剩余空间以避免先累加再检查造成溢出。
func (x *extractor) chargeOutput(name string, size int64) error {
	if size < 0 || size > maxSourceArchiveFile {
		return fmt.Errorf("source archive entry %q exceeds %d bytes", name, maxSourceArchiveFile)
	}
	if size > maxSourceArchiveOutput-x.output {
		return fmt.Errorf("source archive expands beyond %d bytes at %q", int64(maxSourceArchiveOutput), name)
	}
	x.output += size
	return nil
}

// copyFile 以常规文件方式复制已解析的目标，适用于硬链接创建失败及需要展开链接的宿主。
func (x *extractor) copyFile(destination, source string, entry treeEntry) error {
	file, err := openRegular(x.directory, filepath.FromSlash(source))
	if err != nil {
		return err
	}
	defer file.Close()
	if err := copyRegular(file, x.path(destination), fileMode(entry)); err != nil {
		return x.creationError(destination, err)
	}
	return nil
}
