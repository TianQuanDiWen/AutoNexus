package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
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
			RefreshTime:     "00:00",
		},
		{
			ID:              "t2",
			Name:            "Task 2",
			Enabled:         true,
			Executable:      execName,
			Args:            args2,
			CooldownSeconds: 1,
			RefreshTime:     "00:00",
		},
	}
	if err := cfgMgr.UpdateTasks(tasks); err != nil {
		t.Fatalf("UpdateTasks failed: %v", err)
	}

	broadcaster := executor.NewBroadcaster(50)
	runner := executor.NewRunner(broadcaster)
	eng := NewEngine(cfgMgr, runner, broadcaster)
	t.Cleanup(eng.Close)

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

func TestManualMakeupKeepsScheduledRunAfterRefresh(t *testing.T) {
	manualStart := time.Date(2026, time.December, 1, 2, 0, 0, 0, time.UTC)
	task := &config.TaskConfig{RefreshTime: "04:00"}
	if completed, wait := planQueueTask(queueManual, task, manualStart); completed || wait != 0 {
		t.Fatalf("manual makeup should run immediately: completed=%t wait=%s", completed, wait)
	}

	success := true
	task.LastSuccess = &success
	task.LastStartTime = "2026-12-01 02:00:00"
	scheduledStart := manualStart.Add(time.Hour)
	if completed, wait := planQueueTask(queueScheduled, task, scheduledStart); completed || wait != time.Hour {
		t.Fatalf("scheduled run should wait for the new cycle: completed=%t wait=%s", completed, wait)
	}
}

