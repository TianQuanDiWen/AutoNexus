package executor

import (
	"bufio"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"autonexus/internal/config"
	"autonexus/internal/procjob"
)

// TaskResult 任务执行结果报告
type TaskResult struct {
	TaskID   string        `json:"task_id"`
	Success  bool          `json:"success"`
	ExitCode int           `json:"exit_code"`
	Duration time.Duration `json:"duration"`
	ErrorMsg string        `json:"error_msg,omitempty"`
}

// Runner 负责单项任务的安全隔离执行与管道流式消费
type Runner struct {
	broadcaster *Broadcaster
}

// NewRunner 创建任务运行器
func NewRunner(b *Broadcaster) *Runner {
	return &Runner{broadcaster: b}
}

// Run 在独立进程作业中运行单个任务。
func (r *Runner) Run(ctx context.Context, task *config.TaskConfig) (res *TaskResult) {
	startTime := time.Now()
	res = &TaskResult{
		TaskID:   task.ID,
		Success:  false,
		ExitCode: -1,
	}

	if ctx.Err() != nil {
		res.ErrorMsg = "任务已在启动前取消"
		res.Duration = time.Since(startTime)
		return res
	}

	r.broadcaster.StartTaskSessionWithOptions(task.ID, !task.SkipFileLog)
	defer r.broadcaster.EndTaskSession(task.ID)

	// 1. 提前剥离可执行文件路径与工作目录外层多余引号
	exePath := strings.Trim(strings.TrimSpace(task.Executable), `"'`)
	workingDir := strings.Trim(strings.TrimSpace(task.WorkingDir), `"'`)

	r.broadcaster.EmitSystemLog(task.ID, fmt.Sprintf(">>> 准备启动任务 [%s] (%s)", task.Name, exePath))

	// 解除 Windows 下载文件锁定，防止系统弹出 "打开文件 - 安全警告"
	// MCP 临时命令（SkipFileLog）与受限任务跳过该操作，避免额外修改目标文件 ADS。
	if runtime.GOOS == "windows" && !task.RestrictedToken && !task.SkipFileLog {
		_ = os.Remove(exePath + ":Zone.Identifier")
	}

	// 2. 创建专用 Win32 Job Object
	job, err := procjob.NewJob()
	if err != nil {
		res.ErrorMsg = fmt.Sprintf("创建 Win32 JobObject 失败: %v", err)
		r.broadcaster.EmitSystemLog(task.ID, res.ErrorMsg)
		res.Duration = time.Since(startTime)
		return res
	}
	defer func() {
		// 任务结束后务必关闭 Job 句柄，触发内核最终防线清理
		_ = job.Close()
	}()

	// 3. 准备执行命令（剥离命令行参数外层多余引号）
	cleanArgs := make([]string, len(task.Args))
	for i, arg := range task.Args {
		trimmed := strings.TrimSpace(arg)
		if len(trimmed) >= 2 && ((trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"') || (trimmed[0] == '\'' && trimmed[len(trimmed)-1] == '\'')) {
			cleanArgs[i] = trimmed[1 : len(trimmed)-1]
		} else {
			cleanArgs[i] = arg
		}
	}
	cmd := exec.CommandContext(ctx, exePath, cleanArgs...)
	commandName := filepath.Base(cmd.Path)
	isWindowsPowerShell := task.HideConsole && runtime.GOOS == "windows" &&
		(strings.EqualFold(commandName, "powershell.exe") || strings.EqualFold(commandName, "powershell"))
	decodeOEM := task.OutputEncoding == config.OutputEncodingOEM
	if task.HideConsole {
		procjob.HideConsole(cmd)
	}
	// 取消检查与已建管道清理交给 cmd.Start() 处理；启动后的进程树终止仍由 JobObject 控制。
	cmd.Cancel = nil
	if workingDir != "" {
		cmd.Dir = workingDir
	} else {
		cmd.Dir = filepath.Dir(exePath)
	}

	// 注入环境变量：若启用 MinimalEnv（受控任务）仅保留最小系统必需变量，避免泄露宿主敏感环境变量；
	// 同时注入 Python 无缓冲与 UTF-8 编码环境变量，并叠加 ExtraEnv（例如将 APPDATA/TEMP 重定向到受控作业目录）。
	cmd.Env = buildTaskEnv(task)

	if task.RestrictedToken {
		cleanupToken, err := procjob.ApplyRestrictedToken(cmd)
		if err != nil {
			res.ErrorMsg = fmt.Sprintf("创建受限执行令牌失败（已拒绝无降权启动）: %v", err)
			r.broadcaster.EmitSystemLog(task.ID, res.ErrorMsg)
			res.Duration = time.Since(startTime)
			return res
		}
		defer cleanupToken()
	}

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		res.ErrorMsg = fmt.Sprintf("获取 stdout 管道失败: %v", err)
		r.broadcaster.EmitSystemLog(task.ID, res.ErrorMsg)
		res.Duration = time.Since(startTime)
		return res
	}

	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		res.ErrorMsg = fmt.Sprintf("获取 stderr 管道失败: %v", err)
		r.broadcaster.EmitSystemLog(task.ID, res.ErrorMsg)
		res.Duration = time.Since(startTime)
		return res
	}

	// 3. 将子进程启动并立即加入内核作业对象
	if err := procjob.StartInJob(job, cmd); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			res.ErrorMsg = "任务已在启动前取消"
			r.broadcaster.EmitSystemLog(task.ID, "[中断] 收到取消信号，放弃启动子进程")
		} else {
			res.ErrorMsg = fmt.Sprintf("启动子进程或绑定 JobObject 失败: %v", err)
			r.broadcaster.EmitSystemLog(task.ID, res.ErrorMsg)
		}
		res.Duration = time.Since(startTime)
		return res
	}

	r.broadcaster.EmitSystemLog(task.ID, fmt.Sprintf("子进程已成功启动并纳管入 JobObject，PID: %d", cmd.Process.Pid))

	// 4. 异步独立消费 stdout/stderr 管道（防缓冲区死锁）
	var lastLogUnix atomic.Int64
	lastLogUnix.Store(time.Now().Unix())

	var pipeWg sync.WaitGroup
	pipeWg.Add(2)

	consumePipe := func(reader io.Reader, stream string) {
		defer pipeWg.Done()
		buf := bufio.NewReader(reader)
		pendingCLIXML := false
		emit := func(message string) {
			r.broadcaster.Broadcast(LogEntry{
				Timestamp: time.Now().Format("15:04:05.000"),
				TaskID:    task.ID,
				Stream:    stream,
				Message:   message,
			})
		}
		for {
			line, err := buf.ReadString('\n')
			if len(line) > 0 {
				lastLogUnix.Store(time.Now().Unix())
				line = strings.TrimRight(line, "\r\n")
				if decodeOEM {
					line = decodeWindowsOEM(line)
				}
				if isWindowsPowerShell && stream == "stderr" {
					if pendingCLIXML {
						pendingCLIXML = false
						if isProgressCLIXML(line) {
							if err != nil {
								break
							}
							continue
						}
						emit(powerShellCLIXMLHeader)
					}
					if line == powerShellCLIXMLHeader {
						pendingCLIXML = true
					} else {
						emit(line)
					}
				} else {
					emit(line)
				}
			}
			if err != nil {
				break
			}
		}
		if pendingCLIXML {
			emit(powerShellCLIXMLHeader)
		}
	}

	go consumePipe(stdoutPipe, "stdout")
	go consumePipe(stderrPipe, "stderr")

	// 5. 守护监控器（超时检测、静默卡死检测、外部中断）
	doneChan := make(chan error, 1)
	go func() {
		doneChan <- cmd.Wait()
	}()

	var maxTimeoutChan <-chan time.Time
	if task.TimeoutSeconds > 0 {
		timer := time.NewTimer(time.Duration(task.TimeoutSeconds) * time.Second)
		defer timer.Stop()
		maxTimeoutChan = timer.C
	}

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	var terminationReason string
	var stopping bool
	var killFallbackChan <-chan time.Time
	var killForcedGiveUpChan <-chan time.Time
	ctxDone := ctx.Done()

