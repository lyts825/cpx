package platform

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// windowsToolDriveReceipt 记录盘符和登录身份，使异常退出后的清理能够核实映射归属。
const windowsToolDriveReceipt = "drive"

// 临时盘符映射与登录会话关联。使用系统提供的设备映射和登录查询接口，
// 查询返回的缓冲区由对应的 LSA 接口释放。
var (
	defineToolDevice = windows.NewLazySystemDLL("kernel32.dll").NewProc("DefineDosDeviceW")
	toolLogonAPI     = windows.NewLazySystemDLL("secur32.dll")
	getToolLogon     = toolLogonAPI.NewProc("LsaGetLogonSessionData")
	freeToolLogon    = toolLogonAPI.NewProc("LsaFreeReturnBuffer")
)

// windowsToolLogon 从当前令牌统计信息中取出认证标识，按固定宽度编码。
// 相同用户的不同登录会话可能对应不同的设备命名空间。
func windowsToolLogon() (string, error) {
	// 只读取 TOKEN_STATISTICS 起始的两个 LUID，末尾保留接收其余字段所需的空间。
	type statistics struct {
		token, authentication windows.LUID
		remaining             [112]byte
	}
	var data statistics
	var size uint32
	if err := windows.GetTokenInformation(windows.GetCurrentProcessToken(), windows.TokenStatistics,
		(*byte)(unsafe.Pointer(&data)), uint32(unsafe.Sizeof(data)), &size); err != nil {
		return "", err
	}
	return fmt.Sprintf("%08x%08x", uint32(data.authentication.HighPart), data.authentication.LowPart), nil
}

// lockWindowsToolDrive 用当前用户 SID 和盘符命名本地互斥对象，只有首次创建者取得保留权，
// 其他会话可继续尝试下一个盘符。
func lockWindowsToolDrive(letter string, owner *windows.SID) (windows.Handle, bool, error) {
	name, _ := windows.UTF16PtrFromString(`Local\cpx-tool-drive-` + owner.String() + "-" + letter)
	h, err := windows.CreateMutex(nil, false, name)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return 0, false, windows.CloseHandle(h)
	}
	return h, err == nil, err
}

// queryWindowsToolDrive 读取 DOS 设备当前指向的目标。未定义的设备返回空串，
// 查询失败不能当作空闲。
func queryWindowsToolDrive(device *uint16) (string, error) {
	buffer := make([]uint16, 32768)
	length, _, err := queryToolDevice.Call(uintptr(unsafe.Pointer(device)), uintptr(unsafe.Pointer(&buffer[0])), uintptr(len(buffer)))
	if length == 0 {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return "", nil
		}
		return "", err
	}
	return windows.UTF16ToString(buffer[:length]), nil
}