func TestSkipScheduleWaitDoesNotRepeatCompletedCycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(CalculateNextScheduleRun("03:00", time.Now())))
		cfgMgr, err := config.NewManager(filepath.Join(t.TempDir(), "config.json"))
		if err != nil {
			t.Fatal(err)
		}
		success := true
		if err := cfgMgr.UpdateTasks([]*config.TaskConfig{
			{ID: "completed", Name: "Completed", Enabled: true, RefreshTime: "04:00", LastSuccess: &success, LastStartTime: time.Now().Add(-time.Hour).Format("2006-01-02 15:04:05")},
			{ID: "next", Name: "Next", Enabled: true, RefreshTime: "05:00"},
		}); err != nil {
			t.Fatal(err)
		}
		b := executor.NewBroadcaster(20)
		eng := NewEngine(cfgMgr, executor.NewRunner(b), b)
		defer eng.Close()
		if err := eng.startQueue(queueScheduled); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if st := eng.GetStatus(); st.State != StateWaitingSchedule || st.CurrentTaskID != "completed" {
			t.Fatalf("expected completed task to wait for refresh, got %+v", st)
		}
		if err := eng.SkipScheduleWait(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if st := eng.GetStatus(); st.State != StateWaitingSchedule || st.CurrentTaskID != "next" || len(st.LastResults) != 0 {
			t.Fatalf("expected completed task to be skipped and next task to wait, got %+v", st)
		}
	})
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
		eng.triggerScheduledQueue("04:05", true, "", time.Now())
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
		engTimeout.triggerScheduledQueue("04:05", true, "", time.Now())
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
		engClose.triggerScheduledQueue("04:05", true, "", time.Now())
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
	if err := eng.PrepareRestart(func() error {
		t.Fatal("运行任务期间不得重启")
		return nil
	}); !errors.Is(err, ErrEngineBusy) {
		t.Fatalf("expected busy restart rejection, got %v", err)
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

	// 注册取消或失败不关闭执行入口；成功后沿用 Close 的关闭语义。
	if err := eng.PrepareRestart(func() error { return errors.New("cancelled") }); err == nil || eng.isClosedLocked() {
		t.Fatal("注册失败不得关闭原引擎")
	}
	if err := eng.PrepareRestart(func() error { return nil }); err != nil {
		t.Fatal(err)
	}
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
		engDeadline.triggerScheduledQueue("04:05", true, "", time.Now())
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
	engStale.triggerScheduledQueue("04:05", true, "", time.Now())
	if engStale.GetStatus().State != StateIdle || len(engStale.GetStatus().LastResults) != 0 {
		t.Fatalf("expected disabled schedule not to trigger queue, status=%+v", engStale.GetStatus())
	}

	_ = cfgMgr.UpdateSchedule(true, "05:00")
	engStale.triggerScheduledQueue("04:05", true, "", time.Now())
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
		engStale.triggerScheduledQueue("04:05", true, "", time.Now())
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

func TestTodayScheduleRunsAfterRestartAndKeepsDaily(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(CalculateNextScheduleRun("03:00", time.Now())))
		cfgMgr, err := config.NewManager(filepath.Join(t.TempDir(), "config.json"))
		if err != nil {
			t.Fatal(err)
		}
		exe, args := "sh", []string{"-c", "echo done"}
		if runtime.GOOS == "windows" {
			exe, args = "cmd.exe", []string{"/c", "echo done"}
		}
		success := true
		lastStart := time.Now().Add(-time.Hour).Format("2006-01-02 15:04:05")
		if err := cfgMgr.UpdateTasks([]*config.TaskConfig{
			{ID: "done", Enabled: true, Executable: exe, Args: args, RefreshTime: "00:00", LastSuccess: &success, LastStartTime: lastStart},
			{ID: "refresh", Enabled: true, Executable: exe, Args: args, RefreshTime: "04:00", LastSuccess: &success, LastStartTime: lastStart},
		}); err != nil {
			t.Fatal(err)
		}
		if err := cfgMgr.UpdateSchedule(true, "02:00"); err != nil {
			t.Fatal(err)
		}
		plan := time.Now().Add(10 * time.Minute).Format(config.TodayScheduleLayout)
		if err := cfgMgr.UpdateTodaySchedule(plan); err != nil {
			t.Fatal(err)
		}
		cfgMgr, err = config.NewManager(cfgMgr.FilePath())
		if err != nil {
			t.Fatal(err)
		}
		b := executor.NewBroadcaster(100)
		b.SetLogDir(t.TempDir())
		eng := NewEngine(cfgMgr, executor.NewRunner(b), b)
		defer eng.Close()
		synctest.Wait()
		if st := eng.GetStatus(); st.TodaySchedule != plan || st.State != StateIdle || st.ScheduleNextRun != plan+":00" {
			t.Fatalf("future plan not restored: %+v", st)
		}
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if st := eng.GetStatus(); st.TodaySchedule != "" || st.State != StateWaitingSchedule || st.CurrentTaskID != "refresh" || len(st.LastResults) != 0 {
			t.Fatalf("one-shot must skip completed and wait for refresh: %+v", st)
		}
		eng.NotifyScheduleChanged()
		eng.NotifyScheduleChanged()
		if err := cfgMgr.UpdateSchedule(false, ""); err != nil {
			t.Fatal(err)
		}
		eng.NotifyScheduleChanged()
		synctest.Wait()
		if st := eng.GetStatus(); st.State != StateWaitingSchedule {
			t.Fatalf("disabling schedule stopped active queue: %+v", st)
		}
		if err := cfgMgr.UpdateSchedule(true, ""); err != nil {
			t.Fatal(err)
		}
		eng.NotifyScheduleChanged()
		time.Sleep(50*time.Minute + time.Second)
		synctest.Wait()
		if st := eng.GetStatus(); st.State != StateIdle || len(st.LastResults) != 1 || st.LastResults[0].TaskID != "refresh" || !st.LastResults[0].Success {
			t.Fatalf("one-shot did not finish once: %+v", st)
		}
		reloaded, err := config.NewManager(cfgMgr.FilePath())
		if err != nil {
			t.Fatal(err)
		}
		if c := reloaded.Get(); c.TodaySchedule != "" || c.ScheduleTime != "02:00" {
			t.Fatalf("consumption or fixed schedule not persisted: %+v", c)
		}
		time.Sleep(time.Until(CalculateNextScheduleRun("02:00", time.Now())) + time.Second)
		synctest.Wait()
		if st := eng.GetStatus(); st.State != StateWaitingSchedule || st.CurrentTaskID != "refresh" || len(st.LastResults) != 1 || st.LastResults[0].TaskID != "done" {
			t.Fatalf("next daily schedule was not triggered: %+v", st)
		}
	})
}

