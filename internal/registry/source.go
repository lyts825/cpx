package registry

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/model"
	"kaede/internal/platform"
)

// SourceFileReference 以逻辑路径和原始内容摘要标识经配方认证的逐文件来源，不依赖下载地址。
type SourceFileReference struct {
	Path   string `toml:"path" json:"path"`
	SHA256 string `toml:"sha256" json:"sha256"`
}

// SourceFiles 返回经过校验的文件引用副本，调用方可独立整理结果而不改动配方内部状态。
func (recipe *Recipe) SourceFiles() []SourceFileReference {
	return slices.Clone(recipe.sourceFiles)
}

// sourceFileReferences 统一摘要大小写并按路径排序，使文件引用顺序与配方中的声明顺序无关。
func sourceFileReferences(source model.Source) []SourceFileReference {
	var files []SourceFileReference
	for _, file := range source.Files {
		files = append(files, SourceFileReference{Path: file.Path, SHA256: strings.ToLower(file.SHA256)})
	}
	slices.SortFunc(files, func(a, b SourceFileReference) int { return cmp.Compare(a.Path, b.Path) })
	return files
}

// sourceFileTreeDigest 根据逐文件声明重建逻辑目录树，
// 补齐所有隐式父目录后计算与归档来源相同格式的摘要。
func sourceFileTreeDigest(files []model.SourceFile) string {
	logical := make(tree, len(files))
	for _, file := range files {
		logical[file.Path] = treeEntry{Kind: fileEntry, SHA256: file.SHA256}
		for dir := path.Dir(file.Path); dir != "."; dir = path.Dir(dir) {
			if _, exists := logical[dir]; exists {
				break
			}
			logical[dir] = treeEntry{Kind: directoryEntry}
		}
	}
	return treeDigest(logical)
}

// sourceFileInput 将逻辑文件引用与本地对象根及其相对文件名配对，
// 区分包内输出位置与实际读取位置。
type sourceFileInput struct {
	SourceFileReference
	root, name string
}

// sourceInputs 表示物化源码所需的本地输入。归档和逐文件列表走不同读取路径，
// 最终都生成同一种逻辑树记录。
type sourceInputs struct {
	archive  string
	files    []sourceFileInput
	plainTar bool
}

// materialize 将归档或逐文件输入写入独立暂存区。逐文件模式逐项核对原始摘要，
// 并在写入目录树记录前验证合计的逻辑树摘要。
func (input sourceInputs) materialize(ctx context.Context, stage string, strip int, includes []string, archiveSHA, treeSHA string) error {
	if input.archive != "" {
		return extractSelectedArchiveFormat(ctx, input.archive, stage, strip, includes, archiveSHA, treeSHA, input.plainTar)
	}
	x := extractor{directory: filepath.Join(stage, "tree"), entries: make(tree), names: make(map[string]string)}
	if err := os.Mkdir(x.directory, 0o755); err != nil {
		return err
	}
	for _, file := range input.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := x.addSourceFile(file); err != nil {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: source file %q (SHA-256 %s): %w", file.Path, file.SHA256, err)
		}
	}
	if actual := treeDigest(x.entries); treeSHA != "" && actual != treeSHA {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: source tree SHA-256 mismatch: expected %s, got %s", treeSHA, actual)
	}
	return writeSourceTreeRecord(stage, x.entries)
}

// addSourceFile 检查目标路径和大小预算，精确复制单个原始文件，
// 并将实际写入字节的摘要与配方声明比对。
func (x *extractor) addSourceFile(file sourceFileInput) error {
	if len(file.Path) > 1024 || strings.Count(file.Path, "/") >= 64 || !portablePath(file.Path) {
		return fmt.Errorf("unsafe raw file path %q", file.Path)
	}
	in, err := openRegular(file.root, file.name)
	if err != nil {
		return err
	}
	defer in.Close()
	size, err := sourceObjectSize(in, true)
	if err != nil {
		return err
	}
	if err := x.chargeOutput(file.Path, size); err != nil {
		return err
	}
	input := &io.LimitedReader{R: in, N: size + 1}
	if err := x.writeFile(file.Path, input, false); err != nil {
		return err
	}
	if input.N != 1 {
		return fmt.Errorf("file size changed while reading")
	}
	if actual := x.entries[file.Path].SHA256; actual != file.SHA256 {
		return fmt.Errorf("file SHA-256 mismatch: expected %s, got %s", file.SHA256, actual)
	}
	return nil
}

// extractSelectedArchive 在默认压缩格式下按 include-files 选择源码，
// 未指定筛选条件时保留整棵目录树。
func extractSelectedArchive(ctx context.Context, archive, stage string, strip int, includes []string, archiveSHA, treeSHA string) error {
	return extractSelectedArchiveFormat(ctx, archive, stage, strip, includes, archiveSHA, treeSHA, false)
}

// extractSelectedArchiveFormat 根据调用方允许的归档格式解包，再按路径分量匹配筛选规则。
// 最终树只包含命中的非目录条目及其必要祖先目录。
func extractSelectedArchiveFormat(ctx context.Context, archive, stage string, strip int, includes []string, archiveSHA, treeSHA string, plainTar bool) (err error) {
	if len(includes) == 0 {
		return extractArchiveWithLayout(archive, stage, strip, archiveSHA, treeSHA, plainTar, nil)
	}
	// 先校验完整归档中的路径与链接，再应用筛选。即使被丢弃的成员发生变化，
	// 也必须能通过原始归档摘要发现。
	unfiltered, err := os.MkdirTemp(stage, ".cpx-unfiltered-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, platform.RemoveAll(unfiltered)) }()
	if err := extractArchiveWithLayout(archive, unfiltered, strip, archiveSHA, "", plainTar, nil); err != nil {
		return err
	}
	logical, err := loadSourceTreeRecord(unfiltered)
	if err != nil {
		return err
	}
	patterns := make([][]string, len(includes))
	for i, pattern := range includes {
		patterns[i] = strings.Split(pattern, "/")
	}
	selected := make(tree)
	for _, name := range logical.names() {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry := logical[name]
		if entry.Kind == directoryEntry {
			continue
		}
		parts := strings.Split(name, "/")
		if !slices.ContainsFunc(patterns, func(pattern []string) bool {
			return platform.MatchPathGlob(pattern, parts)
		}) {
			continue
		}
		selected[name] = entry
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if _, exists := selected[dir]; exists {
				break
			}
			selected[dir] = logical[dir]
		}
	}
	if len(selected) == 0 {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: source.include-files selected no archive files")
	}
	edit := sourceEdits{base: filepath.Join(unfiltered, "tree"), logical: selected}
	if err := edit.writeTree(stage, treeSHA); err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: filter archive %s: %w", archiveSHA, err)
	}
	return nil
}

// loadSourceTreeRecord 从源码对象读取逻辑树记录。这里只负责解析，
// 调用方需要结合可信摘要或已完成的解包校验使用结果。
func loadSourceTreeRecord(dir string) (tree, error) {
	data, err := readRegular(dir, "tree.json")
	if err != nil {
		return nil, err
	}
	var logical tree
	err = json.Unmarshal(data, &logical)
	return logical, err
}
