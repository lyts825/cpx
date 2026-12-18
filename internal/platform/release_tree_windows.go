package platform

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// CreateReleaseDirectory 仅为已验证的公开发布文件创建新目录，
// 并在创建时授予 AppContainer 读取和执行权限。
// 保留默认中等完整性级别，保护 DACL 免受父目录变更影响。
// 此授权不能应用到用户现有安装、缓存父目录或项目。
func CreateReleaseDirectory(path string) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sid := user.User.Sid
	desc, err := windows.SecurityDescriptorFromString(fmt.Sprintf(
		"O:%sD:P(A;OICI;GA;;;SY)(A;OICI;GA;;;%s)(A;OICI;GRGX;;;AC)", sid, sid))
	if err != nil {
		return err
	}
	name, err := windowsPath(path)
	if err != nil {
		return err
	}
	attrs := windows.SecurityAttributes{SecurityDescriptor: desc}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	if err := windows.CreateDirectory(name, &attrs); err != nil {
		// 文件系统不支持 ACL 时仍可创建目录，后续由各会话分别暂存工具。
		if err == windows.ERROR_NOT_SUPPORTED || err == windows.ERROR_INVALID_FUNCTION {
			return os.Mkdir(path, 0o700)
		}
		return err
	}
	return nil
}

// LinkReleaseTree 将调用方已验证并持有租约的工具链映射到当前会话。
// 旧版安装或权限布局不符合预期时返回 false，由调用方改用隔离副本。
func (s *WindowsToolSandbox) LinkReleaseTree(target string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.ctx.Err() != nil || !filepath.IsAbs(target) || strings.HasPrefix(target, "\\\\") {
		return false
	}
	h, err := openOwnedWindowsToolDir(target, s.user, false)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	desc, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	control, _, err := desc.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		return false
	}
	acl, _, err := desc.DACL()
	if err != nil || acl == nil || acl.AceCount != 3 {
		return false
	}
	// 逐项检查三个可继承的允许条目，确认主体包含系统、当前用户及所有应用包，
	// 应用包只能读取和执行。
	var packages, system, owner bool
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, i, &ace) != nil || ace == nil ||
			ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE ||
			ace.Header.AceFlags != windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE {
			return false
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		switch {
		case sid.IsWellKnown(windows.WinBuiltinAnyPackageSid):
			packages = ace.Mask == windows.FILE_GENERIC_READ|windows.FILE_GENERIC_EXECUTE
		case sid.IsWellKnown(windows.WinLocalSystemSid):
			system = true
		case sid.Equals(s.user):
			owner = true
		}
	}
	return packages && system && owner && createDirectoryAlias(filepath.Join(s.Root, "tool"), target) == nil
}
