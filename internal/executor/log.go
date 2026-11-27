package executor

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// LogEntry 单条结构化日志
type LogEntry struct {
	Timestamp string `json:"timestamp"` // 格式化时间 15:04:05.000
	TaskID    string `json:"task_id"`   // 关联任务 ID
	Stream    string `json:"stream"`    // "stdout", "stderr", "system"
	Message   string `json:"message"`   // 日志文本内容
}

// Broadcaster 日志广播中心，维护历史环形缓冲并分发给所有 WebSocket 订阅者，同时为每个任务维护独立日志
type Broadcaster struct {
	mu             sync.RWMutex
	subscribers    map[chan LogEntry]struct{}
	history        []LogEntry
	maxHistory     int
	taskLogs       map[string][]LogEntry // 单任务独立日志缓冲
	maxTaskLogs    int
	logDir         string
	activeTaskID   string
	activeTaskFile *taskLogWriter
}

// NewBroadcaster 创建日志广播器
func NewBroadcaster(maxHistory int) *Broadcaster {
	if maxHistory <= 0 {
		maxHistory = 1000
	}
	return &Broadcaster{
		subscribers: make(map[chan LogEntry]struct{}),
		history:     make([]LogEntry, 0, maxHistory),
		maxHistory:  maxHistory,
		taskLogs:    make(map[string][]LogEntry),
		maxTaskLogs: 2000,
		logDir:      "logs",
	}
}

// sanitizeTaskID 清洗任务 ID 用于生成安全的文件名
func sanitizeTaskID(id string) string {
	var sb strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			sb.WriteRune(r)
		} else {
			sb.WriteRune('_')
		}
	}
	res := sb.String()
	if res == "" {
		return "unknown"
	}
	return res
}

// StartTaskSession 清空任务内存日志并创建独立会话文件，保留旧文件以隔离延迟 I/O。
func (b *Broadcaster) StartTaskSession(taskID string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.activeTaskFile != nil {
		old := b.activeTaskFile
		b.activeTaskFile = nil
		b.mu.Unlock()
		old.Close()
		b.mu.Lock()
	}

	b.activeTaskID = taskID
	b.taskLogs[taskID] = make([]LogEntry, 0, 100)

	if b.logDir != "" {
		_ = os.MkdirAll(b.logDir, 0755)
		// 即使旧会话的 I/O 尚未返回，也不复用其日志文件。
		f, err := os.CreateTemp(b.logDir, sanitizeTaskID(taskID)+".session-"+time.Now().UTC().Format("20060102T150405.000000000")+"-*.log")
		if err == nil {
			b.activeTaskFile = newTaskLogWriter(f)
		}
	}
}

// EndTaskSession 结束任务专属日志会话并冲刷关闭文件
func (b *Broadcaster) EndTaskSession(taskID string) {
	b.mu.Lock()
	if b.activeTaskID != taskID {
		b.mu.Unlock()
		return
	}
	writer := b.activeTaskFile
	b.activeTaskFile = nil
	b.activeTaskID = ""
	b.mu.Unlock()
	if writer != nil {
		writer.Close()
	}
}

// Subscribe 注册一个订阅通道，并返回历史日志切片
func (b *Broadcaster) Subscribe(bufferSize int) (chan LogEntry, []LogEntry) {
	b.mu.Lock()
	defer b.mu.Unlock()

	ch := make(chan LogEntry, bufferSize)
	b.subscribers[ch] = struct{}{}

	// 复制历史日志副本
	historyCopy := make([]LogEntry, len(b.history))
	copy(historyCopy, b.history)

	return ch, historyCopy
}

// Unsubscribe 取消订阅
func (b *Broadcaster) Unsubscribe(ch chan LogEntry) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if _, ok := b.subscribers[ch]; ok {
		delete(b.subscribers, ch)
		close(ch)
	}
}

// GetHistory 获取历史日志切片副本
func (b *Broadcaster) GetHistory() []LogEntry {
	b.mu.RLock()
	defer b.mu.RUnlock()

	historyCopy := make([]LogEntry, len(b.history))
	copy(historyCopy, b.history)
	return historyCopy
}

// GetTaskHistory 获取特定任务的专属执行日志（内存优先，若为空尝试从持久化文件恢复）
func (b *Broadcaster) GetTaskHistory(taskID string) []LogEntry {
	b.mu.RLock()
	tLogs, ok := b.taskLogs[taskID]
	if ok && len(tLogs) > 0 {
		historyCopy := make([]LogEntry, len(tLogs))
		copy(historyCopy, tLogs)
		b.mu.RUnlock()
		return historyCopy
	}
	logDir := b.logDir
	b.mu.RUnlock()

	if logDir == "" {
		return []LogEntry{}
	}
	filename := filepath.Join(logDir, sanitizeTaskID(taskID)+".log")
	// 按文件名中的会话创建时间选择最新日志，避免旧写入改变选择结果。
	// 同时兼容旧版 task.log 文件。
	sessions, _ := filepath.Glob(filepath.Join(logDir, sanitizeTaskID(taskID)+".session-*.log"))
	if len(sessions) > 0 {
		sort.Strings(sessions)
		filename = sessions[len(sessions)-1]
	}
	f, err := os.Open(filename)
	if err != nil {
		return []LogEntry{}
	}
	defer f.Close()

	var fileLogs []LogEntry
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) == 3 {
			stream := strings.Trim(parts[1], "[]")
			fileLogs = append(fileLogs, LogEntry{
				Timestamp: parts[0],
				TaskID:    taskID,
				Stream:    stream,
				Message:   parts[2],
			})
		} else if len(parts) > 0 && strings.TrimSpace(line) != "" {
			fileLogs = append(fileLogs, LogEntry{
				Timestamp: "",
				TaskID:    taskID,
				Stream:    "stdout",
				Message:   line,
			})
		}
	}
	return fileLogs
}