waitLoop:
	for {
		select {
		case err := <-doneChan:
			// 进程正常或异常退出了
			pipeWg.Wait() // 等待管道中的残余日志全部写完
			if err != nil {
				var exitErr *exec.ExitError
				if errors.As(err, &exitErr) {
					res.ExitCode = exitErr.ExitCode()
				} else {
					res.ExitCode = -1
				}
				if terminationReason != "" {
					res.ErrorMsg = terminationReason
				} else {
					res.ErrorMsg = fmt.Sprintf("进程异常退出: %v", err)
				}
			} else {
				res.Success = true
				res.ExitCode = 0
			}
			break waitLoop

		case <-ctxDone:
			if !stopping {
				stopping = true
				terminationReason = "用户手动触发急停 (Emergency Stop)"
				r.broadcaster.EmitSystemLog(task.ID, fmt.Sprintf("[中断] %s，正在强杀子进程树...", terminationReason))
				_ = job.Terminate(1)
				ctxDone = nil // 将已触发的 channel 置为 nil，彻底杜绝 closed channel 在 select 中持续就绪导致的空转刷屏
				killFallbackChan = time.After(3 * time.Second)
			}

		case <-maxTimeoutChan:
			if !stopping {
				stopping = true
				terminationReason = fmt.Sprintf("任务执行已达设定的最大时间上限 (%d 秒)，触发超时强杀", task.TimeoutSeconds)
				r.broadcaster.EmitSystemLog(task.ID, fmt.Sprintf("[超时] %s", terminationReason))
				_ = job.Terminate(1)
				maxTimeoutChan = nil
				killFallbackChan = time.After(3 * time.Second)
			}

		case <-ticker.C:
			// 静默卡死无日志检测 (No-log Timeout)
			if !stopping && task.NoLogTimeoutSeconds > 0 {
				elapsedSinceLog := time.Now().Unix() - lastLogUnix.Load()
				if elapsedSinceLog >= int64(task.NoLogTimeoutSeconds) {
					stopping = true
					terminationReason = fmt.Sprintf("检测到持续 %d 秒无任何日志输出（超过允许的 %d 秒），判定为静默假死", elapsedSinceLog, task.NoLogTimeoutSeconds)
					r.broadcaster.EmitSystemLog(task.ID, fmt.Sprintf("[假死] %s，强制终结...", terminationReason))
					_ = job.Terminate(1)
					killFallbackChan = time.After(3 * time.Second)
				}
			}

		case <-killFallbackChan:
			killFallbackChan = nil
			r.broadcaster.EmitSystemLog(task.ID, "[警告] 进程树未能通过 JobObject 及时退出，执行 cmd.Process.Kill() 强制兜底...")
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			killForcedGiveUpChan = time.After(2 * time.Second)

		case <-killForcedGiveUpChan:
			killForcedGiveUpChan = nil
			r.broadcaster.EmitSystemLog(task.ID, "[错误] 进程终结超时（可能因子孙进程残留继承管道句柄），已强制放弃等待并恢复调度")
			res.Success = false
			res.ExitCode = -1
			res.ErrorMsg = terminationReason + " (强制终结超时)"
			break waitLoop
		}
	}

	res.Duration = time.Since(startTime)
	if res.Success {
		r.broadcaster.EmitSystemLog(task.ID, fmt.Sprintf("<<< 任务 [%s] 执行成功完成，耗时: %s", task.Name, res.Duration.Round(time.Millisecond)))
	} else {
		r.broadcaster.EmitSystemLog(task.ID, fmt.Sprintf("<<< 任务 [%s] 执行终止，耗时: %s，原因: %s", task.Name, res.Duration.Round(time.Millisecond), res.ErrorMsg))
	}

	return res
}

