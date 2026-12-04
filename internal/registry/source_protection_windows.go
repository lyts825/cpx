package registry

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/windows"
)

type sourcePermissions struct {
	sealed, legacy, writable, removable *windows.SECURITY_DESCRIPTOR
	sealedACEs, legacyACEs              string
}

var sourceACLs = sync.OnceValues(func() (sourcePermissions, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return sourcePermissions{}, err
	}
	sid := user.User.Sid.String()
	// Give the cache account DELETE on the entry and WRITE_ATTRIBUTES for
	// the Windows shell and PowerShell's -Force. The directory ACLs still
	// exclude FILE_ADD_FILE, FILE_ADD_SUBDIRECTORY and FILE_DELETE_CHILD.
	sealed, err := windows.SecurityDescriptorFromString("D:P(A;;0x1301a9;;;" + sid + ")(A;;0x1200a9;;;SY)")
	if err != nil {
		return sourcePermissions{}, err
	}
	legacy, err := windows.SecurityDescriptorFromString("D:P(A;;0x1200a9;;;" + sid + ")(A;;0x1200a9;;;SY)")
	if err != nil {
		return sourcePermissions{}, err
	}
	writable, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + sid + ")(A;;FA;;;SY)")
	if err != nil {
		return sourcePermissions{}, err
	}
	removable, err := windows.SecurityDescriptorFromString("D:P(A;;0x1301e9;;;" + sid + ")(A;;0x1200a9;;;SY)")
	_, sealedACEs, _ := strings.Cut(sealed.String(), "(")
	_, legacyACEs, _ := strings.Cut(legacy.String(), "(")
	return sourcePermissions{
		sealed: sealed, legacy: legacy, writable: writable, removable: removable,
		sealedACEs: sealedACEs, legacyACEs: legacyACEs,
	}, err
})

