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

const windowsToolDriveReceipt = "drive"

var (
	defineToolDevice = windows.NewLazySystemDLL("kernel32.dll").NewProc("DefineDosDeviceW")
	toolLogonAPI     = windows.NewLazySystemDLL("secur32.dll")
	getToolLogon     = toolLogonAPI.NewProc("LsaGetLogonSessionData")
	freeToolLogon    = toolLogonAPI.NewProc("LsaFreeReturnBuffer")
)

func windowsToolLogon() (string, error) {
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

func lockWindowsToolDrive(letter string, owner *windows.SID) (windows.Handle, bool, error) {
	name, _ := windows.UTF16PtrFromString(`Local\cpx-tool-drive-` + owner.String() + "-" + letter)
	h, err := windows.CreateMutex(nil, false, name)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return 0, false, windows.CloseHandle(h)
	}
	return h, err == nil, err
}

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
		// DOS device mappings are local to the originating authentication ID.
		// When that logon is gone, Windows has already destroyed its namespace.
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
