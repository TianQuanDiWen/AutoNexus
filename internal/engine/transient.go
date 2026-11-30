package engine

import (
	"context"
	"fmt"
	"runtime"
	"slices"

	"autonexus/internal/config"
	"autonexus/internal/executor"
)

const maxTransientJobs = 8

// RunTransient 将临时命令放入独立执行槽，生命周期和日志均按任务 ID 管理。
func (e *Engine) RunTransient(task *config.TaskConfig, onDone func(*executor.TaskResult)) error {
	if task == nil || task.ID == "" {
		return fmt.Errorf("临时任务 ID 不能为空")
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.isClosedLocked() {
		return ErrEngineClosed
	}
	if _, exists := e.transientCancels[task.ID]; exists {
		return fmt.Errorf("临时任务 %s 已在运行", task.ID)
	}
	if len(e.transientCancels) >= maxTransientJobs {
		return fmt.Errorf("临时命令并发数已达上限 (%d)", maxTransientJobs)
	}

	ctx, cancel := context.WithCancel(context.Background())
	transient := *task
	transient.SkipFileLog = true
	transient.HideConsole = true
	e.transientCancels[transient.ID] = cancel
	e.transientWg.Add(1)
	go func() {
		defer e.transientWg.Done()
		defer cancel()

		// Windows 休眠抑制绑定到调用线程，每个临时任务独立获取和释放。
		if runtime.GOOS == "windows" {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			PreventSleep()
			defer AllowSleep()
		}
		res := e.runner.Run(ctx, &transient)
		if onDone != nil {
			onDone(res)
		}

		e.mu.Lock()
		delete(e.transientCancels, transient.ID)
		e.mu.Unlock()
	}()
	return nil
}

// CancelTransient 请求取消指定临时命令。
func (e *Engine) CancelTransient(taskID string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	cancel, ok := e.transientCancels[taskID]
	if ok {
		cancel()
	}
	return ok
}

// ActiveTransientIDs 返回正在运行或正在清理的临时命令 ID。
func (e *Engine) ActiveTransientIDs() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	ids := make([]string, 0, len(e.transientCancels))
	for id := range e.transientCancels {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}
