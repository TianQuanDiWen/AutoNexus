package desktop

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"autonexus/internal/config"
	"autonexus/internal/procjob"
	"autonexus/internal/winsec"
	"golang.org/x/sys/windows"
)

func (a *App) bindLogonStartup() {
	origin := consoleOrigin(a.cfg.URL)
	inFlight := false // WebView 绑定和 Dispatch 回调都在窗口线程执行。
	_ = a.w.Bind("__autonexusLogonStartup", func(token, requestID string, enabled *bool) error {
		if a.sessionToken == "" || subtle.ConstantTimeCompare([]byte(token), []byte(a.sessionToken)) != 1 {
			return errors.New("开机自启仅能从本机桌面设置修改")
		}
		if inFlight {
			return errors.New("正在处理开机自启，请稍后再试")
		}
		inFlight = true
		if enabled != nil && *enabled && !a.confirmLogonRisk() {
			inFlight = false
			return errors.New("已取消登录自启")
		}
		go func() {
			var status string
			var binding logonBinding
			var err error
			restart := false
			if enabled != nil && *enabled {
				register := func() error {
					if err := updateLogonTask("enable", a.cfg.ConfigPath, a.cfg.PortOverride); err != nil {
						return err
					}
					status = "on"
					binding = logonBinding{Config: a.cfg.ConfigPath, Port: a.cfg.PortOverride}
					return nil
				}
				if windows.GetCurrentProcessToken().IsElevated() {
					err = register()
				} else {
					err = a.cfg.OnRestart(register)
					restart = err == nil
				}
			} else {
				status, binding, err = updateLogonStartup(enabled)
			}
			result := map[string]string{"id": requestID, "status": status}
			if status == "on" {
				result["binding"] = binding.description()
			}
			if err != nil {
				result["error"] = err.Error()
			}
			payload, _ := json.Marshal(result)
			a.w.Dispatch(func() {
				inFlight = false
				if activeApp.Load() == a {
					a.w.Eval(fmt.Sprintf(
						"if(window===window.top&&location.origin===%q){window.dispatchEvent(new CustomEvent('autonexus:logon-startup',{detail:%s}));}",
						origin, payload))
					if restart {
						a.Exit()
					}
				}
			})
		}()
		return nil
	})
}

// 开启自启只检查风险，不修改文件或目录权限。
func (a *App) confirmLogonRisk() bool {
	exe, err := os.Executable()
	if err == nil {
		err = logonPathRisk(exe, a.cfg.ConfigPath)
	}
	if err == nil {
		return true
	}
	title := windows.StringToUTF16Ptr("管理员登录自启风险")
	message := windows.StringToUTF16Ptr("当前 EXE、配置或父目录可能被普通权限修改，或无法确认其权限。开启后，修改这些文件或外部任务依赖可能导致登录时以管理员权限执行非预期内容。AutoNexus 不修改 ACL、不迁移文件，也不提供本地提权隔离。\n\n" + err.Error() + "\n\n确认信任这些文件并继续？")
	result, _, _ := procMessageBoxW.Call(a.hwnd, uintptr(unsafe.Pointer(message)), uintptr(unsafe.Pointer(title)), 0x4|0x30|0x100)
	return result == 6
}

func logonPathRisk(paths ...string) error {
	for _, path := range paths {
		if err := winsec.CheckReparsePointChain(filepath.VolumeName(path)+string(filepath.Separator), path); err != nil {
			return err
		}
		parent := filepath.Dir(path)
		for p := path; ; p = filepath.Dir(p) {
			if err := checkProtectedACL(p, p != path && p != parent); err != nil {
				return err
			}
			if filepath.Dir(p) == p {
				break
			}
		}
	}
	return nil
}

