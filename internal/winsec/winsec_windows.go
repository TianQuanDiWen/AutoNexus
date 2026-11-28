//go:build windows

package winsec

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/windows"
)

// CheckReparsePointChain 校验 targetPath 必须位于固定本地盘符的 rootDir 内，且从盘符根到 rootDir 再到 targetPath 的每一级
// 均不是 junction/符号链接等重解析点，最后用 GetFinalPathNameByHandle 复核内核解析后的真实路径仍在 rootDir 之内。
func CheckReparsePointChain(rootDir, targetPath string) error {
	absRoot, err := filepath.Abs(filepath.Clean(rootDir))
	if err != nil {
		return fmt.Errorf("解析根目录失败: %w", err)
	}
	absTarget, err := filepath.Abs(filepath.Clean(targetPath))
	if err != nil {
		return fmt.Errorf("解析目标路径失败: %w", err)
	}

	if err := ensureLocalAncestorChainNotReparse(absRoot); err != nil {
		return err
	}

	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("路径越界: %s 不在 %s 内", absTarget, absRoot)
	}

	if rel != "." {
		cur := absRoot
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			if part == "" || part == "." {
				continue
			}
			cur = filepath.Join(cur, part)
			if err := ensureNotReparsePoint(cur); err != nil {
				return err
			}
		}
	}

	finalRoot, err := finalPathByHandle(absRoot)
	if err != nil {
		return fmt.Errorf("校验根目录句柄失败: %w", err)
	}
	if strings.HasPrefix(strings.ToUpper(finalRoot), `\\?\UNC\`) {
		return fmt.Errorf("白名单目录拒绝网络共享路径: %s", finalRoot)
	}
	finalTarget, err := finalPathByHandle(absTarget)
	if err != nil {
		return fmt.Errorf("校验目标句柄失败: %w", err)
	}

	if !isWithinFinalPath(finalRoot, finalTarget) {
		return fmt.Errorf("真实路径解析越界: %s 不在 %s 内", finalTarget, finalRoot)
	}
	return nil
}

// ensureLocalAncestorChainNotReparse 要求 absPath 为固定本地盘符路径，并从盘符根逐级核查直至 absPath 均不含重解析点。
func ensureLocalAncestorChainNotReparse(absPath string) error {
	if strings.HasPrefix(absPath, `\\`) {
		return fmt.Errorf("白名单目录必须为固定本地盘符路径，拒绝网络或扩展前缀路径: %s", absPath)
	}
	vol := filepath.VolumeName(absPath)
	if len(vol) != 2 || vol[1] != ':' || !((vol[0] >= 'A' && vol[0] <= 'Z') || (vol[0] >= 'a' && vol[0] <= 'z')) {
		return fmt.Errorf("白名单目录必须为本地盘符路径: %s", absPath)
	}
	driveRoot := vol + `\`
	if err := ensureNotReparsePoint(driveRoot); err != nil {
		return err
	}
	rel, err := filepath.Rel(driveRoot, absPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("解析白名单盘符相对路径失败: %s", absPath)
	}
	if rel == "." {
		return nil
	}
	cur := driveRoot
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		if err := ensureNotReparsePoint(cur); err != nil {
			return err
		}
	}
	return nil
}

func ensureNotReparsePoint(p string) error {
	ptr, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return err
	}
	attrs, err := windows.GetFileAttributes(ptr)
	if err != nil {
		return fmt.Errorf("读取文件属性失败 (%s): %w", p, err)
	}
	if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("拒绝重解析点/符号链接/Junction: %s", p)
	}
	return nil
}

type pinnedDirHandles struct {
	once    sync.Once
	handles []windows.Handle
}

func (p *pinnedDirHandles) Close() error {
	var firstErr error
	p.once.Do(func() {
		for i := len(p.handles) - 1; i >= 0; i-- {
			if err := windows.CloseHandle(p.handles[i]); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		p.handles = nil
	})
	return firstErr
}

// OpenPinnedDirectory 从 rootDir 到 targetPath 逐级打开非重解析点目录句柄（禁用 FILE_SHARE_DELETE），
// 校验并锁定 rootDir 至 targetPath 一段的目录链，防止校验后至子进程启动期间发生删除、重命名或 Junction 替换。
// 注意：rootDir 之上的祖先目录仅在打开前检查重解析点，须由调用方保证 rootDir 所在父路径不可被替换。
func OpenPinnedDirectory(rootDir, targetPath string) (io.Closer, error) {
	absRoot, err := filepath.Abs(filepath.Clean(rootDir))
	if err != nil {
		return nil, fmt.Errorf("解析根目录失败: %w", err)
	}
	absTarget, err := filepath.Abs(filepath.Clean(targetPath))
	if err != nil {
		return nil, fmt.Errorf("解析目标路径失败: %w", err)
	}
	if err := ensureLocalAncestorChainNotReparse(absRoot); err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("路径越界: %s 不在 %s 内", absTarget, absRoot)
	}

	pinned := &pinnedDirHandles{}
	openAndVerify := func(p string) (string, error) {
		ptr, err := windows.UTF16PtrFromString(p)
		if err != nil {
			return "", err
		}
		h, err := windows.CreateFile(
			ptr,
			windows.FILE_LIST_DIRECTORY|windows.FILE_READ_ATTRIBUTES,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
			nil,
			windows.OPEN_EXISTING,
			windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT,
			0,
		)
		if err != nil {
			return "", fmt.Errorf("锁定目录失败 (%s): %w", p, err)
		}
		var info windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(h, &info); err != nil {
			_ = windows.CloseHandle(h)
			return "", fmt.Errorf("读取目录句柄属性失败 (%s): %w", p, err)
		}
		if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			_ = windows.CloseHandle(h)
			return "", fmt.Errorf("拒绝重解析点/符号链接/Junction: %s", p)
		}
		if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
			_ = windows.CloseHandle(h)
			return "", fmt.Errorf("目标不是目录: %s", p)
		}
		finalPath, err := finalPathFromHandle(h)
		if err != nil {
			_ = windows.CloseHandle(h)
			return "", fmt.Errorf("校验目录最终路径失败 (%s): %w", p, err)
		}
		pinned.handles = append(pinned.handles, h)
		return finalPath, nil
	}

	finalRoot, err := openAndVerify(absRoot)
	if err != nil {
		_ = pinned.Close()
		return nil, err
	}
	if strings.HasPrefix(strings.ToUpper(finalRoot), `\\?\UNC\`) {
		_ = pinned.Close()
		return nil, fmt.Errorf("白名单目录拒绝网络共享路径: %s", finalRoot)
	}
	finalTarget := finalRoot
	if rel != "." {
		cur := absRoot
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			if part == "" || part == "." {
				continue
			}
			cur = filepath.Join(cur, part)
			finalTarget, err = openAndVerify(cur)
			if err != nil {
				_ = pinned.Close()
				return nil, err
			}
		}
	}

	if !isWithinFinalPath(finalRoot, finalTarget) {
		_ = pinned.Close()
		return nil, fmt.Errorf("真实路径解析越界: %s 不在 %s 内", finalTarget, finalRoot)
	}
	expected := filepath.Clean(filepath.Join(finalRoot, rel))
	if !strings.EqualFold(filepath.Clean(finalTarget), expected) {
		_ = pinned.Close()
		return nil, fmt.Errorf("目录真实路径不一致: %s (期望 %s)", finalTarget, expected)
	}
	return pinned, nil
}

func finalPathByHandle(p string) (string, error) {
	ptr, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return "", err
	}
	h, err := windows.CreateFile(
		ptr,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	return finalPathFromHandle(h)
}

func finalPathFromHandle(h windows.Handle) (string, error) {
	buf := make([]uint16, 512)
	for {
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", err
		}
		if n == 0 {
			return "", errors.New("GetFinalPathNameByHandle returned empty")
		}
		if int(n) < len(buf) {
			return filepath.Clean(windows.UTF16ToString(buf[:n])), nil
		}
		buf = make([]uint16, n+1)
	}
}

func isWithinFinalPath(finalRoot, finalTarget string) bool {
	r := strings.ToLower(strings.TrimRight(finalRoot, `\`))
	t := strings.ToLower(strings.TrimRight(finalTarget, `\`))
	if r == "" || t == "" {
		return false
	}
	if t == r {
		return true
	}
	return strings.HasPrefix(t, r+`\`)
}
