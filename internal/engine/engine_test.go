package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"autonexus/internal/config"
	"autonexus/internal/executor"
)

func TestEngineQueueFlow(t *testing.T) {
	tempDir := t.TempDir()
	cfgPath := filepath.Join(tempDir, "config.json")

	var execName string
	var args1, args2 []string
	if runtime.GOOS == "windows" {
		execName = "cmd.exe"
		args1 = []string{"/c", "echo task1"}
		args2 = []string{"/c", "echo task2"}
	} else {
		execName = "sh"
		args1 = []string{"-c", "echo task1"}
		args2 = []string{"-c", "echo task2"}
	}

	cfgMgr, err := config.NewManager(cfgPath)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	tasks := []*config.TaskConfig{
		{
			ID:              "t1",
			Name:            "Task 1",
			Enabled:         true,
			Executable:      execName,
			Args:            args1,
			CooldownSeconds: 1, // 缩短单测等待时间
		},
		{
			ID:              "t2",
			Name:            "Task 2",
			Enabled:         true,
			Executable:      execName,
			Args:            args2,
			CooldownSeconds: 1,
		},
	}
	if err := cfgMgr.UpdateTasks(tasks); err != nil {
		t.Fatalf("UpdateTasks failed: %v", err)
	}

	broadcaster := executor.NewBroadcaster(50)
	runner := executor.NewRunner(broadcaster)
	eng := NewEngine(cfgMgr, runner, broadcaster)

	status := eng.GetStatus()
	if status.State != StateIdle {
		t.Fatalf("Expected initial state IDLE, got %s", status.State)
	}

	if err := eng.StartQueue(false); err != nil {
		t.Fatalf("StartQueue failed: %v", err)
	}

	// 轮询等待队列执行完成 (最多 5 秒)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		status = eng.GetStatus()
		if status.State == StateIdle && len(status.LastResults) == 2 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	status = eng.GetStatus()
	if status.State != StateIdle {
		t.Fatalf("Expected final state IDLE, got %s", status.State)
	}
	if len(status.LastResults) != 2 {
		t.Fatalf("Expected 2 completed task results, got %d", len(status.LastResults))
	}
	if !status.LastResults[0].Success || !status.LastResults[1].Success {
		t.Fatalf("Expected all tasks to succeed, got results: %+v", status.LastResults)
	}
	eng.mu.RLock()
	finishedTotal := eng.totalElapsedSeconds
	startCleared := eng.totalStartTime.IsZero()
	eng.mu.RUnlock()
	if !startCleared || status.TotalElapsedSeconds != finishedTotal {
		t.Fatalf("Expected queue total duration to be frozen after completion: status=%d stored=%d startCleared=%v", status.TotalElapsedSeconds, finishedTotal, startCleared)
	}
	t.Logf("Engine queue finished successfully with 2 tasks")

	// 再次启动队列 (非强制模式)，此时所有任务今日已完成，应立即跳过全部任务直接返回 IDLE
	if err := eng.StartQueue(false); err != nil {
		t.Fatalf("Second StartQueue(false) failed: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	status = eng.GetStatus()
	if status.State != StateIdle {
		t.Fatalf("Expected IDLE after skipping completed tasks, got %s", status.State)
	}
	if len(status.LastResults) != 0 {
		t.Fatalf("Expected 0 executed task results on skipped run, got %d", len(status.LastResults))
	}
	eng.mu.RLock()
	startCleared = eng.totalStartTime.IsZero()
	eng.mu.RUnlock()
	if !startCleared {
		t.Fatal("Expected second queue run total timer to be cleared on completion")
	}
	t.Logf("Engine successfully skipped all completed tasks in routine mode")

	_ = os.Remove(cfgPath)
}

func TestTotalElapsedIncludesCoolingAndFreezesAtEnd(t *testing.T) {
	cfgMgr, err := config.NewManager(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	eng := &Engine{state: StateCooling, configMgr: cfgMgr, totalStartTime: time.Now().Add(-65 * time.Second), taskStartTime: time.Now().Add(-10 * time.Second)}
	status := eng.GetStatus()
	if status.TotalElapsedSeconds < 65 {
		t.Fatalf("total elapsed should include queue time and cooling, got %d", status.TotalElapsedSeconds)
	}
	if status.ElapsedSeconds < 10 {
		t.Fatalf("single-task elapsed should remain available, got %d", status.ElapsedSeconds)
	}
	eng.mu.Lock()
	eng.totalElapsedSeconds = int64(time.Since(eng.totalStartTime).Seconds())
	eng.totalStartTime = time.Time{}
	eng.state = StateIdle
	eng.mu.Unlock()
	status = eng.GetStatus()
	if status.TotalElapsedSeconds < 65 {
		t.Fatalf("completed total elapsed should remain frozen, got %d", status.TotalElapsedSeconds)
	}
}

func TestEngineMAAProfileActivationFailureAbortsTask(t *testing.T) {
	tempDir := t.TempDir()
	cfgPath := filepath.Join(tempDir, "config.json")
	cfgMgr, err := config.NewManager(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	// 绑定了一个无效的 MAAConfigID，激活必失败
	task := &config.TaskConfig{
		ID:              "t_maa_fail",
		Name:            "MAA Fail Task",
		Enabled:         true,
		Executable:      "cmd.exe",
		Args:            []string{"/c", "echo should_not_run"},
		MAAConfigID:     "invalid_profile_id_not_exist",
		CooldownSeconds: 0,
	}
	_ = cfgMgr.AddTask(task)

	broadcaster := executor.NewBroadcaster(10)
	runner := executor.NewRunner(broadcaster)
	eng := NewEngine(cfgMgr, runner, broadcaster)

	res := eng.executeOneTask(context.Background(), task, 0, 1)
	if res.Success {
		t.Fatalf("Bug 6 regressed: task should fail when MAA profile activation fails!")
	}
	if !strings.Contains(res.ErrorMsg, "激活 MAA 预设失败") {
		t.Fatalf("Unexpected error msg: %s", res.ErrorMsg)
	}
}

func TestTriggerScheduledQueueRetriesWhileBusy(t *testing.T) {
	cfgMgr, err := config.NewManager(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	execName, args := "sh", []string{"-c", "echo retried"}
	if runtime.GOOS == "windows" {
		execName, args = "cmd.exe", []string{"/c", "echo retried"}
	}
	if err := cfgMgr.UpdateSchedule(true, "04:05"); err != nil {
		t.Fatal(err)
	}
	if err := cfgMgr.AddTask(&config.TaskConfig{ID: "daily1", Name: "Daily 1", Enabled: true, Executable: execName, Args: args, RefreshTime: "00:00"}); err != nil {
		t.Fatal(err)
	}

	b := executor.NewBroadcaster(20)
	r := executor.NewRunner(b)
	eng := &Engine{
		state:                 StateRunning,
		configMgr:             cfgMgr,
		runner:                r,
		broadcaster:           b,
		lastResults:           make([]*executor.TaskResult, 0),
		skipWaitChan:          make(chan struct{}, 1),
		scheduleReloadChan:    make(chan struct{}, 1),
		stopSchedulerChan:     make(chan struct{}),
		scheduleRetryInterval: 20 * time.Millisecond,
		scheduleRetryMaxWait:  2 * time.Second,
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		eng.triggerScheduledQueue("04:05")
	}()

	time.Sleep(30 * time.Millisecond)
	eng.NotifyScheduleChanged() // 重复保存相同定时配置不得丢掉本轮补跑
	time.Sleep(30 * time.Millisecond)
	eng.mu.Lock()
	eng.state = StateIdle
	eng.mu.Unlock()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("triggerScheduledQueue did not finish after engine became idle")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := eng.GetStatus()
		if st.State == StateIdle && len(st.LastResults) == 1 && st.LastResults[0].Success {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("expected retried scheduled task to complete, status=%+v", eng.GetStatus())
}

func TestTriggerScheduledQueueStopsOnDeadlineOrClose(t *testing.T) {
	cfgMgr, err := config.NewManager(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	_ = cfgMgr.UpdateSchedule(true, "04:05")
	b := executor.NewBroadcaster(10)

	// 1. Gives up cleanly after scheduleRetryMaxWait when engine stays busy.
	engTimeout := &Engine{
		state:                 StateRunning,
		configMgr:             cfgMgr,
		broadcaster:           b,
		skipWaitChan:          make(chan struct{}, 1),
		scheduleReloadChan:    make(chan struct{}, 1),
		stopSchedulerChan:     make(chan struct{}),
		scheduleRetryInterval: 15 * time.Millisecond,
		scheduleRetryMaxWait:  50 * time.Millisecond,
	}
	doneTimeout := make(chan struct{})
	go func() {
		defer close(doneTimeout)
		engTimeout.triggerScheduledQueue("04:05")
	}()
	select {
	case <-doneTimeout:
	case <-time.After(time.Second):
		t.Fatal("triggerScheduledQueue did not stop after scheduleRetryMaxWait")
	}

	// 2. Exits immediately when stopSchedulerChan is closed or schedule reloads.
	engClose := &Engine{
		state:                 StateRunning,
		configMgr:             cfgMgr,
		broadcaster:           b,
		skipWaitChan:          make(chan struct{}, 1),
		scheduleReloadChan:    make(chan struct{}, 1),
		stopSchedulerChan:     make(chan struct{}),
		scheduleRetryInterval: 5 * time.Second,
		scheduleRetryMaxWait:  time.Minute,
	}
	doneClose := make(chan struct{})
	go func() {
		defer close(doneClose)
		engClose.triggerScheduledQueue("04:05")
	}()
	time.Sleep(20 * time.Millisecond)
	close(engClose.stopSchedulerChan)
	select {
	case <-doneClose:
	case <-time.After(time.Second):
		t.Fatal("triggerScheduledQueue did not exit on stopSchedulerChan close")
	}
}

func TestEngineRunTransientAndCancelByID(t *testing.T) {
	cfgMgr, err := config.NewManager(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	b := executor.NewBroadcaster(20)
	r := executor.NewRunner(b)
	eng := NewEngine(cfgMgr, r, b)
	defer eng.Close()

	execName, argsOK, argsSleep := "sh", []string{"-c", "echo transient"}, []string{"-c", "exec sleep 30"}
	if runtime.GOOS == "windows" {
		execName = "cmd.exe"
		argsOK = []string{"/c", "echo transient"}
		argsSleep = []string{"/c", "ping -n 31 127.0.0.1 >nul"}
	}

	// 1. RunTransient executes and invokes onDone without mutating config tasks.
	doneCh := make(chan *executor.TaskResult, 1)
	err = eng.RunTransient(&config.TaskConfig{
		ID:         "job_transient_1",
		Name:       "Transient 1",
		Executable: execName,
		Args:       argsOK,
	}, func(res *executor.TaskResult) {
		doneCh <- res
	})
	if err != nil {
		t.Fatalf("RunTransient failed: %v", err)
	}
	res := <-doneCh
	if res == nil || !res.Success {
		t.Fatalf("expected transient task to succeed, got %+v", res)
	}
	if len(cfgMgr.Get().Tasks) != 0 {
		t.Fatalf("RunTransient must not persist into config tasks")
	}

	if err := cfgMgr.AddTask(&config.TaskConfig{ID: "scheduled", Executable: execName, Args: argsSleep, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := eng.RunSingleTask("scheduled"); err != nil {
		t.Fatal(err)
	}

	cancelDone := make(chan *executor.TaskResult, 1)
	err = eng.RunTransient(&config.TaskConfig{
		ID: "job_transient_2", Executable: execName, Args: argsSleep,
	}, func(res *executor.TaskResult) {
		cancelDone <- res
	})
	if err != nil {
		t.Fatalf("RunTransient 2 failed: %v", err)
	}

	if err := eng.RunTransient(&config.TaskConfig{ID: "job_transient_3", Executable: execName, Args: argsOK},
		func(res *executor.TaskResult) { doneCh <- res }); err != nil {
		t.Fatalf("parallel RunTransient failed: %v", err)
	}
	select {
	case result := <-doneCh:
		if !result.Success {
			t.Fatalf("expected parallel transient task to succeed, got %+v", result)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("parallel transient task did not finish")
	}
	if eng.CancelTransient("scheduled") {
		t.Fatal("CancelTransient must reject a scheduled task ID")
	}
	if !eng.CancelTransient("job_transient_2") {
		t.Fatal("CancelTransient must accept an active transient task ID")
	}
	select {
	case result := <-cancelDone:
		if result.Success {
			t.Fatalf("expected cancelled task not to succeed, got %+v", result)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("cancelled transient task did not finish")
	}
	if st := eng.GetStatus(); st.State != StateRunning || st.CurrentTaskID != "scheduled" {
		t.Fatalf("scheduled task was affected by transient cancellation: state=%s task=%s", st.State, st.CurrentTaskID)
	}
}

func TestEngineCloseRejectsAllStartsAndPreCancelSkipsRun(t *testing.T) {
	cfgMgr, err := config.NewManager(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	execName, args := "sh", []string{"-c", "echo should_not_run"}
	if runtime.GOOS == "windows" {
		execName, args = "cmd.exe", []string{"/c", "echo should_not_run"}
	}
	if err := cfgMgr.AddTask(&config.TaskConfig{ID: "t1", Name: "T1", Enabled: true, Executable: execName, Args: args}); err != nil {
		t.Fatal(err)
	}

	b := executor.NewBroadcaster(10)
	eng := NewEngine(cfgMgr, executor.NewRunner(b), b)

	// 1. Pre-cancelled executeOneTask must not start child process.
	marker := filepath.Join(t.TempDir(), "ran.txt")
	cancelTask := &config.TaskConfig{
		ID:         "cancelled_pre_run",
		Name:       "Cancelled Pre Run",
		Executable: "cmd.exe",
		Args:       []string{"/c", "echo ran > " + marker},
	}
	if runtime.GOOS != "windows" {
		cancelTask.Executable = "sh"
		cancelTask.Args = []string{"-c", "touch " + marker}
	}
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if res := eng.executeOneTask(cancelledCtx, cancelTask, 0, 1); res.Success {
		t.Fatalf("expected pre-cancelled executeOneTask to fail, got %+v", res)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("pre-cancelled task unexpectedly started subprocess")
	}

	// 2. Close rejects StartQueue, RunSingleTask, and RunTransient with ErrEngineClosed.
	eng.Close()
	if err := eng.StartQueue(false); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("StartQueue after Close = %v, want ErrEngineClosed", err)
	}
	if err := eng.RunSingleTask("t1"); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("RunSingleTask after Close = %v, want ErrEngineClosed", err)
	}
	if err := eng.RunTransient(&config.TaskConfig{ID: "tr", Executable: execName, Args: args}, nil); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("RunTransient after Close = %v, want ErrEngineClosed", err)
	}

	// 3. triggerScheduledQueue checks deadline before starting queue even if engine becomes idle past deadline.
	_ = cfgMgr.UpdateSchedule(true, "04:05")
	engDeadline := &Engine{
		state:                 StateRunning,
		configMgr:             cfgMgr,
		runner:                executor.NewRunner(b),
		broadcaster:           b,
		skipWaitChan:          make(chan struct{}, 1),
		scheduleReloadChan:    make(chan struct{}, 1),
		stopSchedulerChan:     make(chan struct{}),
		scheduleRetryInterval: 40 * time.Millisecond,
		scheduleRetryMaxWait:  15 * time.Millisecond,
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		engDeadline.triggerScheduledQueue("04:05")
	}()
	time.Sleep(5 * time.Millisecond)
	engDeadline.mu.Lock()
	engDeadline.state = StateIdle // becomes idle before first 40ms tick, after 15ms deadline
	engDeadline.mu.Unlock()
	<-done
	if engDeadline.GetStatus().State != StateIdle || len(engDeadline.GetStatus().LastResults) != 0 {
		t.Fatalf("expected triggerScheduledQueue not to start queue after deadline, status=%+v", engDeadline.GetStatus())
	}

	// 4. triggerScheduledQueue skips immediately when disabled or schedule time changed, and stops retry on time change.
	_ = cfgMgr.UpdateSchedule(false, "04:05")
	engStale := &Engine{
		state:                 StateIdle,
		configMgr:             cfgMgr,
		runner:                executor.NewRunner(b),
		broadcaster:           b,
		skipWaitChan:          make(chan struct{}, 1),
		scheduleReloadChan:    make(chan struct{}, 1),
		stopSchedulerChan:     make(chan struct{}),
		scheduleRetryInterval: 20 * time.Millisecond,
		scheduleRetryMaxWait:  time.Second,
	}
	engStale.triggerScheduledQueue("04:05")
	if engStale.GetStatus().State != StateIdle || len(engStale.GetStatus().LastResults) != 0 {
		t.Fatalf("expected disabled schedule not to trigger queue, status=%+v", engStale.GetStatus())
	}

	_ = cfgMgr.UpdateSchedule(true, "05:00")
	engStale.triggerScheduledQueue("04:05")
	if engStale.GetStatus().State != StateIdle || len(engStale.GetStatus().LastResults) != 0 {
		t.Fatalf("expected changed schedule time not to trigger queue, status=%+v", engStale.GetStatus())
	}

	_ = cfgMgr.UpdateSchedule(true, "04:05")
	engStale.mu.Lock()
	engStale.state = StateRunning
	engStale.mu.Unlock()
	staleDone := make(chan struct{})
	go func() {
		defer close(staleDone)
		engStale.triggerScheduledQueue("04:05")
	}()
	time.Sleep(10 * time.Millisecond)
	_ = cfgMgr.UpdateSchedule(true, "05:00")
	engStale.mu.Lock()
	engStale.state = StateIdle
	engStale.mu.Unlock()
	select {
	case <-staleDone:
	case <-time.After(time.Second):
		t.Fatal("triggerScheduledQueue did not exit after schedule time changed during retry")
	}
	if engStale.GetStatus().State != StateIdle || len(engStale.GetStatus().LastResults) != 0 {
		t.Fatalf("expected changed schedule time during retry not to trigger queue, status=%+v", engStale.GetStatus())
	}
}