// 仅检查 AutoNexus 自身目录和执行文件的 ACL，不检查外部任务。
func checkProtectedACL(path string, ancestor bool) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	trusted := func(sid *windows.SID) bool {
		return sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) || sid.IsWellKnown(windows.WinLocalSystemSid) ||
			sid.String() == "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464" // Windows 模块安装服务
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil {
		return fmt.Errorf("缺少受保护 ACL: %s", path)
	}
	ownerRestricted := false
	const readOnly = windows.FILE_GENERIC_READ | windows.FILE_GENERIC_EXECUTE | windows.GENERIC_READ | windows.GENERIC_EXECUTE
	// 上级目录仅检查可替换子目录或修改权限的能力；创建无关兄弟目录并不构成此风险。
	writeMask := ^windows.ACCESS_MASK(readOnly)
	if ancestor {
		writeMask = windows.DELETE | 0x40 /* FILE_DELETE_CHILD */ | windows.WRITE_DAC | windows.WRITE_OWNER | windows.GENERIC_ALL
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil {
			return err
		}
		inheritOnly := ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0
		if inheritOnly || ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return fmt.Errorf("无法确认 ACL: %s", path)
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if trusted(sid) {
			continue
		}
		if sid.String() == "S-1-3-4" && ace.Mask&^windows.READ_CONTROL == 0 {
			ownerRestricted = true
			continue
		}
		if ace.Mask&writeMask != 0 {
			return fmt.Errorf("普通权限可能修改路径: %s", path)
		}
	}
	if !trusted(owner) && !ownerRestricted {
		return fmt.Errorf("路径所有者可修改 ACL: %s", path)
	}
	return nil
}

// 复用 UAC 工作进程，等待操作结果而非接替实例。
func runElevatedLogon(exe string, args []string) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	_, err = runPowerShell(context.Background(), `
$ErrorActionPreference = 'Stop'
$p = Start-Process -FilePath $env:AUTONEXUS_UAC_EXE -ArgumentList $env:AUTONEXUS_UAC_ARGS -WorkingDirectory $env:AUTONEXUS_UAC_CWD -Verb RunAs -PassThru
$p.WaitForExit()
exit $p.ExitCode
`, "AUTONEXUS_UAC_EXE="+exe, "AUTONEXUS_UAC_ARGS="+windows.ComposeCommandLine(args), "AUTONEXUS_UAC_CWD="+cwd)
	return err
}

type logonBinding struct {
	Config string
	Port   int
}

func (b logonBinding) description() string {
	if b.Port > 0 {
		return fmt.Sprintf("配置：%s；端口：%d（指定）", b.Config, b.Port)
	}
	port, err := config.ReadStartupPort(b.Config)
	if err != nil {
		return "配置：" + b.Config + "；端口：读取配置（当前无法读取）"
	}
	return fmt.Sprintf("配置：%s；端口：%d（读取配置）", b.Config, port)
}

func updateLogonStartup(enabled *bool) (string, logonBinding, error) {
	var binding logonBinding
	if enabled == nil {
		status, err := queryLogon("status")
		if err != nil {
			return "", binding, fmt.Errorf("无法读取当前账号登录任务状态：%w", err)
		}
		if status == "off" {
			return status, binding, nil
		}
		if err := json.Unmarshal([]byte(status), &binding); err != nil {
			return "", binding, err
		}
		return "on", binding, nil
	}
	if err := updateLogonTask("disable", "", 0); err != nil {
		return "", binding, err
	}
	return "off", binding, nil
}

func updateLogonTask(action, configPath string, portOverride int) error {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return err
	}
	sid := user.User.Sid.String()
	if action == "disable" || token.IsElevated() {
		status, err := changeLogonTask(action, configPath, portOverride, sid)
		if err != nil || status != "denied" {
			return err
		}
		if token.IsElevated() {
			return errors.New("没有修改登录任务的权限")
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return runElevatedLogon(exe, []string{"-logon-action", action, "-logon-user", sid, "-config", configPath, "-port", strconv.Itoa(portOverride)})
}

// ChangeLogon 在一次 UAC 授权后仅修改当前账号的任务。
func ChangeLogon(action, configPath string, portOverride int, sid string) error {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return err
	}
	if !token.IsElevated() || sid != user.User.Sid.String() {
		return errors.New("请使用当前账号的管理员权限修改登录自启")
	}
	status, err := changeLogonTask(action, configPath, portOverride, sid)
	if err == nil && status == "denied" {
		return errors.New("没有修改登录任务的权限")
	}
	return err
}

