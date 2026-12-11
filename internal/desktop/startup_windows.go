//go:build windows

package desktop

import (
	"log"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procMessageBoxW = user32.NewProc("MessageBoxW")
var procAllowSetForegroundWindow = user32.NewProc("AllowSetForegroundWindow")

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
	return notifyConsoleWindow(hwnd)
}

func notifyConsoleWindow(hwnd uintptr) bool {
	msg := registerMessage(openConsoleMessage)
	if msg == 0 {
		return false
	}
	// 前台启动者尽量把前置权限交给现有托盘宿主；系统拒绝不影响打开通知。
	var pid uint32
	procGetWindowThreadProcessID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if pid != 0 {
		if ok, _, _ := procAllowSetForegroundWindow.Call(uintptr(pid)); ok == 0 {
			log.Printf("无法移交控制台前台权限，仍发送打开通知")
		}
	}
	ok, _, _ := procPostMessageW.Call(hwnd, uintptr(msg), 0, 0)
	return ok != 0
}

const (
	mbOK            = 0x00000000
	mbIconError     = 0x00000010
	mbSetForeground = 0x00010000
)

// ShowStartupError 在无控制台的 GUI 程序中显示启动失败原因。
func ShowStartupError(title, message string) {
	titlePtr, titleErr := windows.UTF16PtrFromString(title)
	messagePtr, messageErr := windows.UTF16PtrFromString(message)
	if titleErr != nil || messageErr != nil {
		return
	}
	procMessageBoxW.Call(0, uintptr(unsafe.Pointer(messagePtr)), uintptr(unsafe.Pointer(titlePtr)), mbOK|mbIconError|mbSetForeground)
}
