package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"autonexus/internal/config"
	"autonexus/internal/executor"
	"autonexus/internal/maa"
)

// ErrEngineBusy 表示引擎当前已有任务或冷却正在占用执行槽位。
var ErrEngineBusy = errors.New("当前引擎正在运行中")

// ErrEngineClosed 表示调度引擎已关闭，拒绝接收新的调度或临时任务。
var ErrEngineClosed = errors.New("调度引擎已关闭")

var errScheduleChanged = errors.New("调度计划已变更")

const (
	defaultScheduleRetryInterval = 30 * time.Second
	defaultScheduleRetryMaxWait  = 6 * time.Hour
)

type queueMode uint8

const (
	queueManual queueMode = iota
	queueForced
	queueScheduled
)

// State 状态机状态枚举
type State string

const (
	StateIdle            State = "IDLE"             // 空闲待命
	StatePrepare         State = "PREPARE"          // 准备就绪中
	StateRunning         State = "RUNNING"          // 任务执行中
	StateWaitingSchedule State = "WAITING_SCHEDULE" // 等待日常刷新时间到达
	StateCooling         State = "COOLING"          // 任务间冷却缓冲中 (释放显存与句柄)
	StateStopping        State = "STOPPING"         // 正在急停中断
)

// StatusSnapshot 引擎状态快照，用于 REST API 和前端展示
type StatusSnapshot struct {
	State                 State                  `json:"state"`
	CurrentTaskID         string                 `json:"current_task_id,omitempty"`
	CurrentTaskName       string                 `json:"current_task_name,omitempty"`
	CurrentTaskIndex      int                    `json:"current_task_index"`
	TotalTasksCount       int                    `json:"total_tasks_count"`
	ElapsedSeconds        int64                  `json:"elapsed_seconds"`
	TotalElapsedSeconds   int64                  `json:"total_elapsed_seconds"`
	CooldownRemaining     int                    `json:"cooldown_remaining"`
	ScheduleWaitRemaining int64                  `json:"schedule_wait_remaining,omitempty"`
	ScheduleWaitTarget    string                 `json:"schedule_wait_target,omitempty"`
	ScheduleEnabled       bool                   `json:"schedule_enabled"`
	ScheduleTime          string                 `json:"schedule_time"`
	TodaySchedule         string                 `json:"today_schedule,omitempty"`
	TodaySuggestion       string                 `json:"today_schedule_suggestion,omitempty"`
	ScheduleNextRun       string                 `json:"schedule_next_run,omitempty"`
	LANEnabled            bool                   `json:"lan_enabled"`
	AuthTokenSet          bool                   `json:"auth_token_set"` // 是否已设置访问密码 (与局域网开关解耦，避免界面误判)
	Theme                 string                 `json:"theme"`          // 界面主题模式: auto/dark/light
	Tasks                 []*config.TaskConfig   `json:"tasks"`
	AgentAllowedTaskIDs   []string               `json:"agent_allowed_task_ids"`
	LastResults           []*executor.TaskResult `json:"last_results"`
}

// Engine 核心串行状态机调度引擎
type Engine struct {
	mu                    sync.RWMutex
	state                 State
	currentTaskID         string
	currentTaskName       string
	currentTaskIndex      int
	taskStartTime         time.Time
	totalStartTime        time.Time
	totalElapsedSeconds   int64
	cooldownRemaining     int
	scheduleWaitRemaining int64
	scheduleWaitTarget    string
	skipWaitChan          chan struct{}

	cancelFunc  context.CancelFunc
	configMgr   *config.Manager
	runner      *executor.Runner
	broadcaster *executor.Broadcaster

	lastResults      []*executor.TaskResult
	transientCancels map[string]context.CancelFunc
	transientWg      sync.WaitGroup

	schedulerDone         chan struct{}
	scheduleReloadChan    chan struct{}
	stopSchedulerChan     chan struct{}
	scheduleRetryInterval time.Duration
	scheduleRetryMaxWait  time.Duration
}