func changeLogonTask(action, configPath string, portOverride int, sid string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	doc := ""
	switch action {
	case "enable":
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		doc = buildLogonTaskXML(exe, configPath, cwd, portOverride, sid)
	case "disable":
	default:
		return "", errors.New("无效的登录任务操作")
	}
	return runLogonStartup(action, doc, sid, exe)
}

func queryLogon(action string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", err
	}
	return runLogonStartup(action, "", user.User.Sid.String(), exe)
}

// StartRegisteredLogon 复用当前 EXE 的有效登录任务及其实际配置。
func StartRegisteredLogon() (port int, attempted bool, err error) {
	return logonRunResult(queryLogon("run"))
}

// Run 前先输出并刷新标记；发出请求后即使超时也不能盲目再次启动。
func logonRunResult(output string, err error) (int, bool, error) {
	output = strings.ReplaceAll(output, "\r\n", "\n")
	_, payload, attempted := strings.Cut("\n"+output+"\n", "\nrun-requested\n")
	if err != nil {
		return 0, attempted, err
	}
	if output == "off" {
		return 0, false, nil
	}
	if !attempted {
		return 0, false, errors.New("无法读取 Windows 登录任务")
	}
	var task logonBinding
	if err := json.Unmarshal([]byte(payload), &task); err != nil {
		return 0, true, err
	}
	if task.Port > 0 {
		return task.Port, true, nil
	}
	port, err := config.ReadStartupPort(task.Config)
	return port, true, err
}

func runPowerShell(ctx context.Context, script string, env ...string) (string, error) {
	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		return "", err
	}
	powershell := filepath.Join(systemDir, "WindowsPowerShell", "v1.0", "powershell.exe")
	cmd := exec.CommandContext(ctx, powershell, "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.Dir = systemDir
	cmd.Env = append(os.Environ(), "PSModulePath="+filepath.Join(filepath.Dir(powershell), "Modules"))
	cmd.Env = append(cmd.Env, env...)
	procjob.HideConsole(cmd)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return strings.TrimSpace(string(output)), fmt.Errorf("Windows 登录自启操作失败: %w %s", err, strings.TrimSpace(string(output)))
	}
	return strings.TrimSpace(string(output)), nil
}

func runLogonStartup(action, doc, sid, exe string) (string, error) {
	ctx := context.Background()
	if action == "status" || action == "run" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	status, err := runPowerShell(ctx, logonStartupScript,
		"AUTONEXUS_LOGON_XML="+doc, "AUTONEXUS_LOGON_NAME=AutoNexus-"+sid, "AUTONEXUS_LOGON_ACTION="+action,
		"AUTONEXUS_LOGON_SID="+sid, "AUTONEXUS_LOGON_EXE="+exe)
	if err != nil || action == "run" {
		return status, err
	}
	if action == "status" && strings.HasPrefix(status, "{") || action == "disable" && status == "denied" {
		return status, nil
	}
	switch status {
	case "off", "on":
		if action == "enable" && status != "on" {
			return "", errors.New("未成功启用 Windows 登录任务")
		}
		return status, nil
	default:
		return "", errors.New("无法读取 Windows 开机自启状态")
	}
}

func logonArgs(configPath string, portOverride int) []string {
	args := []string{"-no-elevate", "-start-in-tray", "-config", configPath}
	if portOverride > 0 {
		args = append(args, "-port", fmt.Sprint(portOverride))
	}
	return args
}

func buildLogonTaskXML(exe, configPath, cwd string, portOverride int, sid string) string {
	return logonTaskXML(sid, exe, windows.ComposeCommandLine(logonArgs(configPath, portOverride)), cwd)
}