const powerShellCLIXMLHeader = "#< CLIXML"

func isProgressCLIXML(line string) bool {
	if !strings.HasPrefix(line, "<Objs ") || !strings.HasSuffix(line, "</Objs>") {
		return false
	}
	var document struct {
		XMLName xml.Name `xml:"http://schemas.microsoft.com/powershell/2004/04 Objs"`
		Entries []struct {
			XMLName xml.Name
			Stream  string `xml:"S,attr"`
		} `xml:",any"`
	}
	if xml.Unmarshal([]byte(line), &document) != nil || len(document.Entries) == 0 {
		return false
	}
	for _, entry := range document.Entries {
		if entry.XMLName.Local != "Obj" || entry.Stream != "progress" {
			return false
		}
	}
	return true
}

func buildTaskEnv(task *config.TaskConfig) []string {
	var base []string
	if task.MinimalEnv {
		allow := map[string]bool{
			"SYSTEMROOT":             true,
			"SYSTEMDRIVE":            true,
			"WINDIR":                 true,
			"PATH":                   true,
			"COMSPEC":                true,
			"OS":                     true,
			"PATHEXT":                true,
			"PROCESSOR_ARCHITECTURE": true,
			"NUMBER_OF_PROCESSORS":   true,
		}
		for _, kv := range os.Environ() {
			k, _, ok := strings.Cut(kv, "=")
			if ok && allow[strings.ToUpper(k)] {
				base = append(base, kv)
			}
		}
	} else {
		base = os.Environ()
	}

	overrides := map[string]string{
		"PYTHONUNBUFFERED": "1",
		"PYTHONIOENCODING": "utf-8",
	}
	for k, v := range task.ExtraEnv {
		overrides[k] = v
	}

	upperOverrides := make(map[string]bool, len(overrides))
	for k := range overrides {
		upperOverrides[strings.ToUpper(k)] = true
	}

	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if runtime.GOOS == "windows" {
			if upperOverrides[strings.ToUpper(k)] {
				continue
			}
		} else if _, exists := overrides[k]; exists {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}
