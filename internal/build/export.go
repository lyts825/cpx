package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"kaede/internal/platform"
	"kaede/internal/sbom"
)

// 导出根目录用独立标记声明归属，每个安装代再用清单逐项记录文件。
// 更新前需要分别验证两个层级。
const (
	installOwner = ".cpx-install.json"
	exportOwner  = ".cpx-export-output"
)

// exportView 将安装清单和已验证的文件树绑定到构建租约。读取期间持有共享锁，
// 防止安装中途释放视图。
type exportView struct {
	mu       sync.RWMutex
	closed   bool
	root     string
	snapshot *exportSnapshot
	verified []productFile
}

// close 等待正在进行的安装读取结束，标记视图已关闭，阻止新的调用继续使用它。
func (view *exportView) close() {
	view.mu.Lock()
	defer view.mu.Unlock()
	view.closed = true
}

// installFile 记录安装前缀内的相对路径、内容摘要和预期权限，供安装后逐项核对。
type installFile struct {
	Path   string      `json:"path"`
	SHA256 string      `json:"sha256"`
	Mode   os.FileMode `json:"mode"`
}

// installOwnerFile 列出当前安装代拥有的文件。该记录自身的摘要同时是安装代的目录名。
type installOwnerFile struct {
	Format int           `json:"format"`
	Files  []installFile `json:"files"`
}

// ExportContext 从启用 Options.Export 的同一次构建导出可迁移的只读快照，返回实际安装前缀。
// 调用方在导出完成前必须保持构建租约有效。
func ExportContext(ctx context.Context, products []Product, base string) (prefix string, resultErr error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(products) == 0 || products[0].install == nil {
		return "", fmt.Errorf("export requires products built with export enabled")
	}
	view := products[0].install
	for _, product := range products {
		if product.install != view {
			return "", fmt.Errorf("export products must come from the same build view")
		}
	}
	view.mu.RLock()
	defer view.mu.RUnlock()
	if view.closed {
		return "", fmt.Errorf("the export build view lease has been released")
	}
	base, err := view.snapshot.destination(base)
	if err != nil {
		return "", err
	}
	return publishInstallContext(ctx, base, func(stage string) error {
		if err := verifyProductTree(ctx, view.root, view.verified); err != nil {
			return fmt.Errorf("verified export view changed before installation: %w", err)
		}
		return stageInstallation(ctx, stage, view)
	})
}

// publishInstallContext 按目标目录串行发布。先在同级临时目录生成并验证安装树，
// 再按清单摘要复用或发布完整的一代。
func publishInstallContext(ctx context.Context, base string, stageInstall func(string) error) (_ string, resultErr error) {
	parent := filepath.Dir(base)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	key := ".cpx-export-" + digest(strings.ToLower(filepath.Base(base)))[:20]
	unlock, err := platform.LeaseFile(ctx, filepath.Join(parent, key+".lock"), platform.ExclusiveLease)
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, unlock()) }()
	if _, err := checkExportBase(base); err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(parent, key+"-stage-")
	if err != nil {
		return "", err
	}
	defer func() { _ = platform.RemoveAll(stage) }()
	if err := os.Chmod(stage, 0o755); err != nil {
		return "", err
	}
	if err := stageInstall(stage); err != nil {
		return "", err
	}
	name, err := verifyInstallGeneration(ctx, stage)
	if err != nil {
		return "", err
	}
	prefix := filepath.Join(base, name)
	// 暂存可能耗时，发布前再次核对目录归属，避免占用期间出现的非托管目录。
	owned, err := checkExportBase(base)
	if err != nil {
		return "", err
	}
	if !owned {
		if err := makeBuildDirectory(base); err != nil {
			return "", err
		}
		if _, err := platform.CreateFile(filepath.Join(base, exportOwner), []byte("cpx-export-v1\n"), exportMetadataMode()); err != nil {
			return "", err
		}
	}
	if exists, err := platform.DirectoryExists(prefix); err != nil {
		return "", err
	} else if exists {
		// 同名目录的内容可能已被外部改动，只有完整校验和目录名都匹配时才能复用。
		sum, err := verifyInstallGeneration(ctx, prefix)
		if err != nil {
			return "", err
		}
		if sum != name {
			return "", fmt.Errorf("export generation %q does not match its content digest", prefix)
		}
		return prefix, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := platform.PublishNewDirectory(stage, prefix); err != nil {
		return "", err
	}
	return prefix, nil
}