// NewEngine 创建调度引擎
func NewEngine(cfgMgr *config.Manager, runner *executor.Runner, b *executor.Broadcaster) *Engine {
	eng := &Engine{
		state:                 StateIdle,
		configMgr:             cfgMgr,
		runner:                runner,
		broadcaster:           b,
		lastResults:           make([]*executor.TaskResult, 0),
		transientCancels:      make(map[string]context.CancelFunc),
		skipWaitChan:          make(chan struct{}, 1),
		schedulerDone:         make(chan struct{}),
		scheduleReloadChan:    make(chan struct{}, 1),
		stopSchedulerChan:     make(chan struct{}),
		scheduleRetryInterval: defaultScheduleRetryInterval,
		scheduleRetryMaxWait:  defaultScheduleRetryMaxWait,
	}

	go func() {
		defer close(eng.schedulerDone)
		eng.schedulerLoop()
	}()
	return eng
}

// NotifyScheduleChanged 当自动调度配置更新时唤醒后台定时器重新计算
func (e *Engine) NotifyScheduleChanged() {
	select {
	case e.scheduleReloadChan <- struct{}{}:
	default:
	}
}

// PrepareRestart 仅在空闲时注册登录任务，成功后关闭执行入口，失败继续运行。
func (e *Engine) PrepareRestart(register func() error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.checkCanStartLocked("无法重启"); err != nil {
		return err
	}
	if len(e.transientCancels) != 0 {
		return errors.New("临时命令正在运行，请结束后重试")
	}
	if err := register(); err != nil {
		return err
	}
	close(e.stopSchedulerChan)
	return nil
}

// Close 停止后台调度器、中止队列并等待所有临时命令清理（幂等）。
func (e *Engine) Close() {
	e.mu.Lock()
	if !e.isClosedLocked() && e.stopSchedulerChan != nil {
		close(e.stopSchedulerChan)
	}
	for _, cancel := range e.transientCancels {
		cancel()
	}
	e.mu.Unlock()
	_ = e.StopQueue()
	e.transientWg.Wait()
	if e.schedulerDone != nil {
		<-e.schedulerDone
	}
}

func (e *Engine) isClosedLocked() bool {
	select {
	case <-e.stopSchedulerChan:
		return true
	default:
		return false
	}
}

func (e *Engine) checkCanStartLocked(action string) error {
	if e.isClosedLocked() {
		return ErrEngineClosed
	}
	if e.state != StateIdle {
		return fmt.Errorf("%w (状态: %s)，%s", ErrEngineBusy, e.state, action)
	}
	return nil
}

