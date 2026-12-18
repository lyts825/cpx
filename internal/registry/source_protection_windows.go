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

// sourcePermissions 保存当前与旧版的封存权限，以及临时可写和可删除状态所用的安全描述符。
// 另存权限条目文本供读取时核对。
type sourcePermissions struct {
	sealed, legacy, writable, removable *windows.SECURITY_DESCRIPTOR
	sealedACEs, legacyACEs              string
}

// sourceACLs 根据当前用户 SID 生成并复用源码缓存权限模板，同时保留识别旧版缓存所需的模板。
var sourceACLs = sync.OnceValues(func() (sourcePermissions, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return sourcePermissions{}, err
	}
	sid := user.User.Sid.String()
	// 为缓存用户保留删除条目和写入属性的权限，方便资源管理器及 PowerShell 的 -Force 操作。
	// 目录仍禁止新建文件、新建子目录及通过父目录删除子项。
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

// sourceObjectPath 将绝对路径转换为 Windows 扩展长度路径，区分本地路径和 UNC 路径，
// 并保留已有的扩展前缀。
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

// setSourceProtection 在打开的非重解析点句柄上切换受保护的 DACL。
// 解除封存时还要恢复所有者写入属性。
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
		// 通过 DACL 限制写入。额外设置 DOS 只读位会妨碍资源管理器删除本来允许删除的文件。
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

// verifySourceProtection 检查条目是否符合支持的任一代只读保护规则，
// 不要求调用方区分规则版本。
func verifySourceProtection(path string, mode fs.FileMode) error {
	_, err := sourceProtectionVersion(path, mode)
	return err
}

// sourceProtectionVersion 读取路径对应的安全描述符，与 DOS 只读状态一起判定封存版本。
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

// sourceProtectionDescriptor 同时比对 DACL 保护位、访问控制条目与只读属性，
// 只有三者组合符合对应版本才接受。
func sourceProtectionDescriptor(path string, actual *windows.SECURITY_DESCRIPTOR, readOnly bool) (legacy bool, err error) {
	permissions, err := sourceACLs()
	if err != nil {
		return false, err
	}
	control, _, err := actual.Control()
	if err != nil {
		return false, err
	}
	// Windows 应用 DACL 时可能附加自动继承的记录标志。只比较保护位和实际权限条目，
	// 忽略这类记账差异。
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

// verifySourceEnvelope 先从 tree 目录识别保护版本。新布局还需检查对象根和 tree.json，
// 避免新旧权限混用。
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
	// 新版同时保护外层目录和清单，防止通过普通重命名替换其中的 tree 或 tree.json。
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

// openEntry 相对父句柄打开并保留指定类型的文件或目录，先检查属性并拒绝重解析点和设备，
// 再加入待释放集合。
func (p *sourcePins) openEntry(parent windows.Handle, name string, directory bool) (*os.File, uint32, error) {
	// 允许编译器读文件，但禁止并发删除和替换。若已有可删除句柄处于打开状态，
	// 则本次保护申请会失败。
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

// verifyPinnedEntry 直接读取已固定对象的 DACL，避免按名称重新查找时验证到另一个条目。
func verifyPinnedEntry(file *os.File, attributes uint32) (legacy bool, err error) {
	actual, err := windows.GetSecurityInfo(windows.Handle(file.Fd()), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	return sourceProtectionDescriptor(file.Name(), actual, attributes&windows.FILE_ATTRIBUTE_READONLY != 0)
}

// openTree 依次固定对象根、源码目录和清单，再按布局版本验证保护属性。
// 返回清单字节及可继续遍历的源码目录句柄。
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

// scanTree 从已固定的父目录句柄递归打开子项，逐一校验权限和文件内容。扫描结束后保留句柄，
// 直至构建方统一释放。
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
			// 只暴露 Read 接口以复用整次扫描的缓冲区，
			// 避免 io.CopyBuffer 为每个文件改走 os.File.WriteTo 路径。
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
