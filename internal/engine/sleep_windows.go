//go:build windows

package engine

import (
	"log"
	"runtime"

	"golang.org/x/sys/windows"
)

var (
	kernel32                    = windows.NewLazySystemDLL("kernel32.dll")
	procSetThreadExecutionState = kernel32.NewProc("SetThreadExecutionState")
)

const (
	esSystemRequired = 0x00000001
	esContinuous     = 0x80000000
)

// holdAwake 将任务的系统防休眠请求绑定到同一 OS 线程，允许正常熄屏。
func holdAwake() func() {
	runtime.LockOSThread()
	if result, _, err := procSetThreadExecutionState.Call(uintptr(esContinuous | esSystemRequired)); result == 0 {
		log.Printf("获取防休眠请求失败: %v", err)
		runtime.UnlockOSThread()
		return func() {}
	}
	return func() {
		if result, _, err := procSetThreadExecutionState.Call(uintptr(esContinuous)); result == 0 {
			log.Printf("释放防休眠请求失败: %v", err)
		}
		runtime.UnlockOSThread()
	}
}
