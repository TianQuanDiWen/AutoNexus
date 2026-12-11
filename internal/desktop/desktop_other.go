//go:build !windows

package desktop

import (
	"context"
	"errors"
	"log"
)

// Run 在非 Windows 平台返回不支持错误，触发自动降级无头后台服务
func Run(ctx context.Context, cfg Config) error {
	return errors.New("桌面 GUI 仅支持在 Windows 平台运行")
}

// TerminateActiveApp 非 Windows 平台空实现
func TerminateActiveApp() bool { return false }

func NotifyExistingConsole() bool { return false }
func SecureDLLSearch() error      { return nil }
func UpdateLogon(string, int, *bool, func(func() error) error) (map[string]string, bool) {
	return map[string]string{"error": "登录任务仅支持 Windows"}, false
}

// ShowStartupError writes startup failures to stderr on non-Windows platforms.
func ShowStartupError(title, message string) {
	log.Printf("%s: %s", title, message)
}

func StartRegisteredLogon() (int, bool, error) { return 0, false, nil }

func ChangeLogon(string, string, int, string) error {
	return errors.New("登录任务仅支持 Windows")
}
