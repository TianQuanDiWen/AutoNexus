//go:build !windows

package engine

// holdAwake 非 Windows 平台不持有系统防休眠请求。
func holdAwake() func() { return func() {} }
