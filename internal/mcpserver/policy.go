package mcpserver

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"autonexus/internal/config"
	"autonexus/internal/winsec"
)

// AuthorizedPath 将经过策略与重解析点校验的目标锚定在 os.Root 内，确保后续打开与读写受内核根目录约束。
type AuthorizedPath struct {
	Root       *os.Root
	Rel        string // "/" 分隔的相对路径，指向 Root 自身时为 "."
	RootPath   string // 命中的授权目录实际根路径
	TargetPath string // 实际目标路径
}

// Close 释放底层 os.Root 目录句柄。
func (a *AuthorizedPath) Close() error {
	if a != nil && a.Root != nil {
		return a.Root.Close()
	}
	return nil
}

// PermissionRank 将权限等级映射为可比较数值，非法值返回 -1。
func PermissionRank(level string) int {
	switch strings.ToUpper(strings.TrimSpace(level)) {
	case "L0":
		return 0
	case "L1":
		return 1
	case "L2":
		return 2
	case "L3":
		return 3
	default:
		return -1
	}
}

// EffectiveDeviceName 返回配置中设定的设备名或当前系统主机名。
func EffectiveDeviceName(cfg config.MCPConfig) string {
	if name := strings.TrimSpace(cfg.DeviceName); name != "" {
		return name
	}
	if host, err := os.Hostname(); err == nil && strings.TrimSpace(host) != "" {
		return host
	}
	return "unknown"
}

