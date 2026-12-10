//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// 补充端口占用检查，避免不同端口的实例同时写入同一配置。
func acquireInstance(wait bool) (func(), error) {
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;0x00100000;;;BU)")
	if err != nil {
		return nil, err
	}
	attrs := windows.SecurityAttributes{SecurityDescriptor: sd}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	// 登录任务接替旧实例时只等待既有单实例对象，不传 PID。
	deadline := time.Now().Add(15 * time.Second)
	for {
		h, err := windows.CreateMutexEx(&attrs, windows.StringToUTF16Ptr(`Global\AutoNexus.Instance`), 0, windows.SYNCHRONIZE)
		if err == nil {
			return func() { windows.CloseHandle(h) }, nil
		}
		if h != 0 {
			windows.CloseHandle(h)
		}
		if !wait || !errors.Is(err, windows.ERROR_ALREADY_EXISTS) || !time.Now().Before(deadline) {
			return nil, err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// IsAdmin 判断当前进程令牌是否已经提权，而非账号是否属于管理员组。
func IsAdmin() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

// RerunAsAdmin 请求管理员启动，成功后由调用方退出。
func RerunAsAdmin() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}

	argsStr := windows.ComposeCommandLine(append(os.Args[1:], "-no-elevate"))

	verbPtr, _ := windows.UTF16PtrFromString("runas")
	exePtr, _ := windows.UTF16PtrFromString(exe)
	argsPtr, _ := windows.UTF16PtrFromString(argsStr)

	// 正确获取当前工作目录，杜绝从 System32 启动导致 config.json 丢失
	cwd, err := os.Getwd()
	if err != nil || cwd == "" {
		cwd = filepath.Dir(exe)
	}
	cwdPtr, _ := windows.UTF16PtrFromString(cwd)

	err = windows.ShellExecute(0, verbPtr, exePtr, argsPtr, cwdPtr, windows.SW_NORMAL)
	if err != nil {
		return fmt.Errorf("请求 Windows 管理员权限失败: %w", err)
	}

	return nil
}
