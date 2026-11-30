package executor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"autonexus/internal/config"
)

func TestExecutorRunAndLog(t *testing.T) {
	b := NewBroadcaster(100)
	ch, _ := b.Subscribe(100)
	defer b.Unsubscribe(ch)

	runner := NewRunner(b)

	var task *config.TaskConfig
	if runtime.GOOS == "windows" {
		task = &config.TaskConfig{
			ID:                  "test-task",
			Name:                "Windows Ping Test",
			Executable:          "cmd.exe",
			Args:                []string{"/c", "echo line1 && echo line2"},
			TimeoutSeconds:      10,
			NoLogTimeoutSeconds: 5,
		}
	} else {
		task = &config.TaskConfig{
			ID:                  "test-task",
			Name:                "Unix Echo Test",
			Executable:          "sh",
			Args:                []string{"-c", "echo line1 && echo line2"},
			TimeoutSeconds:      10,
			NoLogTimeoutSeconds: 5,
		}
	}

	ctx := context.Background()
	res := runner.Run(ctx, task)

	if !res.Success {
		t.Fatalf("Expected task success, got error: %s", res.ErrorMsg)
	}

	// 验证日志广播中是否接收到了条目
	receivedLogs := 0
readLoop:
	for {
		select {
		case <-ch:
			receivedLogs++
		default:
			break readLoop
		}
	}

	if receivedLogs == 0 {
		t.Fatalf("Expected to receive logs through broadcaster, but received none")
	}
	t.Logf("Task executed successfully, received %d log events", receivedLogs)

	// 验证单任务专属日志获取
	taskLogs := b.GetTaskHistory(task.ID)
	if len(taskLogs) == 0 {
		t.Fatalf("Expected GetTaskHistory to return logs for task %s, but got 0", task.ID)
	}
	t.Logf("GetTaskHistory returned %d logs for task %s", len(taskLogs), task.ID)
}

func TestBroadcasterTaskLogs(t *testing.T) {
	b := NewBroadcaster(10)
	b.logDir = t.TempDir() // 使用测试隔离临时目录

	taskID := "task_isolated_test"
	b.StartTaskSession(taskID)

	b.Broadcast(LogEntry{
		Timestamp: "12:00:00.000",
		TaskID:    taskID,
		Stream:    "stdout",
		Message:   "hello from isolated task",
	})
	b.Broadcast(LogEntry{
		Timestamp: "12:00:01.000",
		TaskID:    "another_task",
		Stream:    "stdout",
		Message:   "hello from another task",
	})

	b.EndTaskSession(taskID)

	// 验证 task_isolated_test 仅包含自己的日志
	logs := b.GetTaskHistory(taskID)
	if len(logs) != 1 {
		t.Fatalf("Expected 1 log for %s, got %d", taskID, len(logs))
	}
	if logs[0].Message != "hello from isolated task" {
		t.Fatalf("Unexpected message: %s", logs[0].Message)
	}

	// 清空内存缓存，验证从持久化日志文件恢复的能力
	b.mu.Lock()
	delete(b.taskLogs, taskID)
	b.mu.Unlock()

	restoredLogs := b.GetTaskHistory(taskID)
	if len(restoredLogs) != 1 {
		t.Fatalf("Expected 1 restored log from file, got %d", len(restoredLogs))
	}
	if restoredLogs[0].Message != "hello from isolated task" {
		t.Fatalf("Unexpected restored message: %s", restoredLogs[0].Message)
	}
}