func TestTodayScheduleBusyRetry(t *testing.T) {
	for _, tc := range []struct {
		name, now, daily string
		wait             time.Duration
		run              bool
	}{
		{"same-time", "03:00", "03:01", 75 * time.Second, true},
		{"today-only", "03:00", "02:00", 75 * time.Second, true},
		{"cancel", "03:00", "02:00", 75 * time.Second, false},
		{"disable", "03:00", "02:00", 75 * time.Second, false},
		{"midnight", "23:58", "12:00", 2*time.Minute + time.Second, false},
		{"deadline", "10:00", "09:00", 6*time.Hour + time.Minute + time.Second, false},
		{"daily-deadline", "03:00", "03:02", 6*time.Hour + 3*time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(time.Until(CalculateNextScheduleRun(tc.now, time.Now())))
				cfgMgr, err := config.NewManager(filepath.Join(t.TempDir(), "config.json"))
				if err != nil {
					t.Fatal(err)
				}
				if err := cfgMgr.UpdateSchedule(true, tc.daily); err != nil {
					t.Fatal(err)
				}
				plan := time.Now().Add(time.Minute).Format(config.TodayScheduleLayout)
				if err := cfgMgr.UpdateTodaySchedule(plan); err != nil {
					t.Fatal(err)
				}
				b := executor.NewBroadcaster(100)
				eng := NewEngine(cfgMgr, executor.NewRunner(b), b)
				defer eng.Close()
				eng.mu.Lock()
				eng.state = StateRunning
				eng.mu.Unlock()
				time.Sleep(time.Minute)
				synctest.Wait()
				if cfgMgr.Get().TodaySchedule != plan {
					t.Fatal("busy engine consumed the plan")
				}
				if tc.name == "cancel" {
					if err := cfgMgr.UpdateTodaySchedule(""); err != nil {
						t.Fatal(err)
					}
					eng.NotifyScheduleChanged()
				} else if tc.name == "disable" {
					if err := cfgMgr.UpdateSchedule(false, ""); err != nil {
						t.Fatal(err)
					}
					eng.NotifyScheduleChanged()
				}
				time.Sleep(tc.wait - time.Minute)
				eng.mu.Lock()
				eng.state = StateIdle
				eng.mu.Unlock()
				time.Sleep(time.Minute)
				synctest.Wait()
				if cfgMgr.Get().TodaySchedule != "" {
					t.Fatal("plan was not consumed or expired")
				}
				starts := 0
				for _, log := range b.GetHistory() {
					if strings.Contains(log.Message, "调度队列已启动") {
						starts++
					}
				}
				want := 0
				if tc.run {
					want = 1
				}
				if starts != want {
					t.Fatalf("queue starts=%d, want %d", starts, want)
				}
			})
		})
	}
}

func TestTodaySuggestionRequiresPendingIdleQueueBeforeMidnight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(CalculateNextScheduleRun("23:49", time.Now())) + 45*time.Second)
		mgr, err := config.NewManager(filepath.Join(t.TempDir(), "config.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := mgr.UpdateSchedule(true, "04:05"); err != nil {
			t.Fatal(err)
		}
		task := &config.TaskConfig{ID: "pending", Enabled: true, RefreshTime: "00:00"}
		if err := mgr.UpdateTasks([]*config.TaskConfig{task}); err != nil {
			t.Fatal(err)
		}
		eng := &Engine{state: StateIdle, configMgr: mgr}
		if st := eng.GetStatus(); st.TodaySuggestion != time.Now().Add(10*time.Minute).Format(config.TodayScheduleLayout) {
			t.Fatalf("wrong default: %+v", st)
		}
		eng.state = StateRunning
		if eng.GetStatus().TodaySuggestion != "" {
			t.Fatal("busy queue offered a plan")
		}
		eng.state = StateIdle
		if err := mgr.UpdateTaskRunStats(task.ID, time.Now().Format("2006-01-02 15:04:05"), "1s", true, ""); err != nil {
			t.Fatal(err)
		}
		if eng.GetStatus().TodaySuggestion != "" {
			t.Fatal("completed queue offered a plan")
		}
		if err := mgr.UpdateTaskRunStats(task.ID, time.Now().Format("2006-01-02 15:04:05"), "1s", false, ""); err != nil {
			t.Fatal(err)
		}
		time.Sleep(15 * time.Second)
		if eng.GetStatus().TodaySuggestion != "" {
			t.Fatal("default crossed midnight")
		}
	})
}