// destination 解析导出位置并拒绝覆盖源码、管理目录或与头文件、缓存和工具链重叠的路径。
func (s *exportSnapshot) destination(prefix string) (string, error) {
	if prefix == "" {
		return "", fmt.Errorf("export output prefix is empty")
	}
	abs, err := filepath.Abs(prefix)
	if err != nil {
		return "", err
	}
	if filepath.Dir(abs) == abs || strings.HasPrefix(strings.ToLower(filepath.Base(abs)), ".cpx-export-") {
		return "", fmt.Errorf("invalid export output prefix %q", prefix)
	}
	if _, err := platform.DirectoryExists(abs); err != nil {
		return "", err
	}
	abs, err = resolveExportPath(abs)
	if err != nil {
		return "", err
	}
	var managedExport bool
	for _, dir := range unique(s.protected) {
		root, err := resolveExportPath(dir)
		if err != nil {
			return "", err
		}
		if dir == s.opt.Root {
			managedExport = exportWithin(filepath.Join(root, ".kaede", "export"), abs)
		}
		if exportWithin(abs, root) || (!managedExport && exportWithin(filepath.Join(root, ".kaede"), abs)) || exportWithin(filepath.Join(root, ".git"), abs) {
			return "", fmt.Errorf("export prefix %q would replace a source directory or enter its managed state", prefix)
		}
	}
	protectedTrees := []string{s.opt.CacheDir, s.opt.Tools.Root}
	for _, tree := range s.headerTrees {
		// 头文件扫描会跳过工作区状态目录，工作区根本身作为包含目录时仍可使用托管导出位置。
		if !managedExport || filepath.Clean(tree.directory) != s.opt.Root {
			protectedTrees = append(protectedTrees, tree.directory)
		}
	}
	for _, dir := range unique(protectedTrees) {
		if dir == "" {
			continue
		}
		root, err := resolveExportPath(dir)
		if err != nil {
			return "", err
		}
		if exportWithin(abs, root) || exportWithin(root, abs) {
			return "", fmt.Errorf("export prefix %q overlaps a public include, cache or toolchain directory", prefix)
		}
	}
	return abs, nil
}

