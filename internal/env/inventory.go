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

	"cpx/internal/envshim"
)

const inventoryPath = "share/cpx/files.json"

type ownedFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256,omitempty"`
	Size   int64  `json:"size,omitempty"`
	Mode   uint32 `json:"mode,omitempty"`
	Dir    bool   `json:"directory,omitempty"`
	Link   string `json:"symlink,omitempty"`
}
type inventory struct {
	Format     int         `json:"format"`
	Generation string      `json:"generation"`
	Files      []ownedFile `json:"files"`
}

func validRelative(name string) bool {
	return name != "." && filepath.IsLocal(filepath.FromSlash(name)) && !strings.ContainsAny(name, "\\:\x00") && path.Clean(name) == name
}

func sortFiles(files []ownedFile) {
	slices.SortFunc(files, func(a, b ownedFile) int { return cmp.Compare(a.Path, b.Path) })
}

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

// Walk the managed slots only. The editable state of a standalone environment,
// lock files and external project files are intentionally outside the inventory.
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

// Verify checks the complete visible tree. A damaged owned file can be
// replaced by repair. An unowned file must never be overwritten or deleted.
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

func unowned(root, name string) error {
	return fmt.Errorf("ENV_UNOWNED: 保留未登记的文件 %s，请先移出环境目录", filepath.Join(root, filepath.FromSlash(name)))
}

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
		// A legacy installation has no full inventory. Only migrate paths
		// reproduced by the staged environment. Keep everything else.
		files, err = knownFiles(stage, next)
	default:
		return fmt.Errorf("ENV_UNOWNED: 旧环境缺少文件归属清单，请先用 cpx venv 迁移或备份 %s", root)
	}
	if err != nil {
		return err
	}
	if stage == "" {
		entries, err := os.ReadDir(root)
		if err != nil {
			return err
		}
		for _, d := range entries {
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