// ParseClientIP 从 HTTP 请求的 RemoteAddr 中提取规范化 IP（自动解除 IPv4-mapped IPv6）。
func ParseClientIP(r *http.Request) (netip.Addr, bool) {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

// IsLoopbackHost 判断 Host 请求头是否为本机回环主机，阻断 DNS rebinding 攻击。
func IsLoopbackHost(hostHeader string) bool {
	host := requestHostname(hostHeader)
	addr, err := netip.ParseAddr(host)
	return strings.EqualFold(host, "localhost") || (err == nil && addr.Unmap().IsLoopback())
}

func requestHostname(hostHeader string) string {
	reqHost := strings.TrimSpace(hostHeader)
	if h, _, err := net.SplitHostPort(reqHost); err == nil {
		reqHost = h
	}
	return strings.Trim(reqHost, "[]")
}

func isLANAddress(ip netip.Addr) bool {
	return ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

func allowsMCPAccess(r *http.Request, scope string) bool {
	if scope == config.MCPAccessRemote {
		return true
	}
	peer, ok := ParseClientIP(r)
	if !ok {
		return false
	}
	if peer.IsLoopback() && IsLoopbackHost(r.Host) {
		return true
	}
	if scope != config.MCPAccessLAN || (!peer.IsLoopback() && !isLANAddress(peer)) {
		return false
	}
	hostIP, err := netip.ParseAddr(requestHostname(r.Host))
	return err == nil && isLANAddress(hostIP.Unmap())
}

// IsTaskAuthorized 判断给定任务 ID 是否被允许由当前 MCP 权限触发或调参。
func IsTaskAuthorized(cfg config.MCPConfig, taskID string) bool {
	if PermissionRank(cfg.PermissionLevel) >= 3 {
		return true
	}
	for _, id := range cfg.AllowedTaskIDs {
		if id == taskID {
			return true
		}
	}
	return false
}

// OpenAuthorizedPath 对原始路径进行授权目录匹配、实际目标最长前缀二次匹配与重解析点校验，
// 并返回受 *os.Root 锚定的统一访问句柄，消除校验路径与打开文件之间的时间差与目录降权绕过。
func OpenAuthorizedPath(cfg config.MCPConfig, rawPath string, needWrite bool, protectedRead []string, protectedWrite []string) (*AuthorizedPath, error) {
	cleaned := filepath.Clean(strings.TrimSpace(rawPath))
	if cleaned == "" || cleaned == "." || !filepath.IsAbs(cleaned) {
		return nil, fmt.Errorf("路径必须为绝对路径: %q", rawPath)
	}

	rank := PermissionRank(cfg.PermissionLevel)
	if rank < 3 {
		if matchesProtected(cleaned, protectedRead) {
			return nil, fmt.Errorf("当前权限等级 (%s) 禁止访问受保护配置文件", cfg.PermissionLevel)
		}
		if needWrite && matchesProtected(cleaned, protectedWrite) {
			return nil, fmt.Errorf("当前权限等级 (%s) 禁止修改受保护文件或任务程序目录", cfg.PermissionLevel)
		}
	}

	lexPolicy, lexRoot, ok := longestMatchingDir(cfg.Directories, cleaned, false)
	if !ok {
		return nil, fmt.Errorf("路径不在 MCP 授权目录内: %s", cleaned)
	}
	if needWrite && !strings.EqualFold(lexPolicy.Mode, "rw") {
		return nil, fmt.Errorf("目录 %s 仅配置为只读 (ro)，禁止写入", lexRoot)
	}

	// 解析目标实际路径：Windows 验证全链无重解析点；非 Windows 解析符号链接后按实际路径复核规则，并禁止跨规则符号链接写入。
	existingTarget := deepestExistingPath(cleaned, lexRoot)
	var actualPolicy config.MCPDirPolicy
	var actualRoot string
	var realTarget string
	if runtime.GOOS == "windows" {
		if err := winsec.CheckReparsePointChain(lexRoot, existingTarget); err != nil {
			return nil, err
		}
		actualPolicy, actualRoot, realTarget = lexPolicy, lexRoot, cleaned
	} else {
		evalLexRoot, err := filepath.EvalSymlinks(lexRoot)
		if err != nil {
			return nil, fmt.Errorf("解析授权根目录失败 (%s): %w", lexRoot, err)
		}
		evalExisting, err := filepath.EvalSymlinks(existingTarget)
		if err != nil {
			return nil, fmt.Errorf("解析目标路径失败 (%s): %w", existingTarget, err)
		}
		relTail, err := filepath.Rel(existingTarget, cleaned)
		if err != nil {
			return nil, fmt.Errorf("解析目标相对路径失败: %w", err)
		}
		if relTail == "." {
			realTarget = evalExisting
		} else {
			realTarget = filepath.Join(evalExisting, relTail)
		}

		actualPolicy, actualRoot, ok = longestMatchingDir(cfg.Directories, realTarget, true)
		if !ok {
			return nil, fmt.Errorf("真实路径未落入 MCP 授权目录: %s", realTarget)
		}
		if needWrite {
			if !strings.EqualFold(actualPolicy.Mode, "rw") {
				return nil, fmt.Errorf("目录 %s 仅配置为只读 (ro)，禁止写入", actualRoot)
			}
			if !sameNormalizedPath(evalLexRoot, actualRoot) {
				return nil, fmt.Errorf("拒绝跨授权目录规则的符号链接写入: %s", cleaned)
			}
		}
		if rank < 3 && matchesProtected(realTarget, protectedRead) {
			return nil, fmt.Errorf("真实路径指向受保护配置文件")
		}
	}

	// os.Root 仅锚定顶层根目录边界：写入时要求命中的 rw 根自身独立，不得包含更细的 ro 规则或（L3 以下）受保护文件。
	if needWrite {
		for _, d := range cfg.Directories {
			if strings.EqualFold(d.Mode, "rw") {
				continue
			}
			roRoot := filepath.Clean(strings.TrimSpace(d.Path))
			if roRoot == "" || !filepath.IsAbs(roRoot) {
				continue
			}
			if runtime.GOOS != "windows" {
				if evalRO, err := filepath.EvalSymlinks(roRoot); err == nil {
					roRoot = evalRO
				}
			}
			if isWithinPath(actualRoot, roRoot) {
				return nil, fmt.Errorf("可写目录 %s 包含只读策略 %s，禁止写入（请将 rw 配置为独立目录）", actualRoot, roRoot)
			}
		}
		if rank < 3 && (rootOverlapsProtected(actualRoot, protectedRead) || rootOverlapsProtected(actualRoot, protectedWrite)) {
			return nil, fmt.Errorf("当前权限等级 (%s) 禁止写入与受保护文件或任务程序目录重叠的授权目录 (%s)", cfg.PermissionLevel, actualRoot)
		}
	}

	rel, err := filepath.Rel(actualRoot, realTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("真实路径越界: %s 不在 %s 内", realTarget, actualRoot)
	}
	relSlash := filepath.ToSlash(rel)

	root, err := os.OpenRoot(actualRoot)
	if err != nil {
		return nil, fmt.Errorf("打开授权根目录失败 (%s): %w", actualRoot, err)
	}

	return &AuthorizedPath{
		Root:       root,
		Rel:        relSlash,
		RootPath:   actualRoot,
		TargetPath: realTarget,
	}, nil
}

func longestMatchingDir(dirs []config.MCPDirPolicy, target string, resolveSymlinks bool) (config.MCPDirPolicy, string, bool) {
	bestIdx := -1
	bestLen := -1
	bestRoot := ""
	for i, d := range dirs {
		root := filepath.Clean(strings.TrimSpace(d.Path))
		if root == "" || !filepath.IsAbs(root) {
			continue
		}
		if resolveSymlinks {
			if evalRoot, err := filepath.EvalSymlinks(root); err == nil {
				root = evalRoot
			}
		}
		if isWithinPath(root, target) && (len(root) > bestLen || (len(root) == bestLen && !strings.EqualFold(d.Mode, "rw"))) {
			bestLen = len(root)
			bestIdx = i
			bestRoot = root
		}
	}
	if bestIdx < 0 {
		return config.MCPDirPolicy{}, "", false
	}
	return dirs[bestIdx], bestRoot, true
}

func deepestExistingPath(target, stopAt string) string {
	cur := target
	for {
		if _, err := os.Lstat(cur); err == nil {
			return cur
		} else if !errors.Is(err, os.ErrNotExist) {
			return cur
		}
		if sameNormalizedPath(cur, stopAt) {
			return stopAt
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return stopAt
		}
		cur = parent
	}
}

// taskProgramDirs 保护任务的有效工作目录、程序目录及可识别的独立脚本目录。
func taskProgramDirs(tasks []*config.TaskConfig) []string {
	var dirs []string
	addProgramDir := func(program string) {
		absolute, err := filepath.Abs(program)
		if err != nil {
			return
		}
		dirs = append(dirs, filepath.Dir(absolute))
		if resolved, err := filepath.EvalSymlinks(absolute); err == nil && !sameNormalizedPath(absolute, resolved) {
			dirs = append(dirs, filepath.Dir(resolved))
		}
	}

	for _, task := range tasks {
		program := strings.Trim(strings.TrimSpace(task.Executable), `"'`)
		if program == "" {
			continue
		}
		workDir := strings.Trim(strings.TrimSpace(task.WorkingDir), `"'`)
		if workDir == "" {
			workDir = filepath.Dir(program)
		}
		dirs = append(dirs, workDir)
		if filepath.IsAbs(program) {
			addProgramDir(program)
		} else if filepath.Base(program) != program {
			addProgramDir(filepath.Join(workDir, program))
		} else if resolved, err := exec.LookPath(program); err == nil {
			addProgramDir(resolved)
		}

		for _, arg := range task.Args {
			script := strings.Trim(strings.TrimSpace(arg), `"'`)
			if strings.HasPrefix(script, "-") {
				continue
			}
			switch strings.ToLower(filepath.Ext(script)) {
			case ".bat", ".cmd", ".ps1", ".py", ".pyw", ".sh", ".bash", ".zsh", ".js", ".mjs", ".cjs", ".rb", ".pl", ".php", ".lua", ".vbs", ".wsf":
				if !filepath.IsAbs(script) {
					script = filepath.Join(workDir, script)
				}
				addProgramDir(script)
			}
		}
	}
	return dirs
}

func matchesProtected(candidate string, protected []string) bool {
	for _, p := range protected {
		cleanP := filepath.Clean(strings.TrimSpace(p))
		if cleanP == "" {
			continue
		}
		if resolved, err := filepath.EvalSymlinks(cleanP); err == nil {
			cleanP = resolved
		}
		if sameNormalizedPath(candidate, cleanP) || isWithinPath(cleanP, candidate) {
			return true
		}
	}
	return false
}

func rootOverlapsProtected(root string, protected []string) bool {
	for _, p := range protected {
		cleanP := filepath.Clean(strings.TrimSpace(p))
		if cleanP == "" {
			continue
		}
		if resolved, err := filepath.EvalSymlinks(cleanP); err == nil {
			cleanP = resolved
		}
		if isWithinPath(root, cleanP) || isWithinPath(cleanP, root) {
			return true
		}
	}
	return false
}

func isWithinPath(root, target string) bool {
	absRoot, err := filepath.Abs(filepath.Clean(root))
	if err != nil {
		return false
	}
	absTarget, err := filepath.Abs(filepath.Clean(target))
	if err != nil {
		return false
	}
	if runtime.GOOS == "windows" {
		r := strings.ToLower(absRoot)
		t := strings.ToLower(absTarget)
		rel, err := filepath.Rel(r, t)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func sameNormalizedPath(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}
