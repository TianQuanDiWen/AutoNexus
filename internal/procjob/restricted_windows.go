//go:build windows

package procjob

import (
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	flagDisableMaxPrivilege = 0x1
	flagWriteRestricted     = 0x8
	mediumIntegrityRID      = uint32(0x2000)
)

var (
	advapi32                = windows.NewLazySystemDLL("advapi32.dll")
	procCreateRestrictedTok = advapi32.NewProc("CreateRestrictedToken")
)

// BuildRestrictedToken 基于当前进程令牌派生一个“禁用管理员组 + 最高 Medium 完整性（高于 Medium 时降至 Medium，保留更低完整性）+ WRITE_RESTRICTED”的受限主令牌。
// 受限 SID 仅包含 BUILTIN\Users、Everyone 与当前 Logon SID（不含当前桌面用户个人 SID 与 Authenticated Users），
// 从而阻止子进程写入个人目录或 D:\ 默认 Authenticated Users:M 目录，同时允许向标记为 Logon SID 可写的专用作业目录输出产物。
func BuildRestrictedToken() (windows.Token, error) {
	var procTok windows.Token
	err := windows.OpenProcessToken(
		windows.CurrentProcess(),
		windows.TOKEN_DUPLICATE|windows.TOKEN_ASSIGN_PRIMARY|windows.TOKEN_QUERY|windows.TOKEN_ADJUST_DEFAULT,
		&procTok,
	)
	if err != nil {
		return 0, fmt.Errorf("OpenProcessToken failed: %w", err)
	}
	defer procTok.Close()

	adminSID, err := windows.StringToSid("S-1-5-32-544")
	if err != nil {
		return 0, err
	}
	disable := []windows.SIDAndAttributes{{Sid: adminSID, Attributes: 0}}

	usersSID, err := windows.StringToSid("S-1-5-32-545")
	if err != nil {
		return 0, err
	}
	everyoneSID, err := windows.StringToSid("S-1-1-0")
	if err != nil {
		return 0, err
	}
	logonSID, err := findLogonSID(procTok)
	if err != nil {
		return 0, err
	}
	restrict := []windows.SIDAndAttributes{
		{Sid: usersSID},
		{Sid: everyoneSID},
		{Sid: logonSID},
	}

	var restricted windows.Token
	r1, _, callErr := procCreateRestrictedTok.Call(
		uintptr(procTok),
		uintptr(flagDisableMaxPrivilege|flagWriteRestricted),
		uintptr(len(disable)),
		uintptr(unsafe.Pointer(&disable[0])),
		0, 0,
		uintptr(len(restrict)),
		uintptr(unsafe.Pointer(&restrict[0])),
		uintptr(unsafe.Pointer(&restricted)),
	)
	runtime.KeepAlive(disable)
	runtime.KeepAlive(restrict)
	if r1 == 0 {
		return 0, fmt.Errorf("CreateRestrictedToken failed: %w", callErr)
	}

	curRID, err := getTokenIntegrityRID(restricted)
	if err != nil {
		_ = restricted.Close()
		return 0, fmt.Errorf("读取派生令牌完整性失败: %w", err)
	}
	if curRID > mediumIntegrityRID {
		medSID, err := windows.StringToSid("S-1-16-8192")
		if err != nil {
			_ = restricted.Close()
			return 0, err
		}
		tml := windows.Tokenmandatorylabel{
			Label: windows.SIDAndAttributes{
				Sid:        medSID,
				Attributes: windows.SE_GROUP_INTEGRITY,
			},
		}
		if err := windows.SetTokenInformation(
			restricted,
			windows.TokenIntegrityLevel,
			(*byte)(unsafe.Pointer(&tml)),
			tml.Size(),
		); err != nil {
			_ = restricted.Close()
			return 0, fmt.Errorf("SetTokenInformation(Medium) failed: %w", err)
		}
		runtime.KeepAlive(medSID)
		runtime.KeepAlive(tml)
	}
	return restricted, nil
}

func getTokenIntegrityRID(tok windows.Token) (uint32, error) {
	var needed uint32
	_ = windows.GetTokenInformation(tok, windows.TokenIntegrityLevel, nil, 0, &needed)
	if needed == 0 {
		return 0, errors.New("TokenIntegrityLevel size is 0")
	}
	buf := make([]byte, needed)
	if err := windows.GetTokenInformation(tok, windows.TokenIntegrityLevel, &buf[0], needed, &needed); err != nil {
		return 0, err
	}
	tml := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&buf[0]))
	if tml.Label.Sid == nil {
		return 0, errors.New("TokenIntegrityLevel SID is nil")
	}
	count := tml.Label.Sid.SubAuthorityCount()
	if count == 0 {
		runtime.KeepAlive(buf)
		return 0, errors.New("TokenIntegrityLevel SID has no subauthorities")
	}
	rid := tml.Label.Sid.SubAuthority(uint32(count - 1))
	runtime.KeepAlive(buf)
	return rid, nil
}

// ApplyRestrictedToken 为 exec.Cmd 注入受限主令牌，并返回必须在进程启动后释放句柄的清理函数。
func ApplyRestrictedToken(cmd *exec.Cmd) (func(), error) {
	tok, err := BuildRestrictedToken()
	if err != nil {
		return nil, err
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Token = syscall.Token(tok)
	// DETACHED_PROCESS 避免降权子进程（Medium）尝试挂载到高权限父进程的 High 完整性 conhost.exe 导致 0xC0000142
	cmd.SysProcAttr.CreationFlags |= windows.DETACHED_PROCESS
	return func() {
		_ = tok.Close()
	}, nil
}

func findLogonSID(tok windows.Token) (*windows.SID, error) {
	groups, err := tok.GetTokenGroups()
	if err != nil {
		return nil, fmt.Errorf("GetTokenGroups failed: %w", err)
	}
	for _, g := range groups.AllGroups() {
		if g.Attributes&windows.SE_GROUP_LOGON_ID != 0 {
			return g.Sid, nil
		}
	}
	return nil, errors.New("当前进程令牌中未找到 Logon SID")
}
