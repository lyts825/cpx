package env

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/actioncache"
	"kaede/internal/envshim"
)

// inventoryPath 指向当前代的文件归属清单，其摘要单独保存在环境元数据中。
const inventoryPath = "share/cpx/files.json"

// ownedFile 沿用动作缓存的文件记录格式，使环境验证与组件投影使用一致的文件属性表示。
type ownedFile = actioncache.FileRecord

// inventory 将归属清单绑定到具体代次，防止把上次发布的文件列表用于新目录。
type inventory struct {
	Format     int         `json:"format"`
	Generation string      `json:"generation"`
	Files      []ownedFile `json:"files"`
}

// validRelative 限制清单项为已规范化的本地相对路径，
// 不能指向环境根自身或包含平台特有的路径分隔符。
func validRelative(name string) bool {
	return name != "." && filepath.IsLocal(filepath.FromSlash(name)) && !strings.ContainsAny(name, "\\:\x00") && path.Clean(name) == name
}

// sortFiles 按环境内相对路径排序，让相同的文件集合产生可重复的清单摘要。
func sortFiles(files []ownedFile) {
	slices.SortFunc(files, func(a, b ownedFile) int { return cmp.Compare(a.Path, b.Path) })
}

// fileRecord 目录记录类型，普通文件记录权限、大小和摘要。
// 符号链接只允许出现在 bin 下并指向同级文件名。
func fileRecord(root, name string) (ownedFile, error) {
	f := ownedFile{Path: name}
	file := filepath.Join(root, filepath.FromSlash(name))
	info, err := os.Lstat(file)
	if err != nil {
		return f, err
	}
	switch {
	case info.IsDir():
		f.Dir = true
	case info.Mode()&os.ModeSymlink != 0:
		f.Link, err = os.Readlink(file)
		if err == nil && (path.Dir(name) != "bin" || filepath.Base(f.Link) != f.Link || !validRelative(f.Link)) {
			return f, fmt.Errorf("ENV_CORRUPT: unexpected symbolic link %s", name)
		}
	case info.Mode().IsRegular():
		f.Mode = uint32(info.Mode().Perm())
		f.Size = info.Size()
		f.SHA256, err = checksum(file)
	default:
		return f, fmt.Errorf("ENV_CORRUPT: unexpected file type %s", name)
	}
	return f, err
}

// walkManaged 只遍历受管理的顶层路径，跳过归属清单自身。
// 独立环境的可编辑状态、锁文件和外部项目不参与清单。
func walkManaged(ctx context.Context, root string, visit func(name string, d fs.DirEntry) error) error {
	for _, slot := range managed {
		dir := filepath.Join(root, slot)
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if err := filepath.WalkDir(dir, func(file string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			rel, err := filepath.Rel(root, file)
			if err != nil {
				return err
			}
			name := filepath.ToSlash(rel)
			if name == inventoryPath && !d.IsDir() {
				return nil
			}
			return visit(name, d)
		}); err != nil {
			return err
		}
	}
	return nil
}

// writeInventory 从实际暂存内容生成有序的归属清单，并把写出的文档摘要存入环境元数据。
func writeInventory(ctx context.Context, stage string, m *envshim.Metadata) error {
	doc := inventory{Format: 1, Generation: m.Generation}
	err := walkManaged(ctx, stage, func(name string, _ fs.DirEntry) error {
		f, err := fileRecord(stage, name)
		if err == nil {
			doc.Files = append(doc.Files, f)
		}
		return err
	})
	if err != nil {
		return err
	}
	sortFiles(doc.Files)
	m.FilesSHA256, err = writeDocument(stage, inventoryPath, doc)
	return err
}

