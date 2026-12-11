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

const (
	windowsToolProfileReceipt  = "profile"
	windowsToolProfileMappings = `Software\Classes\Local Settings\Software\Microsoft\Windows\CurrentVersion\AppContainer\Mappings\`
)

var (
	userenv           = windows.NewLazySystemDLL("userenv.dll")
	createToolProfile = userenv.NewProc("CreateAppContainerProfile")
	deleteToolProfile = userenv.NewProc("DeleteAppContainerProfile")
	deriveToolProfile = userenv.NewProc("DeriveAppContainerSidFromAppContainerName")
)

func windowsToolProfileDisplay(name string) string { return "cpx tool sandbox " + name }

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
		// A failed creation does not authorize deletion of an existing profile.
		return nil, errors.Join(err, Remove(receipt))
	}
	return sid, nil
}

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
	// Inspect only the current user's AppContainer mapping and require the
	// expected cpx display name before deleting the profile registered by Windows.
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
