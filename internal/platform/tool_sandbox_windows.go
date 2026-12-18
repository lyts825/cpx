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

// queryToolDevice 查询盘符对应的实际设备路径，
// 供工作盘分配和清理时判断映射是否已被占用或更换。
var queryToolDevice = windows.NewLazySystemDLL("kernel32.dll").NewProc("QueryDosDeviceW")

// WindowsToolSandbox 管理一次本地 AppContainer 会话和临时工作盘。宿主通过 Root 暂存文件，
// 子进程通过映射后的 Drive 访问相同内容。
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

// OpenWindowsToolSandbox 为当前用户创建独立的暂存目录、不带额外能力的 AppContainer 和临时工作盘。
// 无需更改工程目录的 ACL 或防火墙，初始化中途失败会释放已经取得的资源。
func OpenWindowsToolSandbox(ctx context.Context) (_ *WindowsToolSandbox, resultErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, toolSandboxUnavailable("identify Windows user", err)
	}
	// 工作盘映射依赖用户本地的设备命名空间，不能用 LocalSystem 身份建立会话。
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

// MkdirReadOnly 创建工具只能读取和执行的直接子目录，宿主用户仍能在其中填充暂存文件。
func (s *WindowsToolSandbox) MkdirReadOnly(path string) error { return s.mkdirChild(path, false) }

// MkdirWritable 为编译器生成的状态创建一个可由工具写入的直接子目录。
func (s *WindowsToolSandbox) MkdirWritable(path string) error { return s.mkdirChild(path, true) }

// mkdirChild 只允许在活动会话根下创建直接子目录，防止把沙箱专用权限施加到外部路径。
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

// mkdir 在创建目录时设置受保护且可继承的访问控制表与低完整性标签，
// 按用途为本会话的容器授予读取执行权或完全访问权。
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

// Close 先取消运行中的工具，再回收盘符、容器配置与暂存目录，重复关闭不会再次释放资源。
func (s *WindowsToolSandbox) Close() error {
	// 运行中的命令持有读锁。先发出取消信号再等待写锁，避免清理和等待命令结束相互阻塞。
	s.cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	var result error
	if s.unmap != nil {
		// 先释放盘符预留句柄，随后会话清理才能重新取得互斥对象并核对实际映射。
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

// appContainerResult 将 Windows 配置接口返回值按 32 位 HRESULT 显示，零值表示调用成功。
func appContainerResult(status uintptr) error {
	if uint32(status) == 0 {
		return nil
	}
	return fmt.Errorf("HRESULT 0x%08x", uint32(status))
}

// toolSandboxUnavailable 保留失败操作和底层原因，统一向上层报告离线执行环境不可用。
func toolSandboxUnavailable(operation string, err error) error {
	return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: %s: %w", operation, err)
}