// mapWindowsToolStage 从 Z 到 D 依次预留并检查本地盘符，映射到本次暂存目录。
// 返回的回调只释放互斥句柄，实际映射由会话恢复逻辑核对后撤销。
func mapWindowsToolStage(ctx context.Context, session string, owner *windows.SID) (string, func() error, error) {
	if err := defineToolDevice.Find(); err != nil {
		return "", nil, err
	}
	if err := queryToolDevice.Find(); err != nil {
		return "", nil, err
	}
	logon, err := windowsToolLogon()
	if err != nil {
		return "", nil, err
	}
	target, err := windows.UTF16PtrFromString(`\??\` + filepath.Join(session, windowsToolStage))
	if err != nil {
		return "", nil, err
	}
	for letter := 'Z'; letter >= 'D'; letter-- {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		lock, acquired, err := lockWindowsToolDrive(string(letter), owner)
		if err != nil {
			return "", nil, err
		}
		if !acquired {
			continue
		}
		name := string(letter) + ":"
		device, _ := windows.UTF16PtrFromString(name)
		current, err := queryWindowsToolDrive(device)
		if err != nil || current != "" {
			_ = windows.CloseHandle(lock)
			continue
		}
		// 先写恢复记录再创建映射。若在两步之间中断，恢复时仍会核对当前映射，不会仅凭盘符删除设备。
		if err := WriteFile(filepath.Join(session, windowsToolDriveReceipt), []byte(string(letter)+" "+logon+"\n"), 0o600); err != nil {
			return "", nil, errors.Join(err, windows.CloseHandle(lock))
		}
		const rawTarget, silent = 1, 8
		defined, _, defineErr := defineToolDevice.Call(rawTarget|silent, uintptr(unsafe.Pointer(device)), uintptr(unsafe.Pointer(target)))
		if defined == 0 {
			_ = windows.CloseHandle(lock)
			if errors.Is(defineErr, windows.ERROR_ALREADY_EXISTS) {
				continue
			}
			return "", nil, defineErr
		}
		return name + `\`, func() error { return windows.CloseHandle(lock) }, nil
	}
	return "", nil, errors.New("no unused local drive letter")
}

// recoverWindowsToolDrive 核对恢复记录、登录身份和当前设备目标。
// 只有仍指向本会话暂存目录的映射才可删除，已改指其他位置的盘符保持不动。
func recoverWindowsToolDrive(root *os.Root, session string, owner *windows.SID) error {
	contents, err := readWindowsToolReceipt(root, windowsToolDriveReceipt, 19)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(contents) != 19 || contents[0] < 'D' || contents[0] > 'Z' || contents[1] != ' ' || contents[18] != '\n' ||
		strings.ContainsFunc(contents[2:18], func(c rune) bool { return (c < '0' || c > '9') && (c < 'a' || c > 'f') }) {
		return fmt.Errorf("invalid cpx work-drive receipt in %s", session)
	}
	logon, err := windowsToolLogon()
	if err != nil {
		return err
	}
	if contents[2:18] != logon {
		// DOS 设备映射属于原认证标识的本地命名空间。如果原登录已经结束，
		// Windows 已销毁其命名空间，只需移除恢复记录。
		ended, err := windowsToolLogonEnded(contents[2:18])
		if err != nil || !ended {
			return errors.Join(err, fmt.Errorf("work drive belongs to a different Windows logon session"))
		}
		return root.Remove(windowsToolDriveReceipt)
	}
	if err := defineToolDevice.Find(); err != nil {
		return err
	}
	if err := queryToolDevice.Find(); err != nil {
		return err
	}
	letter := contents[:1]
	lock, acquired, err := lockWindowsToolDrive(letter, owner)
	if err != nil || !acquired {
		return errors.Join(err, fmt.Errorf("cpx work drive %s is in use", letter))
	}
	defer windows.CloseHandle(lock)
	device, _ := windows.UTF16PtrFromString(letter + ":")
	current, err := queryWindowsToolDrive(device)
	if err != nil {
		return err
	}
	expected := `\??\` + filepath.Join(session, windowsToolStage)
	if current == expected {
		target, err := windows.UTF16PtrFromString(expected)
		if err != nil {
			return err
		}
		const rawTarget, remove, exact, silent = 1, 2, 4, 8
		removed, _, err := defineToolDevice.Call(rawTarget|remove|exact|silent, uintptr(unsafe.Pointer(device)), uintptr(unsafe.Pointer(target)))
		if removed == 0 && !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return err
		}
	}
	return root.Remove(windowsToolDriveReceipt)
}

// windowsToolLogonEnded 按认证标识查询登录会话。
// 只有系统明确报告会话不存在时才视为已结束，查询错误原样返回。
func windowsToolLogonEnded(id string) (bool, error) {
	value, err := strconv.ParseUint(id, 16, 64)
	if err != nil {
		return false, err
	}
	if err := getToolLogon.Find(); err != nil {
		return false, err
	}
	if err := freeToolLogon.Find(); err != nil {
		return false, err
	}
	logon := windows.LUID{HighPart: int32(value >> 32), LowPart: uint32(value)}
	var data unsafe.Pointer
	status, _, _ := getToolLogon.Call(uintptr(unsafe.Pointer(&logon)), uintptr(unsafe.Pointer(&data)))
	if data != nil {
		freeToolLogon.Call(uintptr(data))
	}
	switch nt := windows.NTStatus(status); nt {
	case windows.STATUS_NO_SUCH_LOGON_SESSION:
		return true, nil
	case 0:
		return false, nil
	default:
		return false, nt
	}
}