// GetStatus 获取当前引擎状态快照
func (e *Engine) GetStatus() StatusSnapshot {
	e.mu.RLock()
	defer e.mu.RUnlock()

	cfg := e.configMgr.Get()
	now := time.Now()

	var elapsed int64
	if !e.taskStartTime.IsZero() && (e.state == StateRunning || e.state == StateCooling) {
		elapsed = int64(time.Since(e.taskStartTime).Seconds())
	}
	totalElapsed := e.totalElapsedSeconds
	if !e.totalStartTime.IsZero() && e.state != StateIdle {
		totalElapsed = int64(time.Since(e.totalStartTime).Seconds())
	}

	resultsCopy := make([]*executor.TaskResult, len(e.lastResults))
	copy(resultsCopy, e.lastResults)

	// 动态计算每个任务在当前日常周期内是否已完成，并检测是否是 MAA 自动化项目
	tasksCopy := make([]*config.TaskConfig, len(cfg.Tasks))
	for i, t := range cfg.Tasks {
		item := *t
		item.IsCompletedToday = config.IsTaskCompletedInCurrentCycle(t, now)
		if maa.HasInterface(t.WorkingDir, t.Executable) {
			item.IsMAA = true
		}
		tasksCopy[i] = &item
	}

	var nextRunStr, todaySchedule, todaySuggestion string
	if cfg.ScheduleEnabled {
		nextRun := CalculateNextScheduleRun(cfg.ScheduleTime, now)
		nextRunStr = nextRun.Format("2006-01-02 15:04:05")
		if at := cfg.TodayScheduleAt(now); !at.IsZero() {
			todaySchedule = cfg.TodaySchedule
			if at.After(now) && at.Before(nextRun) {
				nextRunStr = at.Format("2006-01-02 15:04:05")
			}
		} else if e.state == StateIdle && nextRun.Day() != now.Day() {
			suggested := now.Add(10 * time.Minute)
			if suggested.Day() == now.Day() {
				for _, task := range tasksCopy {
					if task.Enabled && !task.IsCompletedToday {
						todaySuggestion = suggested.Format(config.TodayScheduleLayout)
						break
					}
				}
			}
		}
	}

	return StatusSnapshot{
		State:                 e.state,
		CurrentTaskID:         e.currentTaskID,
		CurrentTaskName:       e.currentTaskName,
		CurrentTaskIndex:      e.currentTaskIndex,
		TotalTasksCount:       len(cfg.Tasks),
		ElapsedSeconds:        elapsed,
		TotalElapsedSeconds:   totalElapsed,
		CooldownRemaining:     e.cooldownRemaining,
		ScheduleWaitRemaining: e.scheduleWaitRemaining,
		ScheduleWaitTarget:    e.scheduleWaitTarget,
		ScheduleEnabled:       cfg.ScheduleEnabled,
		ScheduleTime:          cfg.ScheduleTime,
		ScheduleNextRun:       nextRunStr,
		TodaySchedule:         todaySchedule,
		TodaySuggestion:       todaySuggestion,
		LANEnabled:            cfg.LANEnabled,
		AuthTokenSet:          cfg.AuthToken != "",
		Theme:                 cfg.Theme,
		Tasks:                 tasksCopy,
		AgentAllowedTaskIDs:   cfg.MCP.AllowedTaskIDs,
		LastResults:           resultsCopy,
	}
}

// StartQueue 手动启动串行任务队列，补跑当前日常周期内未完成的任务。force 为 true 时执行所有已启用任务。
func (e *Engine) StartQueue(force bool) error {
	if force {
		return e.startQueue(queueForced)
	}
	return e.startQueue(queueManual)
}

func (e *Engine) startQueue(mode queueMode) error {
	e.mu.Lock()
	if err := e.checkCanStartLocked("无法重复启动"); err != nil {
		e.mu.Unlock()
		return err
	}

	e.startQueueLocked(mode)
	return nil
}

func (e *Engine) startScheduledQueue(daily, today string) error {
	e.mu.Lock()
	if err := e.checkCanStartLocked("无法重复启动"); err != nil {
		e.mu.Unlock()
		return err
	}
	claimed, err := e.configMgr.ClaimScheduledRun(daily, today, time.Now())
	if err != nil || !claimed {
		e.mu.Unlock()
		if err != nil {
			return err
		}
		return errScheduleChanged
	}
	e.startQueueLocked(queueScheduled)
	return nil
}

// startQueueLocked 接管队列并释放 e.mu，再启动共用执行循环。
func (e *Engine) startQueueLocked(mode queueMode) {
	ctx, cancel := context.WithCancel(context.Background())
	e.cancelFunc = cancel
	e.state = StatePrepare
	e.totalStartTime = time.Now()
	e.totalElapsedSeconds = 0
	e.lastResults = make([]*executor.TaskResult, 0)
	e.mu.Unlock()

	PreventSleep()

	if mode == queueForced {
		e.broadcaster.EmitSystemLog("SCHEDULER", "================ 调度队列已启动 (强制全跑模式) ================")
	} else {
		e.broadcaster.EmitSystemLog("SCHEDULER", "================ 调度队列已启动 (智能日常模式) ================")
	}

	go e.runQueueLoop(ctx, mode)
}

// SkipScheduleWait 取消当前刷新等待，仍检查日常周期完成状态
func (e *Engine) SkipScheduleWait() error {
	e.mu.RLock()
	st := e.state
	e.mu.RUnlock()

	if st != StateWaitingSchedule {
		return fmt.Errorf("当前未处于等待刷新时间状态")
	}

	select {
	case e.skipWaitChan <- struct{}{}:
	default:
	}
	return nil
}

