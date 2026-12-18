package platform

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// 会话目录记录预期的容器显示名，系统映射表记录实际的容器配置。
// 回收中断的会话时需要核对两处身份。
const (
	windowsToolProfileReceipt  = "profile"
	windowsToolProfileMappings = `Software\Classes\Local Settings\Software\Microsoft\Windows\CurrentVersion\AppContainer\Mappings\`
)

// 延迟加载 AppContainer 配置管理接口，
// 使创建、删除和按名称推导 SID 的操作能分别检查系统支持情况。
var (
	userenv           = windows.NewLazySystemDLL("userenv.dll")
	createToolProfile = userenv.NewProc("CreateAppContainerProfile")
	deleteToolProfile = userenv.NewProc("DeleteAppContainerProfile")
	deriveToolProfile = userenv.NewProc("DeriveAppContainerSidFromAppContainerName")
)

// windowsToolProfileDisplay 构造创建与恢复流程共用的显示名，
// 供恢复时核对系统中注册的容器身份。
func windowsToolProfileDisplay(name string) string { return "cpx tool sandbox " + name }

// createWindowsToolProfile 先保存本次会话预期的显示名，
// 再创建无额外能力的 AppContainer 配置。成功返回的 SID 由会话负责释放。
func createWindowsToolProfile(session, name string) (*windows.SID, error) {
	if err := createToolProfile.Find(); err != nil {
		return nil, err
	}
	if err := deleteToolProfile.Find(); err != nil {
		return nil, err
	}
	name16, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	display := windowsToolProfileDisplay(name)
	display16, err := windows.UTF16PtrFromString(display)
	if err != nil {
		return nil, err
	}
	receipt := filepath.Join(session, windowsToolProfileReceipt)
	if err := WriteFile(receipt, []byte(display), 0o600); err != nil {
		return nil, err
	}
	var sid *windows.SID
	status, _, _ := createToolProfile.Call(uintptr(unsafe.Pointer(name16)), uintptr(unsafe.Pointer(display16)),
		uintptr(unsafe.Pointer(display16)), 0, 0, uintptr(unsafe.Pointer(&sid)))
	runtime.KeepAlive(name16)
	runtime.KeepAlive(display16)
	if err := appContainerResult(status); err != nil {
		// 创建失败不能证明同名配置属于本次会话。撤销恢复记录，以免后续清理误删已有配置。
		return nil, errors.Join(err, Remove(receipt))
	}
	return sid, nil
}

// recoverWindowsToolProfile 将恢复记录与会话名、派生的 SID 及系统登记的信息交叉核对。
// 配置已经消失时只移除记录，身份不符时拒绝删除。
func recoverWindowsToolProfile(root *os.Root, session string) error {
	name := filepath.Base(session)
	expected := windowsToolProfileDisplay(name)
	display, err := readWindowsToolReceipt(root, windowsToolProfileReceipt, int64(len(expected)))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || display != expected {
		return errors.Join(err, fmt.Errorf("unverifiable Windows tool profile receipt in %s", session))
	}
	if err := deriveToolProfile.Find(); err != nil {
		return err
	}
	if err := deleteToolProfile.Find(); err != nil {
		return err
	}
	name16, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	var sid *windows.SID
	status, _, _ := deriveToolProfile.Call(uintptr(unsafe.Pointer(name16)), uintptr(unsafe.Pointer(&sid)))
	runtime.KeepAlive(name16)
	if err := appContainerResult(status); err != nil {
		return err
	}
	defer windows.FreeSid(sid)
	// 仅查询当前用户的 AppContainer 映射。实际注册名和显示名都要与本次会话匹配，
	// 才能删除 Windows 中的配置。
	key, err := registry.OpenKey(registry.CURRENT_USER, windowsToolProfileMappings+sid.String(), registry.QUERY_VALUE)
	if errors.Is(err, os.ErrNotExist) {
		return root.Remove(windowsToolProfileReceipt)
	}
	if err != nil {
		return err
	}
	moniker, _, monikerErr := key.GetStringValue("Moniker")
	registeredDisplay, _, displayErr := key.GetStringValue("DisplayName")
	if err := errors.Join(monikerErr, displayErr, key.Close()); err != nil {
		return err
	}
	if moniker != name || registeredDisplay != expected {
		return fmt.Errorf("unverifiable registered Windows tool profile %s", name)
	}
	status, _, _ = deleteToolProfile.Call(uintptr(unsafe.Pointer(name16)))
	runtime.KeepAlive(name16)
	if err := appContainerResult(status); err != nil {
		return err
	}
	return root.Remove(windowsToolProfileReceipt)
}
