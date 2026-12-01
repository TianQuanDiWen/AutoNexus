package desktop

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"autonexus/internal/winsec"
	"github.com/jchv/go-webview2"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	webViewVersion       = regexp.MustCompile(`^[0-9]+(\.[0-9]+){3}$`)
	regOverridePredefKey = windows.NewLazySystemDLL("advapi32.dll").NewProc("RegOverridePredefKey")
	setDllDirectory      = windows.NewLazySystemDLL("kernel32.dll").NewProc("SetDllDirectoryW")
)

func newDesktopWebView(configPath string, opts webview2.WebViewOptions) (view webview2.WebView, err error) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		return webview2.NewWithOptions(opts), nil
	}

	root, _, err := protectedDeployment(configPath)
	if err != nil {
		return nil, errors.New("管理员桌面需要受保护的 Windows 安装。请运行 autonexus.exe -install，或以普通权限打开便携版")
	}
	browser, err := machineWebViewRuntime()
	if err != nil {
		return nil, fmt.Errorf("管理员桌面需要机器级 WebView2 Runtime: %w", err)
	}
	opts.DataPath = filepath.Join(root, "WebView2")
	if err := os.Mkdir(opts.DataPath, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if err := winsec.CheckReparsePointChain(root, opts.DataPath); err != nil {
		return nil, err
	}
	info, err := os.Stat(opts.DataPath)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("WebView2 数据路径必须是目录")
	}

	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, err
	}
	restoreEnvironment, err := pinWebViewEnvironment(browser, opts.DataPath, systemDir)
	if err != nil {
		return nil, err
	}
	defer restoreEnvironment()
	// WebView 包先按文件名查找 WebView2Loader.dll。应用目录受保护，PATH 仅包含 System32。
	// 初始化期间将 DLL 搜索目录设为空字符串，排除当前工作目录。
	if err := windows.SetDllDirectory(""); err != nil {
		return nil, err
	}
	defer func() {
		if result, _, restoreErr := setDllDirectory.Call(0); result == 0 {
			if view != nil {
				view.Destroy()
				view = nil
			}
			err = errors.Join(err, fmt.Errorf("恢复 DLL 搜索顺序失败: %w", restoreErr))
		}
	}()

	key, err := registry.OpenKey(registry.LOCAL_MACHINE, deploymentRegistryPath, registry.READ|registry.WOW64_64KEY)
	if err != nil {
		return nil, err
	}
	defer key.Close()
	// 加载器查阅 HKLM 后仍可能读取 HKCU。同步初始化 WebView 时，只在当前进程内将 HKCU
	// 映射到仅管理员可写的注册表项，用户和系统策略保持原样。
	if err := overrideWebViewCurrentUser(key); err != nil {
		return nil, err
	}
	defer func() {
		if restoreErr := overrideWebViewCurrentUser(0); restoreErr != nil {
			if view != nil {
				view.Destroy()
			}
			view, err = nil, fmt.Errorf("恢复用户注册表映射失败: %w", restoreErr)
		}
	}()
	return webview2.NewWithOptions(opts), nil
}

func overrideWebViewCurrentUser(key registry.Key) error {
	// Win32 将预定义 HKEY 声明为经过符号扩展的 LONG 值。
	currentUser := uint32(registry.CURRENT_USER)
	result, _, _ := regOverridePredefKey.Call(uintptr(int32(currentUser)), uintptr(key))
	if result != 0 {
		return syscall.Errno(result)
	}
	return nil
}

func machineWebViewRuntime() (string, error) {
	const clientKey = `SOFTWARE\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}`
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, clientKey, registry.QUERY_VALUE|registry.WOW64_32KEY)
	if err != nil {
		return "", err
	}
	defer key.Close()
	version, typ, err := key.GetStringValue("pv")
	if err != nil {
		return "", err
	}
	if typ != registry.SZ || !webViewVersion.MatchString(version) || version == "0.0.0.0" {
		return "", errors.New("机器级 WebView2 版本无效")
	}
	programFiles, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFilesX86, 0)
	if err != nil {
		return "", err
	}
	browser := filepath.Join(programFiles, "Microsoft", "EdgeWebView", "Application", version)
	if err := winsec.CheckReparsePointChain(programFiles, filepath.Join(browser, "msedgewebview2.exe")); err != nil {
		return "", err
	}
	return browser, nil
}

func pinWebViewEnvironment(browser, data, systemDir string) (func(), error) {
	fixed := []struct{ name, value string }{
		{"WEBVIEW2_BROWSER_EXECUTABLE_FOLDER", browser},
		{"WEBVIEW2_USER_DATA_FOLDER", data},
		{"PATH", systemDir},
	}
	var previous []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		upper := strings.ToUpper(name)
		if upper == "PATH" || strings.HasPrefix(upper, "WEBVIEW2_") || strings.HasPrefix(upper, "COREWEBVIEW2_") {
			previous = append(previous, entry)
		}
	}
	restore := func() {
		for _, variable := range fixed {
			_ = os.Unsetenv(variable.name)
		}
		for _, entry := range previous {
			name, value, _ := strings.Cut(entry, "=")
			_ = os.Setenv(name, value)
		}
	}
	for _, entry := range previous {
		name, _, _ := strings.Cut(entry, "=")
		if err := os.Unsetenv(name); err != nil {
			restore()
			return nil, err
		}
	}
	for _, variable := range fixed {
		if err := os.Setenv(variable.name, variable.value); err != nil {
			restore()
			return nil, err
		}
	}
	return restore, nil
}
