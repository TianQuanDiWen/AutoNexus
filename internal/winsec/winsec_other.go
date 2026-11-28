//go:build !windows

package winsec

import (
	"errors"
	"io"
	"path/filepath"
	"strings"
)

// CheckReparsePointChain 在非 Windows 平台仅执行词法级路径包含校验，不提供符号链接防护。
func CheckReparsePointChain(rootDir, targetPath string) error {
	absRoot, err := filepath.Abs(filepath.Clean(rootDir))
	if err != nil {
		return err
	}
	absTarget, err := filepath.Abs(filepath.Clean(targetPath))
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errors.New("目标路径超出允许根目录")
	}
	return nil
}

func OpenPinnedDirectory(rootDir, targetPath string) (io.Closer, error) {
	return nil, errors.New("当前平台暂不支持目录句柄锁定")
}
