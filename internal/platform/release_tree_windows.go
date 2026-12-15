package platform

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// CreateReleaseDirectory is exclusively for files from a verified public
// release. Grant AppContainers read/execute on that tree at creation, never
// on a user's existing installation, cache parent or project. Keep the
// default medium integrity label and protect the DACL from parent changes.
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
		// A filesystem without ACL support can still use per-session staging.
		if err == windows.ERROR_NOT_SUPPORTED || err == windows.ERROR_INVALID_FUNCTION {
			return os.Mkdir(path, 0o700)
		}
		return err
	}
	return nil
}

// LinkReleaseTree maps a leased, authenticated toolchain into this session.
// A legacy or unrecognised installation falls back to an isolated copy.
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