// Broadcast 推送一条新日志
func (b *Broadcaster) Broadcast(entry LogEntry) {
	b.mu.Lock()
	defer b.mu.Unlock()

	// 1. 记录到全局历史缓冲区 (原地覆盖)
	if len(b.history) >= b.maxHistory {
		copy(b.history, b.history[1:])
		b.history[len(b.history)-1] = entry
	} else {
		b.history = append(b.history, entry)
	}

	// 2. 记录到单任务专属缓冲区与持久化文件
	if entry.TaskID != "" && entry.TaskID != "SCHEDULER" {
		tLogs := b.taskLogs[entry.TaskID]
		if len(tLogs) >= b.maxTaskLogs {
			copy(tLogs, tLogs[1:])
			tLogs[len(tLogs)-1] = entry
		} else {
			tLogs = append(tLogs, entry)
		}
		b.taskLogs[entry.TaskID] = tLogs

		if b.activeTaskFile != nil && b.activeTaskID == entry.TaskID {
			select {
			case b.activeTaskFile.queue <- entry:
			default:
				b.activeTaskFile.dropped++
			}
		}
	}

	// 3. 非阻塞推送到各个订阅者
	for ch := range b.subscribers {
		select {
		case ch <- entry:
		default:
		}
	}
}

// taskLogWriter 使用有界队列异步写盘，避免慢磁盘阻塞管道读取。
// 会话生命周期与入队操作由 Broadcaster.mu 串行保护。
type taskLogWriter struct {
	queue     chan LogEntry
	done      chan struct{}
	dropped   int
	file      io.WriteCloser
	stop      chan struct{}
	closeFile sync.Once
}

const retainedTaskSessions = 5

var liveLogFiles = struct {
	sync.Mutex
	paths map[string]bool
}{paths: make(map[string]bool)}

func pruneTaskSessions(path string) {
	name := filepath.Base(path)
	i := strings.LastIndex(name, ".session-")
	if i < 0 {
		return
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(path), name[:i]+".session-*.log"))
	if err != nil {
		return
	}
	sort.Sort(sort.Reverse(sort.StringSlice(files)))
	for index, file := range files {
		if index < retainedTaskSessions {
			continue
		}
		liveLogFiles.Lock()
		live := liveLogFiles.paths[file]
		liveLogFiles.Unlock()
		// 会话路径不复用，已结束的路径不会重新成为活动会话。
		if !live {
			if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
				log.Printf("task log cleanup failed: %v", err)
			}
		}
	}
}

func newTaskLogWriter(f io.WriteCloser) *taskLogWriter {
	w := &taskLogWriter{queue: make(chan LogEntry, 512), done: make(chan struct{}), file: f, stop: make(chan struct{})}
	var path string
	if file, ok := f.(*os.File); ok && strings.Contains(filepath.Base(file.Name()), ".session-") {
		path = file.Name()
		liveLogFiles.Lock()
		liveLogFiles.paths[path] = true
		liveLogFiles.Unlock()
	}
	go func() {
		defer close(w.done)
		defer func() {
			if path != "" {
				liveLogFiles.Lock()
				delete(liveLogFiles.paths, path)
				liveLogFiles.Unlock()
				pruneTaskSessions(path)
			}
		}()
		defer w.releaseFile()
		buffer := bufio.NewWriterSize(f, 64*1024)
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		var writeErr error
		defer func() {
			if writeErr != nil {
				log.Printf("task log write failed: %v", writeErr)
			}
		}()
		for {
			select {
			case <-w.stop:
				return
			default:
			}
			select {
			case <-w.stop:
				return
			case entry, ok := <-w.queue:
				if !ok {
					if err := buffer.Flush(); err != nil {
						writeErr = err
					}
					return
				}
				if writeErr == nil {
					_, writeErr = fmt.Fprintf(buffer, "%s\t[%s]\t%s\n", entry.Timestamp, entry.Stream, entry.Message)
				}
			case <-ticker.C:
				if writeErr == nil {
					writeErr = buffer.Flush()
				}
			}
		}
	}()
	return w
}

func (w *taskLogWriter) Close() {
	w.closeWithTimeout(2 * time.Second)
}

func (w *taskLogWriter) releaseFile() {
	w.closeFile.Do(func() { _ = w.file.Close() })
}

func (w *taskLogWriter) closeWithTimeout(timeout time.Duration) {
	if w.dropped > 0 {
		log.Printf("task log disk queue overflow: %d entries omitted from file", w.dropped)
	}
	close(w.queue)
	select {
	case <-w.done:
	case <-time.After(timeout):
		log.Print("task log drain timed out")
		close(w.stop)
		// 在后台关闭文件，避免底层关闭操作阻塞调用方。
		// 即使设备延迟响应关闭，独立会话路径仍能隔离旧写入。
		go w.releaseFile()
	}
}

// EmitSystemLog 快速输出一条调度系统级日志
func (b *Broadcaster) EmitSystemLog(taskID, message string) {
	b.Broadcast(LogEntry{
		Timestamp: time.Now().Format("15:04:05.000"),
		TaskID:    taskID,
		Stream:    "system",
		Message:   message,
	})
}
