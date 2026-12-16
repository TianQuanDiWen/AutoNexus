//go:build windows

package desktop

import (
	"context"
	"errors"
	"log"
	"runtime"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// App 桌面宿主实例
type App struct {
	cfg            Config
	hwnd           uintptr
	hIcon          uintptr
	ownsIcon       bool
	trayRegistered bool
	taskbarCreated uint32
	openMessage    uint32
	openingUntil   time.Time
	trayRetryUntil time.Time
	trayWarned     bool
}

var activeApp atomic.Pointer[App]

var notifyTrayIcon = func(operation uint32, data *NOTIFYICONDATA) (bool, error) {
	result, _, err := procShellNotifyIconW.Call(uintptr(operation), uintptr(unsafe.Pointer(data)))
	return result != 0, err
}

func globalWndProc(hwnd, msg, wp, lp uintptr) uintptr {
	app := activeApp.Load()
	if app != nil && app.hwnd == hwnd {
		return app.handleWndProc(hwnd, uint32(msg), wp, lp)
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wp, lp)
	return r
}

func (a *App) handleWndProc(hwnd uintptr, msg uint32, wp, lp uintptr) uintptr {
	switch msg {
	case WM_CLOSE:
		// 关闭的是托盘宿主窗口，而非浏览器窗口。
		procDestroyWindow.Call(hwnd)
		return 0
	case WM_DESTROY:
		a.finishOpening()
		a.finishTrayRetry()
		a.removeTrayIcon()
		procPostQuitMessage.Call(0)
		return 0
	case WM_TIMER:
		if wp == consoleOpeningTimer && (findConsoleWindow(a.cfg.Title) != 0 || !time.Now().Before(a.openingUntil)) {
			a.finishOpening()
		}
		if wp == trayRetryTimer && !a.trayRetryUntil.IsZero() {
			a.restoreTrayIcon()
		}
		return 0
	case WM_TRAYICON:
		switch lp {
		case WM_LBUTTONUP:
			a.openConsole()
		case WM_RBUTTONUP:
			a.showContextMenu()
		}
		return 0
	default:
		// 外部实例只能请求打开控制台，不能传入地址或凭据。
		if msg == a.openMessage && wp == 0 && lp == 0 {
			a.openConsole()
			return 0
		}
		// Explorer 重启后原托盘图标已失效，重新注册即可。
		if msg == a.taskbarCreated {
			a.trayRegistered = false
			a.restoreTrayIcon()
			return 0
		}
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wp, lp)
	return r
}

func (a *App) openConsole() {
	if reuseConsoleWindow(a.cfg.Title) {
		a.finishOpening()
		return
	}
	if time.Now().Before(a.openingUntil) {
		return
	}
	if err := OpenBrowser(a.cfg.URL); err != nil {
		go ShowStartupError("AutoNexus 控制台打开失败", "后台仍在运行，请直接打开 "+a.cfg.URL+"（无需密码）。\n"+err.Error())
		return
	}
	// 浏览器窗口尚未出现时合并重复打开请求；出现后立即解除等待。
	a.openingUntil = time.Now().Add(10 * time.Second)
	if ok, _, _ := procSetTimer.Call(a.hwnd, consoleOpeningTimer, 100, 0); ok == 0 {
		log.Printf("无法创建控制台启动计时器")
	}
}

func (a *App) finishOpening() {
	if !a.openingUntil.IsZero() {
		procKillTimer.Call(a.hwnd, consoleOpeningTimer)
		a.openingUntil = time.Time{}
	}
}

func (a *App) addTrayIcon() bool {
	if a.trayRegistered {
		return true
	}
	if a.hIcon == 0 {
		log.Printf("AutoNexus tray icon registration skipped: icon handle is zero")
		return false
	}
	var nid NOTIFYICONDATA
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = a.hwnd
	nid.UID = 1
	nid.UFlags = NIF_MESSAGE | NIF_ICON | NIF_TIP
	nid.UCallbackMessage = WM_TRAYICON
	nid.HIcon = a.hIcon
	tip, _ := windows.UTF16FromString(a.cfg.Title)
	copy(nid.SzTip[:], tip)
	result, callErr := notifyTrayIcon(NIM_ADD, &nid)
	if !result {
		if a.trayRetryUntil.IsZero() {
			log.Printf("托盘图标注册失败 (Shell_NotifyIconW NIM_ADD): %v", callErr)
		}
		return false
	}
	a.trayRegistered = true
	return true
}

// restoreTrayIcon 在 Explorer 尚未就绪时短时重试，不替换已加载的图标。
func (a *App) restoreTrayIcon() {
	if a.addTrayIcon() {
		a.finishTrayRetry()
		a.trayWarned = false
		return
	}
	if a.trayRetryUntil.IsZero() {
		a.trayRetryUntil = time.Now().Add(12 * time.Second)
		if ok, _, err := procSetTimer.Call(a.hwnd, trayRetryTimer, 500, 0); ok != 0 {
			return
		} else {
			log.Printf("托盘重试计时器创建失败: %v", err)
		}
	} else if time.Now().Before(a.trayRetryUntil) {
		return
	}
	a.finishTrayRetry()
	if !a.trayWarned {
		a.trayWarned = true
		log.Print("托盘图标恢复失败，后台仍在运行")
		go ShowStartupError("AutoNexus 托盘", "托盘图标恢复失败，后台仍在运行。控制台："+a.cfg.URL)
	}
}

func (a *App) finishTrayRetry() {
	if !a.trayRetryUntil.IsZero() {
		procKillTimer.Call(a.hwnd, trayRetryTimer)
		a.trayRetryUntil = time.Time{}
	}
}

// ShowBalloon 在任务栏托盘弹出 Windows 系统提示气泡
func (a *App) ShowBalloon(title, info string) {
	if !a.trayRegistered {
		return
	}
	var nid NOTIFYICONDATA
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = a.hwnd
	nid.UID = 1
	nid.UFlags = NIF_INFO
	nid.DwInfoFlags = NIIF_INFO
	copy(nid.SzInfoTitle[:], windows.StringToUTF16(title))
	copy(nid.SzInfo[:], windows.StringToUTF16(info))
	_, _ = notifyTrayIcon(NIM_MODIFY, &nid)
}

func (a *App) removeTrayIcon() {
	if !a.trayRegistered {
		return
	}
	var nid NOTIFYICONDATA
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = a.hwnd
	nid.UID = 1
	_, _ = notifyTrayIcon(NIM_DELETE, &nid)
	a.trayRegistered = false
}

func (a *App) showContextMenu() {
	hMenu, _, _ := procCreatePopupMenu.Call()
	if hMenu == 0 {
		return
	}
	defer procDestroyMenu.Call(hMenu)

	titlePtr, _ := windows.UTF16PtrFromString("打开主界面")
	_, _, _ = procAppendMenuW.Call(hMenu, MF_STRING, ID_MENU_SHOW, uintptr(unsafe.Pointer(titlePtr)))

	// 每次弹出菜单时实时解析局域网地址：运行时切换局域网开关即刻反映到入口显隐，不依赖启动时快照
	lanURL := ""
	if a.cfg.OnLANURL != nil {
		lanURL = a.cfg.OnLANURL()
	}
	if lanURL != "" {
		lanPtr, _ := windows.UTF16PtrFromString("复制局域网地址")
		_, _, _ = procAppendMenuW.Call(hMenu, MF_STRING, ID_MENU_COPY_LAN, uintptr(unsafe.Pointer(lanPtr)))
	}

	_, _, _ = procAppendMenuW.Call(hMenu, MF_SEPARATOR, 0, 0)

	stopPtr, _ := windows.UTF16PtrFromString("急停日常任务队列")
	_, _, _ = procAppendMenuW.Call(hMenu, MF_STRING, ID_MENU_STOP_ALL, uintptr(unsafe.Pointer(stopPtr)))

	_, _, _ = procAppendMenuW.Call(hMenu, MF_SEPARATOR, 0, 0)

	quitPtr, _ := windows.UTF16PtrFromString("退出")
	_, _, _ = procAppendMenuW.Call(hMenu, MF_STRING, ID_MENU_QUIT, uintptr(unsafe.Pointer(quitPtr)))

	var pt POINT
	_, _, _ = procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))

	// TrackPopupMenu 前必须激活当前窗口，确保在菜单外点击时菜单能自动消失
	_, _, _ = procSetForegroundWindow.Call(a.hwnd)

	cmd, _, _ := procTrackPopupMenuEx.Call(hMenu, TPM_RETURNCMD|TPM_NONOTIFY|TPM_RIGHTBUTTON, uintptr(pt.X), uintptr(pt.Y), a.hwnd, 0)

	switch cmd {
	case ID_MENU_SHOW:
		a.openConsole()
	case ID_MENU_COPY_LAN:
		if lanURL != "" {
			_ = SetClipboardText(lanURL)
			a.ShowBalloon("局域网地址已复制", lanURL+"\n可在手机或同局域网设备浏览器中打开。")
		}
	case ID_MENU_STOP_ALL:
		if a.cfg.OnStopQueue != nil {
			go a.cfg.OnStopQueue()
		}
		a.ShowBalloon("已请求急停日常任务队列", "正在停止当前日常任务并中止队列。")
	case ID_MENU_QUIT:
		if hwnd := findConsoleWindow(a.cfg.Title); hwnd != 0 {
			procPostMessageW.Call(hwnd, WM_CLOSE, 0, 0)
		}
		procPostMessageW.Call(a.hwnd, WM_CLOSE, 0, 0)
	}
}