// RunSingleTask 单独触发运行某一个任务（便于独立调试与补跑）
func (e *Engine) RunSingleTask(taskID string) error {
	e.mu.Lock()
	if err := e.checkCanStartLocked("无法单独启动"); err != nil {
		e.mu.Unlock()
		return err
	}

	cfg := e.configMgr.Get()
	var targetTask *config.TaskConfig
	for _, t := range cfg.Tasks {
		if t.ID == taskID {
			targetTask = t
			break
		}
	}
	if targetTask == nil {
		e.mu.Unlock()
		return fmt.Errorf("未找到 ID 为 %s 的任务", taskID)
	}

	ctx, cancel := context.WithCancel(context.Background())
	e.cancelFunc = cancel
	e.state = StatePrepare
	e.totalStartTime = time.Now()
	e.totalElapsedSeconds = 0
	e.lastResults = make([]*executor.TaskResult, 0)
	e.mu.Unlock()

	PreventSleep()
	e.broadcaster.EmitSystemLog("SCHEDULER", fmt.Sprintf(">>> 独立执行单个任务: %s", targetTask.Name))

	go func() {
		defer e.finishRun("================ 单项任务执行完毕，回到待命状态 ================")

		e.executeOneTask(ctx, targetTask, 0, 1)
	}()

	return nil
}

// finishRun 清理队列或单项任务的调度状态并解除休眠抑制。
func (e *Engine) finishRun(doneLog string) {
	AllowSleep()
	e.mu.Lock()
	e.state = StateIdle
	e.currentTaskID = ""
	e.currentTaskName = ""
	e.currentTaskIndex = 0
	e.cooldownRemaining = 0
	e.scheduleWaitRemaining = 0
	e.scheduleWaitTarget = ""
	e.taskStartTime = time.Time{}
	e.totalElapsedSeconds = int64(time.Since(e.totalStartTime).Seconds())
	e.totalStartTime = time.Time{}
	e.cancelFunc = nil
	e.mu.Unlock()
	e.broadcaster.EmitSystemLog("SCHEDULER", doneLog)
}

// StopQueue 急停当前任务与中断后续所有队列
func (e *Engine) StopQueue() error {
	e.mu.Lock()
	if e.state == StateIdle {
		e.mu.Unlock()
		return nil
	}

	e.state = StateStopping
	cancel := e.cancelFunc
	e.mu.Unlock()

	e.broadcaster.EmitSystemLog("SCHEDULER", "!!! 收到急停指令，正在强杀当前进程并中止队列...")
	if cancel != nil {
		cancel()
	}
	return nil
}

// planQueueTask 按任务预计执行时所在的日常周期检查完成状态。
func planQueueTask(mode queueMode, task *config.TaskConfig, now time.Time) (completed bool, wait time.Duration) {
	if mode == queueForced {
		return false, 0
	}
	if mode == queueScheduled {
		wait = config.GetWaitDurationUntilRefresh(task.RefreshTime, now)
	}
	return config.IsTaskCompletedInCurrentCycle(task, now.Add(wait)), wait
}

