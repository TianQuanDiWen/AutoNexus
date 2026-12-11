package desktop

import (
	"errors"
	"fmt"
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

// OpenBrowser 不等待浏览器退出，高权宿主仅使用同账号 Explorer 普通令牌。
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
		defer token.Close()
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

// explorerToken 仅复制当前交互会话、同账号的中完整性令牌，不改变宿主权限。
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
	if !user.User.Sid.Equals(own.User.Sid) || source.IsElevated() {
		return 0, errors.New("Explorer 不是当前账号的普通权限进程")
	}
	// 完整性 SID 固定为 S-1-16-RID，缓冲区容纳标签结构和 SID。
	var buf [128]byte
	var size uint32
	if err := windows.GetTokenInformation(source, windows.TokenIntegrityLevel, &buf[0], uint32(len(buf)), &size); err != nil {
		return 0, err
	}
	label := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&buf[0]))
	if label.Label.Sid.String() != "S-1-16-8192" {
		return 0, fmt.Errorf("Explorer 完整性级别不是 Medium: %s", label.Label.Sid)
	}
	var token windows.Token
	err = windows.DuplicateTokenEx(source, windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE|windows.TOKEN_ASSIGN_PRIMARY|windows.TOKEN_ADJUST_DEFAULT|windows.TOKEN_ADJUST_SESSIONID, nil, windows.SecurityImpersonation, windows.TokenPrimary, &token)
	return token, err
}
