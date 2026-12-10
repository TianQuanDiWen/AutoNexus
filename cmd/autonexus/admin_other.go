//go:build !windows

package main

func acquireInstance(bool) (func(), error) { return func() {}, nil }

// IsAdmin 非 Windows 平台占位
func IsAdmin() bool {
	return true
}

// RerunAsAdmin 非 Windows 平台占位
func RerunAsAdmin() error {
	return nil
}
