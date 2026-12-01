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
	"strings"
	"time"

	"autonexus/internal/procjob"
	"golang.org/x/sys/windows"
)

func (a *App) bindLogonStartup() {
	origin := consoleOrigin(a.cfg.URL)
	inFlight := false // WebView 绑定和 Dispatch 回调都在窗口线程执行。
	_ = a.w.Bind("__autonexusLogonStartup", func(token, requestID string, enabled *bool) error {
		if subtle.ConstantTimeCompare([]byte(token), []byte(a.sessionToken)) != 1 {
			return errors.New("开机自启仅能从本机桌面设置修改")
		}
		if inFlight {
			return errors.New("正在处理开机自启，请稍后再试")
		}
		inFlight = true
		go func() {
			status, err := updateLogonStartup(a.cfg.ConfigPath, a.cfg.PortOverride, enabled)
			result := map[string]string{"id": requestID, "status": status}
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
				}
			})
		}()
		return nil
	})
}

func updateLogonStartup(configPath string, portOverride int, enabled *bool) (string, error) {
	var root string
	if enabled == nil || *enabled {
		var err error
		root, configPath, err = protectedDeployment(configPath)
		if err != nil {
			return "", err
		}
	}
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return "", err
	}
	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		return "", err
	}

	sid := user.User.Sid.String()
	action, doc := "status", ""
	if enabled != nil {
		action = "disable"
		if *enabled {
			if !token.IsElevated() {
				return "", errors.New("请以管理员身份打开 AutoNexus，再开启登录自启")
			}
			action = "enable"
			doc = buildLogonTaskXML(root, configPath, portOverride, sid)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	powershell := filepath.Join(systemDir, "WindowsPowerShell", "v1.0", "powershell.exe")
	cmd := exec.CommandContext(ctx, powershell, "-NoProfile", "-NonInteractive", "-Command", logonStartupScript)
	// 此调用可能以管理员权限执行，任务定义只通过内存传递。
	cmd.Env = append(os.Environ(), "AUTONEXUS_LOGON_XML="+doc, "AUTONEXUS_LOGON_NAME=AutoNexus-"+sid, "AUTONEXUS_LOGON_ACTION="+action)
	procjob.HideConsole(cmd)
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return "", fmt.Errorf("等待 Windows 任务计划程序响应超时")
	}
	if err != nil {
		return "", fmt.Errorf("Windows 任务计划程序操作失败 (%w)", err)
	}
	switch status := strings.TrimSpace(string(output)); status {
	case "off", "on":
		return status, nil
	default:
		return "", fmt.Errorf("无法读取 Windows 开机自启状态")
	}
}

func buildLogonTaskXML(root, configPath string, portOverride int, sid string) string {
	args := []string{"-no-elevate", "-start-in-tray", "-config", configPath}
	if portOverride > 0 {
		args = append(args, "-port", fmt.Sprint(portOverride))
	}
	return logonTaskXML(sid, filepath.Join(root, "autonexus.exe"), windows.ComposeCommandLine(args), root)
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
if ($action -eq 'enable') {
    # 创建或更新任务，使用交互式登录令牌（TASK_CREATE_OR_UPDATE、TASK_LOGON_INTERACTIVE_TOKEN）。
    $task = $folder.RegisterTask($name, $env:AUTONEXUS_LOGON_XML, 6, $null, $null, 3, $null)
} else {
    try {
        $task = $folder.GetTask($name)
    } catch {
        if ($_.Exception.HResult -ne -2147024894 -and $_.Exception.InnerException.HResult -ne -2147024894) { throw }
    }
}
if ($action -eq 'disable' -and $null -ne $task) {
    $folder.DeleteTask($name, 0)
    $task = $null
}
if ($null -eq $task -or -not $task.Enabled) { 'off' }
else { 'on' }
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