func sourceObjectPath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil || strings.HasPrefix(path, `\\?\`) {
		return path, err
	}
	if strings.HasPrefix(path, `\\`) {
		return `\\?\UNC\` + path[2:], nil
	}
	return `\\?\` + path, nil
}

func setSourceProtection(path string, mode fs.FileMode, seal bool) error {
	permissions, err := sourceACLs()
	if err != nil {
		return err
	}
	handle, err := openWindowsCacheEntry(0, path, windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("unexpected reparse point at %q", path)
	}
	descriptor := permissions.writable
	if seal {
		// Use the DACL for write protection. A DOS read-only bit would still
		// prevent the Windows shell from deleting an otherwise deletable file.
		descriptor = permissions.sealed
	}
	if err := windows.SetKernelObjectSecurity(handle,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, descriptor); err != nil {
		return err
	}
	if !seal {
		return os.Chmod(path, protectedSourceMode(mode)|0o200)
	}
	return nil
}

func verifySourceProtection(path string, mode fs.FileMode) error {
	_, err := sourceProtectionVersion(path, mode)
	return err
}

func sourceProtectionVersion(path string, mode fs.FileMode) (legacy bool, err error) {
	name, err := sourceObjectPath(path)
	if err != nil {
		return false, err
	}
	actual, err := windows.GetNamedSecurityInfo(name, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	return sourceProtectionDescriptor(path, actual, mode.Perm()&0o222 == 0)
}

func sourceProtectionDescriptor(path string, actual *windows.SECURITY_DESCRIPTOR, readOnly bool) (legacy bool, err error) {
	permissions, err := sourceACLs()
	if err != nil {
		return false, err
	}
	control, _, err := actual.Control()
	if err != nil {
		return false, err
	}
	// Windows can set auto-inheritance bookkeeping flags when applying a DACL.
	// Compare the protected flag and ACEs, independent of those flags.
	_, actualACEs, haveACEs := strings.Cut(actual.String(), "(")
	if haveACEs && control&windows.SE_DACL_PROTECTED != 0 {
		if !readOnly && actualACEs == permissions.sealedACEs {
			return false, nil
		}
		if readOnly && actualACEs == permissions.legacyACEs {
			return true, nil
		}
	}
	return false, fmt.Errorf("source protection changed at %q", path)
}

func verifySourceEnvelope(dir string) error {
	tree := filepath.Join(dir, "tree")
	info, err := os.Lstat(tree)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("invalid source tree directory %q", tree)
	}
	legacy, err := sourceProtectionVersion(tree, info.Mode())
	if err != nil || legacy {
		return err
	}
	// New objects also protect their containing directory and manifest so a
	// normal rename cannot replace the tree or manifest inside the object.
	for _, name := range []string{dir, filepath.Join(dir, "tree.json")} {
		info, err := os.Lstat(name)
		if err != nil {
			return err
		}
		if name == dir && !info.IsDir() || name != dir && !info.Mode().IsRegular() {
			return fmt.Errorf("invalid source cache entry %q", name)
		}
		legacy, err := sourceProtectionVersion(name, info.Mode())
		if err != nil {
			return err
		}
		if legacy {
			return fmt.Errorf("source protection changed at %q", name)
		}
	}
	return nil
}

func (p *sourcePins) openEntry(parent windows.Handle, name string, directory bool) (*os.File, uint32, error) {
	// Deny deletion and replacement while permitting compiler readers. A
	// concurrently open delete handle prevents acquisition of this pin.
	const access = windows.FILE_READ_DATA | windows.FILE_READ_ATTRIBUTES | windows.READ_CONTROL
	handle, err := openWindowsEntry(parent, name, access, windows.FILE_SHARE_READ)
	if err != nil {
		return nil, 0, fmt.Errorf("hold verified source entry %q: %w", name, err)
	}
	var info windows.ByHandleFileInformation
	err = windows.GetFileInformationByHandle(handle, &info)
	attributes := info.FileAttributes
	if err == nil && (attributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DEVICE) != 0 ||
		(attributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != directory) {
		err = fmt.Errorf("unexpected source entry type at %q", name)
	}
	if err != nil {
		windows.CloseHandle(handle)
		return nil, 0, err
	}
	file := os.NewFile(uintptr(handle), name)
	p.files = append(p.files, file)
	return file, attributes, nil
}

func verifyPinnedEntry(file *os.File, attributes uint32) (legacy bool, err error) {
	actual, err := windows.GetSecurityInfo(windows.Handle(file.Fd()), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	return sourceProtectionDescriptor(file.Name(), actual, attributes&windows.FILE_ATTRIBUTE_READONLY != 0)
}

func (p *sourcePins) openTree(dir string) ([]byte, *os.File, error) {
	object, objectAttributes, err := p.openEntry(0, dir, true)
	if err != nil {
		return nil, nil, err
	}
	root, rootAttributes, err := p.openEntry(windows.Handle(object.Fd()), "tree", true)
	if err != nil {
		return nil, nil, err
	}
	legacy, err := verifyPinnedEntry(root, rootAttributes)
	if err != nil {
		return nil, nil, err
	}
	manifest, manifestAttributes, err := p.openEntry(windows.Handle(object.Fd()), "tree.json", false)
	if err != nil {
		return nil, nil, err
	}
	if !legacy {
		for _, entry := range []struct {
			file       *os.File
			attributes uint32
		}{{object, objectAttributes}, {manifest, manifestAttributes}} {
			old, err := verifyPinnedEntry(entry.file, entry.attributes)
			if err != nil {
				return nil, nil, err
			}
			if old {
				return nil, nil, fmt.Errorf("source protection changed at %q", entry.file.Name())
			}
		}
	}
	data, err := io.ReadAll(manifest)
	return data, root, err
}

func (p *sourcePins) scanTree(root *os.File) (tree, error) {
	actual := make(tree)
	names := make(map[string]string)
	hash := sha256.New()
	buffer := make([]byte, 32<<10)
	var visit func(*os.File, string) error
	visit = func(parent *os.File, prefix string) error {
		entries, err := parent.ReadDir(-1)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := path.Join(prefix, entry.Name())
			if err := checkPath(names, name); err != nil {
				return err
			}
			if !entry.IsDir() && !entry.Type().IsRegular() {
				return fmt.Errorf("unsupported tree entry: %s", name)
			}
			file, attributes, err := p.openEntry(windows.Handle(parent.Fd()), entry.Name(), entry.IsDir())
			if err != nil {
				return err
			}
			if _, err := verifyPinnedEntry(file, attributes); err != nil {
				return err
			}
			if entry.IsDir() {
				actual[name] = treeEntry{Kind: directoryEntry}
				if err := visit(file, name); err != nil {
					return err
				}
				continue
			}
			// Expose only Read so CopyBuffer reuses this tree's buffer instead
			// of dispatching to os.File.WriteTo for each source entry.
			if _, err := io.CopyBuffer(hash, struct{ io.Reader }{file}, buffer); err != nil {
				return err
			}
			actual[name] = treeEntry{Kind: fileEntry, SHA256: hex.EncodeToString(hash.Sum(nil))}
			hash.Reset()
		}
		return nil
	}
	return actual, visit(root, "")
}
