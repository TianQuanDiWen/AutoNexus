//go:build windows

package desktop

import (
	"golang.org/x/sys/windows"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	shell32  = windows.NewLazySystemDLL("shell32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procSetForegroundWindow         = user32.NewProc("SetForegroundWindow")
	procSetTimer                    = user32.NewProc("SetTimer")
	procKillTimer                   = user32.NewProc("KillTimer")
	procDefWindowProcW              = user32.NewProc("DefWindowProcW")
	procRegisterClassExW            = user32.NewProc("RegisterClassExW")
	procUnregisterClassW            = user32.NewProc("UnregisterClassW")
	procCreateWindowExW             = user32.NewProc("CreateWindowExW")
	procDestroyWindow               = user32.NewProc("DestroyWindow")
	procGetMessageW                 = user32.NewProc("GetMessageW")
	procTranslateMessage            = user32.NewProc("TranslateMessage")
	procDispatchMessageW            = user32.NewProc("DispatchMessageW")
	procPostQuitMessage             = user32.NewProc("PostQuitMessage")
	procPostMessageW                = user32.NewProc("PostMessageW")
	procFindWindowW                 = user32.NewProc("FindWindowW")
	procCreatePopupMenu             = user32.NewProc("CreatePopupMenu")
	procAppendMenuW                 = user32.NewProc("AppendMenuW")
	procDestroyMenu                 = user32.NewProc("DestroyMenu")
	procTrackPopupMenuEx            = user32.NewProc("TrackPopupMenuEx")
	procGetCursorPos                = user32.NewProc("GetCursorPos")
	procLoadIconW                   = user32.NewProc("LoadIconW")
	procLoadImageW                  = user32.NewProc("LoadImageW")
	procDestroyIcon                 = user32.NewProc("DestroyIcon")
	procGetModuleHandleW            = kernel32.NewProc("GetModuleHandleW")
	procRegisterWindowMessageW      = user32.NewProc("RegisterWindowMessageW")
	procChangeWindowMessageFilterEx = user32.NewProc("ChangeWindowMessageFilterEx")

	procShellNotifyIconW = shell32.NewProc("Shell_NotifyIconW")

	procGlobalAlloc      = kernel32.NewProc("GlobalAlloc")
	procGlobalLock       = kernel32.NewProc("GlobalLock")
	procGlobalUnlock     = kernel32.NewProc("GlobalUnlock")
	procGlobalFree       = kernel32.NewProc("GlobalFree")
	procOpenClipboard    = user32.NewProc("OpenClipboard")
	procEmptyClipboard   = user32.NewProc("EmptyClipboard")
	procSetClipboardData = user32.NewProc("SetClipboardData")
	procCloseClipboard   = user32.NewProc("CloseClipboard")
)

const (
	WM_DESTROY   = 0x0002
	WM_CLOSE     = 0x0010
	WM_TIMER     = 0x0113
	WM_APP       = 0x8000
	WM_TRAYICON  = WM_APP + 101
	WM_LBUTTONUP = 0x0202
	WM_RBUTTONUP = 0x0205

	NIM_ADD     = 0x00000000
	NIM_MODIFY  = 0x00000001
	NIM_DELETE  = 0x00000002
	NIF_MESSAGE = 0x00000001
	NIF_ICON    = 0x00000002
	NIF_TIP     = 0x00000004
	NIF_INFO    = 0x00000010
	NIIF_INFO   = 0x00000001

	MF_STRING       = 0x00000000
	MF_SEPARATOR    = 0x00000800
	TPM_RETURNCMD   = 0x0100
	TPM_NONOTIFY    = 0x0080
	TPM_RIGHTBUTTON = 0x0002

	IDI_APPLICATION = 32512
	IMAGE_ICON      = 1
	LR_DEFAULTSIZE  = 0x00000040
	MSGFLT_ALLOW    = 1

	consoleOpeningTimer = 1
	trayRetryTimer      = 2

	ID_MENU_SHOW     = 2001
	ID_MENU_COPY_LAN = 2002
	ID_MENU_STOP_ALL = 2003
	ID_MENU_QUIT     = 2004
)

type windowClass struct {
	Size, Style                        uint32
	WndProc                            uintptr
	ClsExtra, WndExtra                 int32
	Instance, Icon, Cursor, Background uintptr
	MenuName, ClassName                *uint16
	SmallIcon                          uintptr
}

type windowMessage struct {
	Hwnd           uintptr
	Message        uint32
	WParam, LParam uintptr
	Time           uint32
	Pt             POINT
	Private        uint32
}

type POINT struct {
	X int32
	Y int32
}

// NOTIFYICONDATA 结构体内存布局 (精确对齐 Windows 64位平台 amd64/arm64，尺寸为 976 字节)
type NOTIFYICONDATA struct {
	CbSize           uint32
	_                uint32 // padding
	HWnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	_                uint32 // padding
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	TimeoutOrVersion uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         windows.GUID
	HBalloonIcon     uintptr
}
