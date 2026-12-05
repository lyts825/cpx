package platform

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

// CreateProcessW can reject a long working directory even with a Win32
// extended path prefix. A temporary junction shortens the launch spelling
// without moving the directory or any of its contents.
func ShortProcessPath(path, root string) (string, func() error, error) {
	if pathLength(path) < maxProcessPath {
		return path, nil, nil
	}
	return aliasProcessPath(path, root)
}

const maxProcessPath = 248

func executableProcessPath(path, root string) (string, func() error, error) {
	if root != "" {
		// Windows can open paths in a mounted namespace even when the
		// junction's stored target is unavailable. LLVM tools can fail
		// when launched directly through that spelling.
		if _, err := filepath.EvalSymlinks(root); err != nil {
			if info, statErr := os.Stat(root); statErr == nil && info.IsDir() {
				return aliasProcessPath(path, root)
			}
		}
	}
	return ShortProcessPath(path, root)
}

func aliasProcessPath(path, root string) (string, func() error, error) {
	if root == "" {
		root = filepath.Dir(path)
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return "", nil, err
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) {
		return "", nil, fmt.Errorf("process path %q is outside alias root %q", path, root)
	}
	parent, err := shortProcessTemp(rel, maxProcessPath)
	if err != nil {
		if info, statErr := os.Stat(path); statErr == nil && info.IsDir() {
			// A very long final directory component needs an alias of its own.
			root, rel = path, "."
			parent, err = shortProcessTemp(rel, maxProcessPath)
		}
	}
	if err != nil {
		return "", nil, fmt.Errorf("cannot create a short process path for %s: %w", path, err)
	}
	alias := filepath.Join(parent, "d")
	if err := createDirectoryAlias(alias, root); err != nil {
		return "", nil, errors.Join(fmt.Errorf("alias process directory %s: %w", root, err), Remove(parent))
	}
	return filepath.Join(alias, rel), func() error {
		return errors.Join(Remove(alias), Remove(parent))
	}, nil
}

func shortProcessTemp(suffix string, limit int) (string, error) {
	temp := os.TempDir()
	// A sanitized caller may have no TEMP or profile variables. In that
	// case GetTempPath falls back to Windows itself, which is not writable.
	local, _ := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, windows.KF_FLAG_DEFAULT)
	profile, _ := windows.KnownFolderPath(windows.FOLDERID_Profile, windows.KF_FLAG_DEFAULT)
	system, _ := windows.GetWindowsDirectory()
	candidates := []string{temp}
	if local != "" {
		candidates = append(candidates, filepath.Join(local, "Temp"), local)
	}
	candidates = append(candidates, profile)
	var errs error
	for _, dir := range candidates {
		// MkdirTemp adds a decimal suffix of at most ten characters.
		if dir == "" || strings.EqualFold(filepath.Clean(dir), filepath.Clean(system)) ||
			pathLength(filepath.Join(dir, "cpx-1234567890", "d", suffix)) >= limit {
			continue
		}
		path, err := os.MkdirTemp(dir, "cpx-")
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil && pathLength(filepath.Join(resolved, "d", suffix)) < limit {
			return resolved, nil
		}
		errs = errors.Join(errs, err, Remove(path))
	}
	return "", errors.Join(errors.New("no writable short Windows temporary directory"), errs)
}

func pathLength(path string) int {
	return len(utf16.Encode([]rune(path)))
}

func createDirectoryAlias(alias, target string) error {
	// UNC targets require a directory symlink. NTFS junctions work with
	// local directories and require no symbolic-link privilege.
	if strings.HasPrefix(target, `\\?\UNC\`) {
		target = `\\` + target[len(`\\?\UNC\`):]
	} else {
		target = strings.TrimPrefix(target, `\\?\`)
	}
	name, err := windowsPath(alias)
	if err != nil {
		return err
	}
	if strings.HasPrefix(target, `\\`) {
		dest, err := windowsPath(target)
		if err != nil {
			return err
		}
		const allowUnprivilegedCreate = 0x2 // SYMBOLIC_LINK_FLAG_ALLOW_UNPRIVILEGED_CREATE
		return windows.CreateSymbolicLink(name, dest, windows.SYMBOLIC_LINK_FLAG_DIRECTORY|allowUnprivilegedCreate)
	}
	if err := os.Mkdir(alias, 0o700); err != nil {
		return err
	}
	if err := setDirectoryJunction(name, target); err != nil {
		return errors.Join(err, Remove(alias))
	}
	return nil
}

func setDirectoryJunction(name *uint16, target string) error {
	substitute, err := windows.UTF16FromString(`\??\` + target)
	if err != nil {
		return err
	}
	// REPARSE_DATA_BUFFER with an empty print name and a NUL-terminated
	// substitute name. Its path offsets are relative to PathBuffer.
	const headerSize = 16
	data := make([]byte, headerSize+2*len(substitute)+2)
	if len(data) > windows.MAXIMUM_REPARSE_DATA_BUFFER_SIZE {
		return fmt.Errorf("process directory is too long for a junction")
	}
	binary.LittleEndian.PutUint32(data[0:], windows.IO_REPARSE_TAG_MOUNT_POINT)
	binary.LittleEndian.PutUint16(data[4:], uint16(len(data)-8))
	binary.LittleEndian.PutUint16(data[10:], uint16(2*(len(substitute)-1)))
	binary.LittleEndian.PutUint16(data[12:], uint16(2*len(substitute)))
	for i, word := range substitute {
		binary.LittleEndian.PutUint16(data[headerSize+2*i:], word)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	var returned uint32
	err = windows.DeviceIoControl(h, windows.FSCTL_SET_REPARSE_POINT, &data[0], uint32(len(data)), nil, 0, &returned, nil)
	return errors.Join(err, windows.CloseHandle(h))
}