// runQueueLoop 串行执行队列循环
func (e *Engine) runQueueLoop(ctx context.Context, mode queueMode) {
	defer e.finishRun("================ 队列全部完成，系统已就绪 ================")

	cfg := e.configMgr.Get()
	total := len(cfg.Tasks)

	for idx, task := range cfg.Tasks {
		select {
		case <-ctx.Done():
			e.broadcaster.EmitSystemLog("SCHEDULER", "队列调度已被用户中断退出")
			return
		default:
		}

		if !task.Enabled {
			e.broadcaster.EmitSystemLog("SCHEDULER", fmt.Sprintf("[-] 跳过已禁用任务: %s", task.Name))
			continue
		}

		completed, waitDur := planQueueTask(mode, task, time.Now())
		if completed {
			e.broadcaster.EmitSystemLog("SCHEDULER", fmt.Sprintf("[-] 任务 [%s] 在本次执行对应的日常周期内已完成，自动跳过", task.Name))
			continue
		}

		if waitDur > 0 {
			// 倒计时向上取整，避免任务在刷新前启动并记入旧周期。
			waitSec := int64((waitDur + time.Second - 1) / time.Second)
			e.mu.Lock()
			e.state = StateWaitingSchedule
			e.currentTaskID = task.ID
			e.currentTaskName = task.Name
			e.currentTaskIndex = idx + 1
			e.scheduleWaitTarget = task.RefreshTime
			e.scheduleWaitRemaining = waitSec
			e.mu.Unlock()

			e.broadcaster.EmitSystemLog("SCHEDULER", fmt.Sprintf("⏳ 任务 [%s] 尚未到达日常刷新时刻 (%s)，进入静默休眠等待 (剩余 %s)...", task.Name, task.RefreshTime, waitDur.Round(time.Second)))

			ticker := time.NewTicker(1 * time.Second)
			skipWait := false

		waitLoop:
			for {
				select {
				case <-ctx.Done():
					ticker.Stop()
					return
				case <-e.skipWaitChan:
					ticker.Stop()
					skipWait = true
					e.broadcaster.EmitSystemLog("SCHEDULER", fmt.Sprintf("⚡ 收到跳过等待指令，取消任务 [%s] 的刷新等待", task.Name))
					break waitLoop
				case <-ticker.C:
					e.mu.Lock()
					e.scheduleWaitRemaining--
					rem := e.scheduleWaitRemaining
					e.mu.Unlock()

					if rem <= 0 {
						ticker.Stop()
						break waitLoop
					}
				}
			}

			e.mu.Lock()
			e.scheduleWaitRemaining = 0
			e.scheduleWaitTarget = ""
			e.mu.Unlock()

			if skipWait && config.IsTaskCompletedInCurrentCycle(task, time.Now()) {
				e.broadcaster.EmitSystemLog("SCHEDULER", fmt.Sprintf("[-] 任务 [%s] 在当前日常周期内已完成，自动跳过", task.Name))
				continue
			}
			if !skipWait {
				e.broadcaster.EmitSystemLog("SCHEDULER", fmt.Sprintf("⏰ 刷新时刻已到，开始拉起任务 [%s]...", task.Name))
			}
		}

		e.executeOneTask(ctx, task, idx, total)

		// 检查中断
		select {
		case <-ctx.Done():
			return
		default:
		}

		// 检查后续是否还有已启用的任务，且用户配置了大于 0 的冷却时间
		hasMoreEnabled := false
		for _, nextTask := range cfg.Tasks[idx+1:] {
			if nextTask.Enabled {
				hasMoreEnabled = true
				break
			}
		}

		cooldown := task.CooldownSeconds
		if hasMoreEnabled && cooldown > 0 {
			e.mu.Lock()
			e.state = StateCooling
			e.cooldownRemaining = cooldown
			e.mu.Unlock()

			e.broadcaster.EmitSystemLog("SCHEDULER", fmt.Sprintf("进入系统冷却缓冲 (%d 秒)，等待显存与系统句柄彻底释放...", cooldown))

			for c := cooldown; c > 0; c-- {
				e.mu.Lock()
				e.cooldownRemaining = c
				e.mu.Unlock()

				select {
				case <-ctx.Done():
					return
				case <-time.After(1 * time.Second):
				}
			}

			e.mu.Lock()
			e.cooldownRemaining = 0
			e.mu.Unlock()
		}
	}
}

