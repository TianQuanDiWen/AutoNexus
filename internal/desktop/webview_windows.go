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
)

// 浏览器子进程使用普通权限，数据目录须允许当前用户正常读写。
func webViewDataPath() (string, error) {
	root, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	if err != nil {
		return "", err
	}
	profile := "WebView2"
	if windows.GetCurrentProcessToken().IsElevated() {
		profile = "WebView2-Admin"
	}
	return filepath.Join(root, "AutoNexus", profile), nil
}

func newDesktopWebView(opts webview2.WebViewOptions) (view webview2.WebView, err error) {
	// go-webview2 优先按名称加载 DLL，失败后使用内嵌加载器。
	// 将默认搜索范围限制为 System32，排除 EXE 目录及 PATH。
	if err := windows.SetDefaultDllDirectories(windows.LOAD_LIBRARY_SEARCH_SYSTEM32); err != nil {
		return nil, fmt.Errorf("设置安全 DLL 搜索路径失败: %w", err)
	}
	if !windows.GetCurrentProcessToken().IsElevated() {
		return webview2.NewWithOptions(opts), nil
	}

	// 当前依赖内嵌 SDK 1.0.992.28，尚未验证其高权限加载行为。
	// 实机验证前保留机器级 Runtime 检查和原有隔离措施。
	browser, err := machineWebViewRuntime()
	if err != nil {
		return nil, fmt.Errorf("管理员桌面需要机器级 WebView2 Runtime: %w", err)
	}
	restoreEnvironment, err := pinWebViewEnvironment(browser, opts.DataPath)
	if err != nil {
		return nil, err
	}
	defer restoreEnvironment()

	// 复用只读的机器级注册表项，手动提权启动无需安装登记。
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows`, registry.READ|registry.WOW64_64KEY)
	if err != nil {
		return nil, err
	}
	defer key.Close()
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

func pinWebViewEnvironment(browser, data string) (func(), error) {
	fixed := []struct{ name, value string }{
		{"WEBVIEW2_BROWSER_EXECUTABLE_FOLDER", browser},
		{"WEBVIEW2_USER_DATA_FOLDER", data},
	}
	var previous []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		upper := strings.ToUpper(name)
		if strings.HasPrefix(upper, "WEBVIEW2_") || strings.HasPrefix(upper, "COREWEBVIEW2_") {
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
