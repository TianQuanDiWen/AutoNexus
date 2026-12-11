package desktop

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procGetShellWindow           = user32.NewProc("GetShellWindow")
	procGetWindowThreadProcessID = user32.NewProc("GetWindowThreadProcessId")
	procCreateProcessWithTokenW  = windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateProcessWithTokenW")
)

// SecureDLLSearch 将默认 DLL 搜索范围限制在系统目录，避免从便携目录加载同名 DLL。
func SecureDLLSearch() error {
	return windows.SetDefaultDllDirectories(windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
}

// OpenBrowser 不等待浏览器退出，按同账号交互桌面的权限启动浏览器。
func OpenBrowser(url string) error {
	if !strings.HasPrefix(url, "http://127.0.0.1:") {
		return errors.New("仅支持本机控制台地址")
	}
	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	var token windows.Token
	if windows.GetCurrentProcessToken().IsElevated() {
		token, err = explorerToken()
		if err != nil {
			return err
		}
		if token != 0 {
			defer token.Close()
		}
	}
	start := func(path string, args ...string) error {
		if token == 0 {
			cmd := exec.Command(path, args...)
			cmd.Dir = systemDir
			if err := cmd.Start(); err != nil {
				return err
			}
			return cmd.Process.Release()
		}
		// 使用普通用户的环境块，不继承管理员宿主的环境变量。
		var env *uint16
		if err := windows.CreateEnvironmentBlock(&env, token, false); err != nil {
			return err
		}
		defer windows.DestroyEnvironmentBlock(env)
		app := windows.StringToUTF16Ptr(path)
		line := windows.StringToUTF16Ptr(windows.ComposeCommandLine(append([]string{path}, args...)))
		cwd := windows.StringToUTF16Ptr(systemDir)
		si := windows.StartupInfo{Cb: uint32(unsafe.Sizeof(windows.StartupInfo{})), Desktop: windows.StringToUTF16Ptr("winsta0\\default")}
		var pi windows.ProcessInformation
		ok, _, err := procCreateProcessWithTokenW.Call(uintptr(token), 0, uintptr(unsafe.Pointer(app)), uintptr(unsafe.Pointer(line)), windows.CREATE_UNICODE_ENVIRONMENT, uintptr(unsafe.Pointer(env)), uintptr(unsafe.Pointer(cwd)), uintptr(unsafe.Pointer(&si)), uintptr(unsafe.Pointer(&pi)))
		if ok == 0 {
			if errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
				return fmt.Errorf("当前宿主缺少启动普通权限浏览器所需的 SeImpersonatePrivilege: %w", err)
			}
			return err
		}
		windows.CloseHandle(pi.Thread)
		windows.CloseHandle(pi.Process)
		return nil
	}
	// 从系统已知目录查找 Edge，失败时仍以同一权限打开默认浏览器。
	for _, folder := range []*windows.KNOWNFOLDERID{windows.FOLDERID_ProgramFilesX86, windows.FOLDERID_ProgramFiles} {
		root, err := windows.KnownFolderPath(folder, 0)
		if err != nil {
			continue
		}
		edge := filepath.Join(root, "Microsoft", "Edge", "Application", "msedge.exe")
		if _, err := os.Stat(edge); err == nil {
			if err := start(edge, "--app="+url); err == nil {
				return nil
			}
		}
	}
	return start(filepath.Join(systemDir, "rundll32.exe"), filepath.Join(systemDir, "url.dll")+",FileProtocolHandler", url)
}

// explorerToken 仅使用当前交互会话、同账号的 Explorer；已提权桌面可直接启动。
func explorerToken() (windows.Token, error) {
	hwnd, _, _ := procGetShellWindow.Call()
	if hwnd == 0 {
		return 0, errors.New("当前会话没有 Explorer 桌面")
	}
	var pid, shellSession, ownSession uint32
	procGetWindowThreadProcessID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if err := windows.ProcessIdToSessionId(pid, &shellSession); err != nil {
		return 0, err
	}
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &ownSession); err != nil {
		return 0, err
	}
	if shellSession != ownSession {
		return 0, errors.New("Explorer 不在当前会话")
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(process)
	var source windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE, &source); err != nil {
		return 0, err
	}
	defer source.Close()
	user, err := source.GetTokenUser()
	if err != nil {
		return 0, err
	}
	own, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return 0, err
	}
	if !user.User.Sid.Equals(own.User.Sid) {
		return 0, errors.New("Explorer 不属于当前账号")
	}
	if source.IsElevated() {
		// 当前交互桌面本身已提权，无需复制普通令牌。
		return 0, nil
	}
	var token windows.Token
	err = windows.DuplicateTokenEx(source, windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE|windows.TOKEN_ASSIGN_PRIMARY|windows.TOKEN_ADJUST_DEFAULT|windows.TOKEN_ADJUST_SESSIONID, nil, windows.SecurityImpersonation, windows.TokenPrimary, &token)
	return token, err
}

// 使用精确标题和 Edge App 窗口类匹配，不把标题当作安全凭据。
var (
	procEnumWindows     = user32.NewProc("EnumWindows")
	procIsWindowVisible = user32.NewProc("IsWindowVisible")
	procGetClassNameW   = user32.NewProc("GetClassNameW")
	procGetWindowTextW  = user32.NewProc("GetWindowTextW")
	procIsIconic        = user32.NewProc("IsIconic")
	procShowWindow      = user32.NewProc("ShowWindow")
	procFlashWindow     = user32.NewProc("FlashWindow")
)

type consoleWindowSearch struct {
	title string
	hwnd  uintptr
}

var enumConsoleWindow = windows.NewCallback(func(hwnd, param uintptr) uintptr {
	search := (*consoleWindowSearch)(unsafe.Pointer(param))
	if visible, _, _ := procIsWindowVisible.Call(hwnd); visible == 0 {
		return 1
	}
	var class [128]uint16
	procGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&class[0])), uintptr(len(class)))
	if windows.UTF16ToString(class[:]) != "Chrome_WidgetWin_1" {
		return 1
	}
	var title [256]uint16
	procGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&title[0])), uintptr(len(title)))
	if windows.UTF16ToString(title[:]) != search.title {
		return 1
	}
	search.hwnd = hwnd
	return 0
})

func findConsoleWindow(title string) uintptr {
	search := consoleWindowSearch{title: title}
	procEnumWindows.Call(enumConsoleWindow, uintptr(unsafe.Pointer(&search)))
	return search.hwnd
}

func reuseConsoleWindow(title string) bool {
	hwnd := findConsoleWindow(title)
	if hwnd == 0 {
		return false
	}
	if iconic, _, _ := procIsIconic.Call(hwnd); iconic != 0 {
		procShowWindow.Call(hwnd, 9) // SW_RESTORE
	}
	if ok, _, _ := procSetForegroundWindow.Call(hwnd); ok == 0 {
		// 系统拒绝抢占前台时提示现有窗口，不创建重复窗口。
		procFlashWindow.Call(hwnd, 1)
		log.Printf("控制台窗口已存在，系统未授予前台权限")
	}
	return true
}
