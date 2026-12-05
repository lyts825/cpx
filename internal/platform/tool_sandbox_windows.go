package platform

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var queryToolDevice = windows.NewLazySystemDLL("kernel32.dll").NewProc("QueryDosDeviceW")

// WindowsToolSandbox owns one local AppContainer and its temporary work drive.
// Root is for host-side staging; Drive is the corresponding child-side root.
type WindowsToolSandbox struct {
	Root, Drive string
	user, app   *windows.SID
	session     string
	lease       func() error
	unmap       func() error
	ctx         context.Context
	cancel      context.CancelFunc
	mu          sync.RWMutex
	closed      bool
}

// OpenWindowsToolSandbox creates private staging without touching project ACLs
// or the firewall. The sandbox has no AppContainer capabilities.
func OpenWindowsToolSandbox(ctx context.Context) (_ *WindowsToolSandbox, resultErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, toolSandboxUnavailable("identify Windows user", err)
	}
	if user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return nil, toolSandboxUnavailable("identify Windows user", errors.New("tool staging requires a local user drive namespace"))
	}
	name := windowsToolPrefix + strings.ToLower(rand.Text())
	sy := &WindowsToolSandbox{user: user.User.Sid}
	sy.ctx, sy.cancel = context.WithCancel(ctx)
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, sy.Close())
		}
	}()
	sy.session, sy.lease, err = openWindowsToolSession(ctx, name, sy.user)
	if err != nil {
		return nil, toolSandboxUnavailable("reserve Windows tool staging", err)
	}
	sy.app, err = createWindowsToolProfile(sy.session, name)
	if err != nil {
		return nil, toolSandboxUnavailable("create Windows AppContainer", err)
	}
	root := filepath.Join(sy.session, windowsToolStage)
	if err := sy.mkdir(root, false); err != nil {
		return nil, toolSandboxUnavailable("create private Windows tool staging", err)
	}
	sy.Root = root
	if err := sy.mkdir(filepath.Join(root, "work"), true); err != nil {
		return nil, toolSandboxUnavailable("create writable Windows tool staging", err)
	}
	sy.Drive, sy.unmap, err = mapWindowsToolStage(ctx, sy.session, sy.user)
	if err != nil {
		return nil, toolSandboxUnavailable("assign private Windows work drive", err)
	}
	return sy, nil
}

// MkdirReadOnly makes a direct child which the tool token can read and execute
// while the owning Windows user can populate its staging tree.
func (s *WindowsToolSandbox) MkdirReadOnly(path string) error { return s.mkdirChild(path, false) }

// MkdirWritable makes a direct child for compiler-generated state.
func (s *WindowsToolSandbox) MkdirWritable(path string) error { return s.mkdirChild(path, true) }

func (s *WindowsToolSandbox) mkdirChild(path string, writable bool) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if !filepath.IsAbs(path) || !strings.EqualFold(filepath.Dir(filepath.Clean(path)), s.Root) {
		return fmt.Errorf("Windows tool directory %q must be a direct child of the session root", path)
	}
	return s.mkdir(path, writable)
}

func (s *WindowsToolSandbox) mkdir(path string, writable bool) error {
	rights := "GRGX"
	if writable {
		rights = "GA"
	}
	desc, err := windows.SecurityDescriptorFromString(fmt.Sprintf("O:%sD:P(A;OICI;GA;;;SY)(A;OICI;GA;;;%s)(A;OICI;%s;;;%s)S:(ML;OICI;NW;;;LW)",
		s.user, s.user, rights, s.app))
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

// Close cancels any running tools before revoking the temporary drive and
// removing the profile and staging directory. It is safe to call twice.
func (s *WindowsToolSandbox) Close() error {
	s.cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	var result error
	if s.unmap != nil {
		result = s.unmap()
	}
	if s.session != "" {
		result = errors.Join(result, removeWindowsToolSession(s.session, s.user), s.lease())
	}
	if s.app != nil {
		result = errors.Join(result, windows.FreeSid(s.app))
	}
	return result
}

func appContainerResult(status uintptr) error {
	if uint32(status) == 0 {
		return nil
	}
	return fmt.Errorf("HRESULT 0x%08x", uint32(status))
}

func toolSandboxUnavailable(operation string, err error) error {
	return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: %s: %w", operation, err)
}
