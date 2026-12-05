package platform

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	windowsToolPrefix  = "cpx-tool-"
	windowsToolReceipt = "owner"
	windowsToolStage   = "stage"
)

var getWindowsToolACE = windows.NewLazySystemDLL("advapi32.dll").NewProc("GetAce")

func openWindowsToolSession(ctx context.Context, name string, owner *windows.SID) (string, func() error, error) {
	local, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	if err != nil {
		return "", nil, err
	}
	local, err = CanonicalPath(local)
	if err != nil {
		return "", nil, err
	}
	if volume := filepath.VolumeName(local); len(volume) != 2 || volume[1] != ':' {
		return "", nil, fmt.Errorf("Windows tool sessions require a local profile path: %s", local)
	}
	base := filepath.Join(local, "cpx-tool-sessions")
	if err := mkdirPrivateWindowsToolDir(base, owner); err != nil && !errors.Is(err, os.ErrExist) {
		return "", nil, err
	}
	pin, err := openOwnedWindowsToolDir(base, owner, true)
	if err != nil {
		return "", nil, err
	}
	defer windows.CloseHandle(pin)
	entries, err := os.ReadDir(base)
	if err != nil {
		return "", nil, err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		if entry.IsDir() && validWindowsToolSessionName(entry.Name()) {
			// A sharing error or unverifiable receipt leaves the old session
			// intact. A later command can retry without blocking this new one.
			_ = recoverWindowsToolSession(filepath.Join(base, entry.Name()), owner)
		}
	}
	return beginWindowsToolSession(base, name, owner)
}

func beginWindowsToolSession(base, name string, owner *windows.SID) (string, func() error, error) {
	session := filepath.Join(base, name)
	if err := mkdirPrivateWindowsToolDir(session, owner); err != nil {
		return "", nil, err
	}
	release, acquired, err := TryDirectoryLease(session)
	if err != nil || !acquired {
		return "", nil, errors.Join(err, fmt.Errorf("cannot lease new tool session %s", session))
	}
	if err := WriteFile(filepath.Join(session, windowsToolReceipt), windowsToolReceiptBytes(name, owner), 0o600); err != nil {
		return "", nil, errors.Join(err, release())
	}
	return session, release, nil
}

func validWindowsToolSessionName(name string) bool {
	random, ok := strings.CutPrefix(name, windowsToolPrefix)
	return ok && len(random) == 26 && !strings.ContainsFunc(random, func(c rune) bool {
		return (c < 'a' || c > 'z') && (c < '2' || c > '7')
	})
}

func windowsToolReceiptBytes(name string, owner *windows.SID) []byte {
	return []byte("cpx-windows-tool-session-v1\n" + owner.String() + "\n" + name + "\n")
}

func recoverWindowsToolSession(session string, owner *windows.SID) error {
	if !validWindowsToolSessionName(filepath.Base(session)) {
		return fmt.Errorf("unexpected Windows tool session name: %q", session)
	}
	pin, err := openOwnedWindowsToolDir(session, owner, true)
	if err != nil {
		return err
	}
	release, acquired, err := TryDirectoryLease(session)
	if err != nil || !acquired {
		return errors.Join(err, windows.CloseHandle(pin))
	}
	return errors.Join(removePinnedWindowsToolSession(session, owner, pin), release())
}

func removeWindowsToolSession(session string, owner *windows.SID) error {
	if !validWindowsToolSessionName(filepath.Base(session)) {
		return fmt.Errorf("unexpected Windows tool session name: %q", session)
	}
	pin, err := openOwnedWindowsToolDir(session, owner, true)
	if err != nil {
		return err
	}
	return removePinnedWindowsToolSession(session, owner, pin)
}

func removePinnedWindowsToolSession(session string, owner *windows.SID, pin windows.Handle) error {
	err := clearWindowsToolSession(session, owner)
	if err = errors.Join(err, windows.CloseHandle(pin)); err != nil {
		return err
	}
	return Remove(session)
}

func clearWindowsToolSession(session string, owner *windows.SID) error {
	root, err := os.OpenRoot(session)
	if err != nil {
		return err
	}
	defer root.Close()
	expected := string(windowsToolReceiptBytes(filepath.Base(session), owner))
	data, err := readWindowsToolReceipt(root, windowsToolReceipt, int64(len(expected)))
	if err != nil || data != expected {
		return fmt.Errorf("unverifiable Windows tool session receipt in %s", session)
	}
	if err := recoverWindowsToolDrive(root, session, owner); err != nil {
		return err
	}
	if err := recoverWindowsToolProfile(root, session); err != nil {
		return err
	}
	stage := filepath.Join(session, windowsToolStage)
	stageHandle, err := openOwnedWindowsToolDir(stage, owner, false)
	if err == nil {
		if err := windows.CloseHandle(stageHandle); err != nil {
			return err
		}
		if err := retryFileOperation(func() error { return root.RemoveAll(windowsToolStage) }); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return root.Remove(windowsToolReceipt)
}

func readWindowsToolReceipt(root *os.Root, name string, size int64) (string, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() != size {
		return "", fmt.Errorf("invalid Windows tool receipt %s", name)
	}
	data, err := root.ReadFile(name)
	return string(data), err
}

func mkdirPrivateWindowsToolDir(path string, owner *windows.SID) error {
	desc, err := windows.SecurityDescriptorFromString(fmt.Sprintf("O:%sD:P(A;OICI;GA;;;SY)(A;OICI;GA;;;%s)", owner, owner))
	if err != nil {
		return err
	}
	attrs := windows.SecurityAttributes{SecurityDescriptor: desc}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	name, err := windowsPath(path)
	if err != nil {
		return err
	}
	return windows.CreateDirectory(name, &attrs)
}

func openOwnedWindowsToolDir(path string, owner *windows.SID, private bool) (windows.Handle, error) {
	name, err := windowsPath(path)
	if err != nil {
		return 0, err
	}
	h, err := windows.CreateFile(name, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return 0, err
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err == nil &&
		info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 && info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 &&
		windowsToolDirOwner(h, owner, private) {
		return h, nil
	}
	_ = windows.CloseHandle(h)
	return 0, fmt.Errorf("unverifiable Windows tool directory ownership: %s", path)
}

func windowsToolDirOwner(h windows.Handle, owner *windows.SID, private bool) bool {
	desc, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	actual, _, err := desc.Owner()
	if err != nil || !actual.Equals(owner) {
		return false
	}
	if !private {
		return true
	}
	control, _, err := desc.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		return false
	}
	acl, _, err := desc.DACL()
	if err != nil || acl == nil || acl.AceCount != 2 || getWindowsToolACE.Find() != nil {
		return false
	}
	type allowedACE struct {
		kind, flags byte
		size        uint16
		mask, sid   uint32
	}
	for i := uint16(0); i < acl.AceCount; i++ {
		var ace *allowedACE
		ok, _, _ := getWindowsToolACE.Call(uintptr(unsafe.Pointer(acl)), uintptr(i), uintptr(unsafe.Pointer(&ace)))
		if ok == 0 || ace == nil || ace.kind != 0 {
			return false
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.sid))
		if !sid.Equals(owner) && !sid.IsWellKnown(windows.WinLocalSystemSid) {
			return false
		}
	}
	return true
}
