//go:build !windows

package main

import "errors"

func installWindows(bool) error {
	return errors.New("受保护安装仅支持 Windows")
}

// IsAdmin 非 Windows 平台占位
func IsAdmin() bool {
	return true
}

// RerunAsAdmin 非 Windows 平台占位
func RerunAsAdmin() error {
	return nil
}