// Run 创建隐藏顶层窗口，仅承载原生托盘消息。
func Run(ctx context.Context, cfg Config) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	instance, _, _ := procGetModuleHandleW.Call(0)
	class := windows.StringToUTF16Ptr(trayWindowClass)
	wc := windowClass{Size: uint32(unsafe.Sizeof(windowClass{})), WndProc: windows.NewCallback(globalWndProc), Instance: instance, ClassName: class}
	if atom, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); atom == 0 {
		return err
	}
	defer procUnregisterClassW.Call(uintptr(unsafe.Pointer(class)), instance)
	// 使用普通隐藏顶层窗口，以接收 Explorer 广播及重复启动通知。
	hwnd, _, err := procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(trayWindowClass))), 0, 0, 0, 0, 0, 0, 0, instance, 0)
	if hwnd == 0 {
		return err
	}
	defer procDestroyWindow.Call(hwnd)
	icon, _, _ := procLoadImageW.Call(instance, 1, IMAGE_ICON, 0, 0, LR_DEFAULTSIZE)
	app := &App{cfg: cfg, hwnd: hwnd, hIcon: icon, ownsIcon: icon != 0}
	if icon == 0 {
		app.hIcon, _, _ = procLoadIconW.Call(0, IDI_APPLICATION)
	}
	defer func() {
		app.finishTrayRetry()
		app.removeTrayIcon()
		if app.ownsIcon {
			procDestroyIcon.Call(app.hIcon)
		}
	}()
	app.taskbarCreated = registerMessage("TaskbarCreated")
	app.openMessage = registerMessage(openConsoleMessage)
	// UIPI 只放行这两条无载荷消息，允许普通权限实例通知高权托盘。
	for _, msg := range []uint32{app.taskbarCreated, app.openMessage} {
		if msg == 0 {
			return errors.New("无法注册托盘消息")
		}
		if ok, _, err := procChangeWindowMessageFilterEx.Call(hwnd, uintptr(msg), MSGFLT_ALLOW, 0); ok == 0 {
			return err
		}
	}
	activeApp.Store(app)
	defer activeApp.Store(nil)
	// 服务退出时通过消息通知窗口线程清理托盘并结束消息循环。
	go func() { <-ctx.Done(); TerminateActiveApp() }()
	app.restoreTrayIcon()
	if !cfg.StartInTray {
		app.openConsole()
	}
	var msg windowMessage
	for {
		result, _, err := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		switch int32(result) {
		case -1:
			return err
		case 0:
			return nil
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

// TerminateActiveApp 请求托盘线程关闭窗口。
func TerminateActiveApp() bool {
	app := activeApp.Load()
	if app != nil {
		procPostMessageW.Call(app.hwnd, WM_CLOSE, 0, 0)
		return true
	}
	return false
}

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

// SetClipboardText 将指定文本安全写入 Windows 系统剪贴板
func SetClipboardText(text string) error {
	utf16, err := windows.UTF16FromString(text)
	if err != nil {
		return err
	}

	const GMEM_MOVEABLE = 0x0002
	const CF_UNICODETEXT = 13

	size := uintptr(len(utf16) * 2)
	hMem, _, err := procGlobalAlloc.Call(GMEM_MOVEABLE, size)
	if hMem == 0 {
		return err
	}

	ptr, _, err := procGlobalLock.Call(hMem)
	if ptr == 0 {
		_, _, _ = procGlobalFree.Call(hMem)
		return err
	}

	copy((*[1 << 20]byte)(unsafe.Pointer(ptr))[:size], (*[1 << 20]byte)(unsafe.Pointer(&utf16[0]))[:size])
	_, _, _ = procGlobalUnlock.Call(hMem)

	r, _, err := procOpenClipboard.Call(0)
	if r == 0 {
		_, _, _ = procGlobalFree.Call(hMem)
		return err
	}
	defer procCloseClipboard.Call()

	_, _, _ = procEmptyClipboard.Call()
	res, _, err := procSetClipboardData.Call(CF_UNICODETEXT, hMem)
	if res == 0 {
		_, _, _ = procGlobalFree.Call(hMem)
		return err
	}
	return nil
}