func (e *Engine) executeOneTask(ctx context.Context, task *config.TaskConfig, idx, total int) *executor.TaskResult {
	startTime := time.Now()

	e.mu.Lock()
	if ctx.Err() != nil || e.state == StateStopping || e.isClosedLocked() {
		e.mu.Unlock()
		return &executor.TaskResult{
			TaskID:   task.ID,
			Success:  false,
			ErrorMsg: "任务已在启动前取消",
		}
	}
	e.state = StateRunning
	e.currentTaskID = task.ID
	e.currentTaskName = task.Name
	e.currentTaskIndex = idx + 1
	e.taskStartTime = startTime
	e.mu.Unlock()

	// 若该任务指定了 MAA 执行配置预设，确保在启动该进程前激活该预设
	if task.MAAConfigID != "" {
		resolvedID, resolvedName, rebound, err := maa.ResolveActiveProfile(task.WorkingDir, task.Executable, task.MAAConfigID, task.MAAConfigName)
		if err != nil {
			errStr := fmt.Sprintf("激活 MAA 预设失败: %v", err)
			e.broadcaster.EmitSystemLog("SCHEDULER", fmt.Sprintf("❌ [MAA] %s", errStr))
			res := &executor.TaskResult{
				TaskID:   task.ID,
				Success:  false,
				ErrorMsg: errStr,
				Duration: time.Since(startTime),
			}
			startTimeStr := startTime.Format("2006-01-02 15:04:05")
			_ = e.configMgr.UpdateTaskRunStats(task.ID, startTimeStr, res.Duration.Round(time.Millisecond).String(), false, errStr)
			e.mu.Lock()
			e.lastResults = append(e.lastResults, res)
			e.mu.Unlock()
			return res
		}
		if rebound {
			if err := e.configMgr.UpdateTaskMAABinding(task.ID, resolvedID, resolvedName); err != nil {
				e.broadcaster.EmitSystemLog("SCHEDULER", fmt.Sprintf("⚠️ [MAA] 已迁移预设绑定至 %s (%s)，但保存绑定失败: %v", resolvedName, resolvedID, err))
			} else {
				task.MAAConfigID, task.MAAConfigName = resolvedID, resolvedName
				e.broadcaster.EmitSystemLog("SCHEDULER", fmt.Sprintf("🔄 [MAA] 预设 ID 已变化，绑定已迁移: %s (%s)", resolvedName, resolvedID))
			}
		} else if resolvedName != "" {
			e.broadcaster.EmitSystemLog("SCHEDULER", fmt.Sprintf("🎯 [MAA] 已激活执行预设: %s", resolvedName))
		}
	}

	e.broadcaster.EmitSystemLog("SCHEDULER", fmt.Sprintf("[%d/%d] 开始执行: %s", idx+1, total, task.Name))

	res := e.runner.Run(ctx, task)

	// 记录并落盘最近一次启动时间与运行时长
	startTimeStr := startTime.Format("2006-01-02 15:04:05")
	var durationStr string
	if res.Duration < time.Second {
		durationStr = res.Duration.Round(time.Millisecond).String()
	} else {
		durationStr = res.Duration.Round(time.Second).String()
	}
	_ = e.configMgr.UpdateTaskRunStats(task.ID, startTimeStr, durationStr, res.Success, res.ErrorMsg)

	e.mu.Lock()
	e.lastResults = append(e.lastResults, res)
	e.mu.Unlock()

	return res
}

// CalculateNextScheduleRun 计算下一次自动调度的触发时间点
func CalculateNextScheduleRun(scheduleTimeStr string, now time.Time) time.Time {
	h, m := config.ParseHourMinute(scheduleTimeStr, 4, 5)
	target := time.Date(now.Year(), now.Month(), now.Day(), h, m, 0, 0, now.Location())
	if !now.Before(target) {
		target = target.AddDate(0, 0, 1)
	}
	return target
}