const logonStartupScript = `
[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)
$ErrorActionPreference = 'Stop'
$scheduler = New-Object -ComObject Schedule.Service
$scheduler.Connect()
$folder = $scheduler.GetFolder('\')
$name = $env:AUTONEXUS_LOGON_NAME
$action = $env:AUTONEXUS_LOGON_ACTION
$task = $null
try {
    $task = $folder.GetTask($name)
} catch {
    $hr = @($_.Exception.HResult, $_.Exception.GetBaseException().HResult)
    if ($action -eq 'disable' -and $hr -contains -2147024891) { 'denied'; return }
    if ($hr -notcontains -2147024894) { throw }
}
if ($action -eq 'run' -or $action -eq 'status') {
    if ($null -eq $task -or -not $task.Enabled) { 'off'; return }
    $def = $task.Definition
    $principal = $def.Principal
    $sid = $env:AUTONEXUS_LOGON_SID
    function AccountSid($user) {
        if ($user -match '^S-1-') { return $user }
        if ($user) { return ([System.Security.Principal.NTAccount]$user).Translate([System.Security.Principal.SecurityIdentifier]).Value }
    }
    if ((AccountSid $principal.UserId) -ne $sid -or $principal.LogonType -ne 3 -or $principal.RunLevel -ne 1 -or
        $def.Actions.Count -ne 1 -or $def.Triggers.Count -ne 1 -or -not $def.Settings.AllowDemandStart) {
        'off'; return
    }
    $trigger = $def.Triggers.Item(1)
    if ($trigger.Type -ne 9 -or -not $trigger.Enabled -or (AccountSid $trigger.UserId) -ne $sid) {
        'off'; return
    }
    $exec = $def.Actions.Item(1)
    $pattern = '^-no-elevate -start-in-tray -config (?:"([^"]+)"|([^ ]+))(?: -port ([0-9]+))?$'
    if ($exec.Type -ne 0 -or $exec.Path -ne $env:AUTONEXUS_LOGON_EXE -or $exec.Arguments -notmatch $pattern) {
        'off'; return
    }
    $config = $Matches[1]
    if (-not $config) { $config = $Matches[2] }
    $port = 0
    if ($Matches[3]) { $port = [int]$Matches[3] }
    if (-not [IO.Path]::IsPathRooted($config) -or $port -gt 65535 -or -not [IO.File]::Exists($config)) { 'off'; return }
    if ($action -eq 'run') {
        # 先刷新标记，区分查询失败与 Run 请求结果不明。
        [Console]::WriteLine('run-requested')
        [Console]::Out.Flush()
        $null = $task.Run($null)
    }
    @{Config=$config; Port=$port} | ConvertTo-Json -Compress
    return
}
if ($action -eq 'enable') {
    # 当前普通账号仅可读取和运行任务，管理员和 SYSTEM 才可修改。
    $sddl = 'O:BAG:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;RC;;;S-1-3-4)(A;;FRFX;;;' + $env:AUTONEXUS_LOGON_SID + ')'
    $null = $folder.RegisterTask($name, $env:AUTONEXUS_LOGON_XML, 22, $null, $null, 3, $sddl)
    'on'
    return
}
if ($action -eq 'disable' -and $null -ne $task) {
    try { $folder.DeleteTask($name, 0) }
    catch {
        if (@($_.Exception.HResult, $_.Exception.GetBaseException().HResult) -contains -2147024891) { 'denied'; return }
        throw
    }
    $task = $null
}
'off'
`

func logonTaskXML(userSID, exe, args, cwd string) string {
	escaped := func(value string) string {
		var out bytes.Buffer
		_ = xml.EscapeText(&out, []byte(value))
		return out.String()
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <Triggers><LogonTrigger><UserId>%[1]s</UserId></LogonTrigger></Triggers>
  <Principals>
    <Principal id="User">
      <UserId>%[1]s</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>HighestAvailable</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <Enabled>true</Enabled>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
  </Settings>
  <Actions Context="User">
    <Exec>
      <Command>%[2]s</Command>
      <Arguments>%[3]s</Arguments>
      <WorkingDirectory>%[4]s</WorkingDirectory>
    </Exec>
  </Actions>
</Task>`, userSID, escaped(exe), escaped(args), escaped(cwd))
}
