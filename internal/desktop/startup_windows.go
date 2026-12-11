//go:build windows

package desktop

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var procMessageBoxW = user32.NewProc("MessageBoxW")

const trayWindowClass = "AutoNexus.Tray"
const openConsoleMessage = "AutoNexus.OpenConsole"

func registerMessage(name string) uint32 {
	msg, _, _ := procRegisterWindowMessageW.Call(uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(name))))
	return uint32(msg)
}

// 只发送无载荷打开通知，不操作 Edge 窗口。
func NotifyExistingConsole() bool {
	class := windows.StringToUTF16Ptr(trayWindowClass)
	hwnd, _, _ := procFindWindowW.Call(uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(class)))
	if hwnd == 0 {
		return false
	}
	msg := registerMessage(openConsoleMessage)
	if msg == 0 {
		return false
	}
	ok, _, _ := procPostMessageW.Call(hwnd, uintptr(msg), 0, 0)
	return ok != 0
}

const (
	mbOK            = 0x00000000
	mbIconError     = 0x00000010
	mbSetForeground = 0x00010000
)

// ShowStartupError displays startup failures even when the executable was
// built with the Windows GUI subsystem and has no visible console.
func ShowStartupError(title, message string) {
	titlePtr, titleErr := windows.UTF16PtrFromString(title)
	messagePtr, messageErr := windows.UTF16PtrFromString(message)
	if titleErr != nil || messageErr != nil {
		return
	}
	procMessageBoxW.Call(0, uintptr(unsafe.Pointer(messagePtr)), uintptr(unsafe.Pointer(titlePtr)), mbOK|mbIconError|mbSetForeground)
}