// schedulerLoop 统一选择每日固定时间和今日一次性计划。
func (e *Engine) schedulerLoop() {
	var dailyAt time.Time
	var dailyTime string
	for {
		cfg := e.configMgr.Get()
		if !cfg.ScheduleEnabled {
			dailyAt = time.Time{}
			select {
			case <-e.stopSchedulerChan:
				return
			case <-e.scheduleReloadChan:
				continue
			}
		}

		now := time.Now()
		if dailyAt.IsZero() || dailyTime != cfg.ScheduleTime {
			dailyTime = cfg.ScheduleTime
			dailyAt = CalculateNextScheduleRun(dailyTime, now)
		}
		todayAt := cfg.TodayScheduleAt(now)
		if cfg.TodaySchedule != "" && (todayAt.IsZero() || !now.Before(todayAt.Add(e.scheduleRetryMaxWait))) {
			if err := e.configMgr.ClearTodaySchedule(cfg.TodaySchedule); err != nil {
				e.broadcaster.EmitSystemLog("SCHEDULER", fmt.Sprintf("清理过期今日调度失败: %v", err))
			}
			todayAt = time.Time{}
		}
		nextRun := dailyAt
		if !todayAt.IsZero() && todayAt.Before(nextRun) {
			nextRun = todayAt
		}

		timer := time.NewTimer(nextRun.Sub(now))
		select {
		case <-e.stopSchedulerChan:
			timer.Stop()
			return
		case <-e.scheduleReloadChan:
			timer.Stop()
			continue
		case <-timer.C:
			dailyDue := !dailyAt.After(nextRun)
			var today string
			if !todayAt.IsZero() && !todayAt.After(nextRun) {
				today = cfg.TodaySchedule
			}
			started := e.triggerScheduledQueue(dailyTime, dailyDue, today, nextRun)
			// 一次接管可以覆盖忙碌期间同时到点的两个计划。
			if dailyDue || started && !dailyAt.After(time.Now()) {
				dailyAt = CalculateNextScheduleRun(dailyTime, time.Now())
			}
			select {
			case <-e.stopSchedulerChan:
				return
			default:
			}
		}
	}
}

func (e *Engine) isScheduleCurrent(dailyTime string, dailyDue bool, today string) bool {
	cfg := e.configMgr.Get()
	return cfg.ScheduleEnabled && cfg.ScheduleTime == dailyTime && (dailyDue ||
		today != "" && cfg.TodaySchedule == today && !cfg.TodayScheduleAt(time.Now()).IsZero())
}

// triggerScheduledQueue 统一触发定时队列并保留原有有限忙碌重试机制。
func (e *Engine) triggerScheduledQueue(dailyTime string, dailyDue bool, today string, scheduledAt time.Time) bool {
	if !e.isScheduleCurrent(dailyTime, dailyDue, today) {
		return false
	}
	var daily string
	if dailyDue {
		daily = dailyTime
	}
	label := daily
	if today != "" {
		label = today
	}
	e.broadcaster.EmitSystemLog("SCHEDULER", fmt.Sprintf("⏰ 到达自动调度时刻 (%s)，自动启动日常任务队列...", label))
	interval := e.scheduleRetryInterval
	maxWait := e.scheduleRetryMaxWait
	deadline := scheduledAt.Add(maxWait)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for retry := false; ; retry = true {
		if !e.isScheduleCurrent(dailyTime, dailyDue, today) {
			return false
		}
		if !time.Now().Before(deadline) {
			e.broadcaster.EmitSystemLog("SCHEDULER", fmt.Sprintf("⚠️ 调度 (%s) 重试超过最长等待上限 (%s)，本次放弃", label, maxWait))
			return false
		}
		err := e.startScheduledQueue(daily, today)
		if err == nil {
			if retry {
				e.broadcaster.EmitSystemLog("SCHEDULER", "⏰ 引擎空闲，已补拉定时调度队列")
			}
			return true
		}
		if errors.Is(err, ErrEngineClosed) || errors.Is(err, errScheduleChanged) {
			return false
		}
		if !errors.Is(err, ErrEngineBusy) {
			e.broadcaster.EmitSystemLog("SCHEDULER", fmt.Sprintf("自动调度启动失败: %v", err))
		} else if !retry {
			e.broadcaster.EmitSystemLog("SCHEDULER", fmt.Sprintf("⏳ 调度 (%s) 触发时引擎正忙，将每 %s 重试一次（最长等待 %s）...", label, interval, maxWait))
		}
	waitRetry:
		for {
			select {
			case <-e.stopSchedulerChan:
				return false
			case <-e.scheduleReloadChan:
				if !e.isScheduleCurrent(dailyTime, dailyDue, today) {
					return false
				}
			case <-ticker.C:
				break waitRetry
			}
		}
	}
}