// knownFiles 核对清单摘要、格式和代次后建立路径索引，拒绝越界或重复的清单项。
func knownFiles(root string, m envshim.Metadata) (map[string]ownedFile, error) {
	file := filepath.Join(root, inventoryPath)
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("ENV_CORRUPT: %s: %w", inventoryPath, err)
	}
	var doc inventory
	if envshim.Digest(data) != m.FilesSHA256 || json.Unmarshal(data, &doc) != nil || doc.Format != 1 || doc.Generation != m.Generation {
		return nil, fmt.Errorf("ENV_CORRUPT: %s 的内容或代次不匹配", inventoryPath)
	}
	files := map[string]ownedFile{}
	for _, f := range doc.Files {
		if !validRelative(f.Path) || files[f.Path].Path != "" {
			return nil, fmt.Errorf("ENV_CORRUPT: 文件清单路径无效 %q", f.Path)
		}
		files[f.Path] = f
	}
	return files, nil
}

// Verify 核对有代次记录的环境中所有托管条目。已登记但损坏的文件可修复，
// 未登记的文件不能覆盖或删除。
func Verify(ctx context.Context, root string, m envshim.Metadata) error {
	if m.Generation == "" {
		return nil
	}
	files, err := knownFiles(root, m)
	if err != nil {
		return err
	}
	if err := walkManaged(ctx, root, func(name string, _ fs.DirEntry) error {
		want, ok := files[name]
		if !ok {
			return unowned(root, name)
		}
		got, err := fileRecord(root, name)
		if err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("ENV_CORRUPT: %s 摘要或属性不符，期望 %s，得到 %s", name, want.SHA256, got.SHA256)
		}
		delete(files, name)
		return nil
	}); err != nil {
		return err
	}
	if len(files) != 0 {
		var names []string
		for name := range files {
			names = append(names, name)
		}
		slices.Sort(names)
		return fmt.Errorf("ENV_CORRUPT: %s 缺少 %d 个文件或目录，首项 %s", root, len(names), names[0])
	}
	return nil
}

// unowned 标识必须保留的未登记条目，让调用方区分用户文件与可替换的损坏产物。
func unowned(root, name string) error {
	return fmt.Errorf("ENV_UNOWNED: 保留未登记的文件 %s，请先移出环境目录", filepath.Join(root, filepath.FromSlash(name)))
}

// checkOwnership 在替换或清理前核实已有路径的归属与类型。允许修复托管文件的内容，
// 禁止误删不属于环境的文件。
func checkOwnership(ctx context.Context, root, stage string, old, next envshim.Metadata) error {
	var files map[string]ownedFile
	var err error
	switch {
	case old.Generation != "":
		files, err = knownFiles(root, old)
	case stage != "":
		if _, err := os.Lstat(filepath.Join(root, inventoryPath)); !errors.Is(err, os.ErrNotExist) {
			return unowned(root, inventoryPath)
		}
		// 旧环境没有完整的归属清单，迁移时只认可新暂存区能够重建的路径，其他内容一律保留。
		files, err = knownFiles(stage, next)
	default:
		return fmt.Errorf("ENV_UNOWNED: 旧环境缺少文件归属清单，请先用 kaede venv 迁移或备份 %s", root)
	}
	if err != nil {
		return err
	}
	// 删除整个环境时还需核对根目录中的额外条目，更新时则仅涉及要切换的托管路径。
	if stage == "" {
		entries, err := os.ReadDir(root)
		if err != nil {
			return err
		}
		for _, d := range entries {
			if old.Kind == "ephemeral" && (d.Name() == ".cpx-state" && d.IsDir() || slices.Contains(standaloneFiles, d.Name()) && d.Type().IsRegular()) {
				continue
			}
			if n := d.Name(); n != leaseFile && n != envshim.MetadataFile && !slices.Contains(managed, n) {
				return unowned(root, n)
			}
		}
	}
	return walkManaged(ctx, root, func(name string, d fs.DirEntry) error {
		f, ok := files[name]
		if !ok || f.Dir != d.IsDir() || (d.Type()&os.ModeSymlink != 0) != (f.Link != "") {
			return unowned(root, name)
		}
		return nil
	})
}