func TestExecutorEmergencyStop(t *testing.T) {
	b := NewBroadcaster(50)
	runner := NewRunner(b)

	var task *config.TaskConfig
	if runtime.GOOS == "windows" {
		task = &config.TaskConfig{
			ID:                  "cancel-test",
			Name:                "Windows Sleep Test",
			Executable:          "cmd.exe",
			Args:                []string{"/c", "ping 127.0.0.1 -n 10"},
			TimeoutSeconds:      30,
			NoLogTimeoutSeconds: 0,
		}
	} else {
		task = &config.TaskConfig{
			ID:                  "cancel-test",
			Name:                "Unix Sleep Test",
			Executable:          "sleep",
			Args:                []string{"10"},
			TimeoutSeconds:      30,
			NoLogTimeoutSeconds: 0,
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	// 500ms 后触发急停取消
	go func() {
		time.Sleep(500 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	res := runner.Run(ctx, task)
	duration := time.Since(start)

	if res.Success {
		t.Fatalf("Expected task to fail due to emergency stop, but it succeeded")
	}
	if duration > 3*time.Second {
		t.Fatalf("Task cancel took too long: %v", duration)
	}

	history := b.GetHistory()
	cancelLogCount := 0
	for _, entry := range history {
		if strings.Contains(entry.Message, "[中断]") {
			cancelLogCount++
		}
	}
	if cancelLogCount != 1 {
		t.Fatalf("Expected exactly 1 cancel log, got %d (select spin detected!)", cancelLogCount)
	}

	t.Logf("Emergency stop verified successfully in %v, error msg: %s, cancel log count: %d", duration, res.ErrorMsg, cancelLogCount)
}

func TestSlowDiskDoesNotBlockBroadcast(t *testing.T) {
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	b := NewBroadcaster(10)
	b.activeTaskID = "slow"
	b.activeTaskFile = newTaskLogWriter(write)
	finished := make(chan struct{})
	go func() {
		for i := 0; i < 2000; i++ {
			b.Broadcast(LogEntry{TaskID: "slow", Message: strings.Repeat("x", 1024)})
		}
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("disk stalled broadcast")
	}
	if len(b.GetHistory()) != 10 {
		t.Fatal("history not bounded")
	}
	read.Close() // 先解除写入阻塞，再排空会话。
	b.EndTaskSession("slow")
}

// 验证超时关闭能解除管道写入阻塞，无需读取端主动排空。
func TestLogWriterTimeoutClosesBlockedPipe(t *testing.T) {
	reader, file, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	w := newTaskLogWriter(file)
	w.queue <- LogEntry{Message: strings.Repeat("x", 128*1024)}
	w.closeWithTimeout(20 * time.Millisecond)
	select {
	case <-w.done:
	case <-time.After(time.Second):
		t.Fatal("writer survived cancellation")
	}
	if _, err := file.Write([]byte("late")); err == nil {
		t.Fatal("file still open")
	}
}

func TestRepeatedSessionUsesDistinctFiles(t *testing.T) {
	b := NewBroadcaster(10)
	b.logDir = t.TempDir()
	b.StartTaskSession("same")
	b.Broadcast(LogEntry{TaskID: "same", Message: "old"})
	b.EndTaskSession("same")
	old, _ := filepath.Glob(filepath.Join(b.logDir, "same.session-*.log"))
	time.Sleep(time.Millisecond)
	b.StartTaskSession("same")
	b.StartTaskSessionWithOptions("transient", false)
	b.Broadcast(LogEntry{TaskID: "transient", Message: "memory only"})
	b.EndTaskSession("transient")
	b.Broadcast(LogEntry{TaskID: "same", Message: "new"})
	b.EndTaskSession("same")
	// 模拟旧会话延迟写入，恢复时不能依据文件修改时间选择会话。
	if err := os.WriteFile(old[0], []byte("late old write\n"), 0600); err != nil {
		t.Fatal(err)
	}
	restored := NewBroadcaster(10)
	restored.logDir = b.logDir
	got := restored.GetTaskHistory("same")
	if len(got) != 1 || got[0].Message != "new" {
		t.Fatalf("wrong session: %+v", got)
	}
}

type blockedLogClose struct {
	entered chan struct{}
	unblock chan struct{}
}

func (f *blockedLogClose) Write(p []byte) (int, error) { return len(p), nil }
func (f *blockedLogClose) Close() error                { close(f.entered); <-f.unblock; return nil }
func TestLogCloseItselfCannotBlockCaller(t *testing.T) {
	f := &blockedLogClose{entered: make(chan struct{}), unblock: make(chan struct{})}
	defer close(f.unblock)
	w := newTaskLogWriter(f)
	returned := make(chan struct{})
	go func() { w.closeWithTimeout(20 * time.Millisecond); close(returned) }()
	<-f.entered
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("blocked file Close stalled caller")
	}
}

func TestSessionRetentionProtectsLiveFiles(t *testing.T) {
	dir := t.TempDir()
	paths := make([]string, 8)
	for i := range paths {
		paths[i] = filepath.Join(dir, fmt.Sprintf("task.session-%02d.log", i))
		if err := os.WriteFile(paths[i], nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	liveLogFiles.Lock()
	liveLogFiles.paths[paths[0]] = true
	liveLogFiles.Unlock()
	defer func() { liveLogFiles.Lock(); delete(liveLogFiles.paths, paths[0]); liveLogFiles.Unlock() }()
	pruneTaskSessions(paths[7])
	if _, err := os.Stat(paths[0]); err != nil {
		t.Fatal("live file removed")
	}
	for _, p := range paths[1:3] {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatal("old session retained", p)
		}
	}
	for _, p := range paths[3:] {
		if _, err := os.Stat(p); err != nil {
			t.Fatal("recent session removed", p)
		}
	}
	liveLogFiles.Lock()
	delete(liveLogFiles.paths, paths[0])
	liveLogFiles.Unlock()
	pruneTaskSessions(paths[7])
	if _, err := os.Stat(paths[0]); !os.IsNotExist(err) {
		t.Fatal("released old file retained")
	}
}

func TestRunnerSkipsPreCancelledContext(t *testing.T) {
	b := NewBroadcaster(10)
	runner := NewRunner(b)
	marker := filepath.Join(t.TempDir(), "should_not_exist.txt")
	task := &config.TaskConfig{
		ID:          "precancel",
		Name:        "PreCancelled",
		SkipFileLog: true,
		Executable:  "cmd.exe",
		Args:        []string{"/c", "echo ran > " + marker},
	}
	if runtime.GOOS != "windows" {
		task.Executable = "sh"
		task.Args = []string{"-c", "touch " + marker}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := runner.Run(ctx, task)
	if res.Success || !strings.Contains(res.ErrorMsg, "取消") {
		t.Fatalf("expected pre-cancelled error, got %+v", res)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("pre-cancelled context still started child process")
	}
}

func TestTaskMirrorEnforcesExactMaxBytesLimit(t *testing.T) {
	b := NewBroadcaster(20)
	mirrorPath := filepath.Join(t.TempDir(), "mirror.log")
	f, err := os.Create(mirrorPath)
	if err != nil {
		t.Fatal(err)
	}
	// 每条日志约 73 字节；210 字节上限可容纳 2 条 (146B) + 截断提示 (~50B)，第 3 条触发截断。
	const limit = 210
	finish := b.StartTaskMirror("mirror-1", f, limit, time.Second)
	for i := 0; i < 10; i++ {
		b.Broadcast(LogEntry{
			Timestamp: "12:00:00.000",
			TaskID:    "mirror-1",
			Stream:    "stdout",
			Message:   strings.Repeat("a", 50),
		})
	}
	_ = finish()

	data, err := os.ReadFile(mirrorPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > limit {
		t.Fatalf("mirror log exceeded limit %d bytes: got %d bytes", limit, len(data))
	}
	text := string(data)
	if strings.Contains(text, "[REMOTE]") || strings.Contains(text, "stdout.log") || strings.Contains(text, "10 MiB") {
		t.Fatalf("unexpected legacy truncation text in %q", text)
	}
	if !strings.Contains(text, "210 字节上限") {
		t.Fatalf("expected actual limit notice in %q", text)
	}

	// 上限极小时即使提示本身超出余量，也不得突破 maxBytes。
	smallPath := filepath.Join(t.TempDir(), "small.log")
	sf, err := os.Create(smallPath)
	if err != nil {
		t.Fatal(err)
	}
	const smallLimit = 10
	finishSmall := b.StartTaskMirror("mirror-small", sf, smallLimit, time.Second)
	b.Broadcast(LogEntry{Timestamp: "12:00:00.000", TaskID: "mirror-small", Stream: "stdout", Message: "too-long"})
	_ = finishSmall()
	smallData, err := os.ReadFile(smallPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(smallData) > smallLimit {
		t.Fatalf("small mirror exceeded limit %d bytes: got %d", smallLimit, len(smallData))
	}
}

func TestRunnerSkipsZoneIdentifierForRestrictedOrMCPTasks(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Zone.Identifier ADS check is Windows-only")
	}
	b := NewBroadcaster(10)
	runner := NewRunner(b)

	for _, tc := range []struct {
		name string
		task config.TaskConfig
	}{
		{
			name: "SkipFileLog",
			task: config.TaskConfig{ID: "ads_mcp", Name: "MCP", SkipFileLog: true},
		},
		{
			name: "RestrictedToken",
			task: config.TaskConfig{ID: "ads_rst", Name: "Rst", RestrictedToken: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exePath := filepath.Join(t.TempDir(), "not_executable.dat")
			if err := os.WriteFile(exePath, []byte("payload"), 0644); err != nil {
				t.Fatal(err)
			}
			adsPath := exePath + ":Zone.Identifier"
			if err := os.WriteFile(adsPath, []byte("[ZoneTransfer]\r\nZoneId=3\r\n"), 0644); err != nil {
				t.Fatal(err)
			}
			task := tc.task
			task.Executable = exePath
			_ = runner.Run(context.Background(), &task)
			if _, err := os.Stat(adsPath); err != nil {
				t.Fatalf("expected %s to remain untouched for %s, got stat err: %v", adsPath, tc.name, err)
			}
		})
	}
}