// resolveExportPath 从最深的现有祖先解析真实路径，再拼回尚未创建的后缀，
// 使新目录也能参与重叠检查。
func resolveExportPath(name string) (string, error) {
	var suffix []string
	for {
		if _, err := os.Lstat(name); err == nil {
			base, err := platform.CanonicalPath(name)
			if err != nil {
				return "", err
			}
			return filepath.Join(append([]string{base}, suffix...)...), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(name)
		if parent == name {
			return "", fmt.Errorf("could not resolve export path %q", name)
		}
		suffix = append([]string{filepath.Base(name)}, suffix...)
		name = parent
	}
}

// checkExportBase 判断导出根目录的归属。空目录可初始化，
// 非空目录须同时具有有效标记且只包含可识别的安装代。
func checkExportBase(base string) (bool, error) {
	exists, err := platform.DirectoryExists(base)
	if err != nil || !exists {
		return false, err
	}
	entries, err := os.ReadDir(base)
	if err != nil || len(entries) == 0 {
		return false, err
	}
	data, err := readInstallRecord(filepath.Join(base, exportOwner), 128)
	if err != nil || string(data) != "cpx-export-v1\n" {
		return false, fmt.Errorf("nonempty export output directory %q is not owned by cpx", base)
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == exportOwner {
			continue
		}
		if !entry.IsDir() || !exportDigestName(name) {
			return false, fmt.Errorf("export output directory %q contains an unowned entry %q", base, name)
		}
		marker := filepath.Join(base, name, installOwner)
		if info, err := os.Lstat(marker); err != nil || !info.Mode().IsRegular() {
			return false, fmt.Errorf("export output directory %q contains an unowned generation %q", base, name)
		}
	}
	return true, nil
}

// stageInstallation 按快照复制已验证的安装文件，按需为最终路径生成物料清单，
// 最后写出目录归属记录。
func stageInstallation(ctx context.Context, stage string, view *exportView) error {
	owner := installOwnerFile{Format: 1, Files: make([]installFile, 0, len(view.snapshot.installFiles))}
	for _, input := range view.snapshot.installFiles {
		if err := ctx.Err(); err != nil {
			return err
		}
		source := filepath.Join(view.root, filepath.FromSlash(input.file.path))
		dest := filepath.Join(stage, filepath.FromSlash(input.destination))
		if err := platform.AtomicWrite(dest, input.file.mode, func(out io.Writer) error {
			in, err := os.Open(source)
			if err != nil {
				return err
			}
			_, err = io.Copy(out, in)
			return errors.Join(err, in.Close())
		}); err != nil {
			return err
		}
		owner.Files = append(owner.Files, installFile{Path: input.destination, SHA256: input.file.digest, Mode: input.file.mode})
	}
	if inventory := view.snapshot.inventory; inventory != nil {
		output := sbom.Output{Name: "cpx SDK", Purpose: "LIBRARY", Path: "share/cpx/" + sbom.Filename,
			Mode: exportMetadataMode(), ExcludedFiles: []string{installOwner}}
		for _, file := range owner.Files {
			output.Files = append(output.Files, sbom.File{Path: file.Path, SHA256: file.SHA256,
				LicenseNotice: strings.HasPrefix(file.Path, "share/licenses/")})
		}
		sum, err := inventory.Write(ctx, stage, output)
		if err != nil {
			return err
		}
		owner.Files = append(owner.Files, installFile{Path: output.Path, SHA256: sum, Mode: output.Mode})
	}
	return writeInstallOwner(stage, owner)
}

// writeInstallOwner 将安装记录写入暂存目录，内容决定后续安装代的身份。
func writeInstallOwner(stage string, owner installOwnerFile) error {
	// 按目录分量排序以重现目录遍历顺序，避免映射迭代顺序导致重复导出的摘要不同。
	slices.SortFunc(owner.Files, func(a, b installFile) int {
		return slices.Compare(strings.Split(a.Path, "/"), strings.Split(b.Path, "/"))
	})
	data, err := json.MarshalIndent(owner, "", "  ")
	if err != nil {
		return err
	}
	return platform.WriteFile(filepath.Join(stage, installOwner), append(data, '\n'), exportMetadataMode())
}

// verifyInstallGeneration 校验归属记录的格式及全部目录内容。
// 拒绝大小写冲突、额外文件和被改动的产物，返回记录摘要。
func verifyInstallGeneration(ctx context.Context, prefix string) (string, error) {
	marker := filepath.Join(prefix, installOwner)
	data, err := readInstallRecord(marker, 32<<20)
	if err != nil {
		return "", fmt.Errorf("export generation %q is not owned by cpx: %w", prefix, err)
	}
	var owner installOwnerFile
	if err := json.Unmarshal(data, &owner); err != nil || owner.Format != 1 || len(owner.Files) == 0 {
		return "", fmt.Errorf("invalid cpx install ownership record in %q", prefix)
	}
	files := make([]productFile, 0, len(owner.Files)+1)
	seen := make(map[string]bool, len(owner.Files))
	for _, file := range owner.Files {
		name := strings.ToLower(file.Path)
		if !exportRelative(file.Path) || name == installOwner || seen[name] || !exportDigestName(file.SHA256) || file.Mode != file.Mode.Perm() {
			return "", fmt.Errorf("invalid cpx install ownership record entry %q", file.Path)
		}
		seen[name] = true
		files = append(files, productFile{file.Path, file.SHA256, file.Mode})
	}
	// 归属记录不在自身列出的文件中，核对整棵目录树时需单独加入。
	sum := sha256.Sum256(data)
	name := hex.EncodeToString(sum[:])
	files = append(files, productFile{installOwner, name, exportMetadataMode()})
	if err := verifyProductTree(ctx, prefix, files); err != nil {
		return "", fmt.Errorf("export generation %q contains changed or unowned files: %w", prefix, err)
	}
	return name, nil
}

// exportDigestName 限定导出代名为完整的小写十六进制 SHA-256 摘要。
func exportDigestName(name string) bool {
	return len(name) == 64 && strings.Trim(name, "0123456789abcdef") == ""
}

// readInstallRecord 只从大小在指定范围内的普通文件读取安装记录，拒绝符号链接等特殊条目。
func readInstallRecord(file string, maxSize int64) ([]byte, error) {
	info, err := os.Lstat(file)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxSize {
		return nil, fmt.Errorf("invalid installation record %q", file)
	}
	return os.ReadFile(file)
}
