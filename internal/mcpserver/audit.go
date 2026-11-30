package mcpserver

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	defaultAuditFile        = "logs/mcp-audit.jsonl"
	defaultMaxAuditBytes    = 10 * 1024 * 1024
	defaultMaxAuditArchives = 5
	defaultMaxAuditMemory   = 500
	maxAuditErrorBytes      = 512
)

// AuditEntry 仅记录精简后的 MCP 调用元数据，避免将文件正文、命令参数或输出留存落盘。
type AuditEntry struct {
	ID              string `json:"id"`
	Timestamp       string `json:"timestamp"`
	DeviceName      string `json:"device_name,omitempty"`
	RemoteAddr      string `json:"remote_addr,omitempty"`
	PermissionLevel string `json:"permission_level,omitempty"`
	Tool            string `json:"tool,omitempty"`
	Action          string `json:"action,omitempty"`
	Decision        string `json:"decision"` // allowed / denied / auth_failed
	DenyReason      string `json:"deny_reason,omitempty"`
	Target          string `json:"target,omitempty"`
	Bytes           int64  `json:"bytes,omitempty"`
	TaskID          string `json:"task_id,omitempty"`
	Success         bool   `json:"success"`
	DurationMs      int64  `json:"duration_ms"`
	ExitCode        *int   `json:"exit_code,omitempty"`
	Error           string `json:"error,omitempty"`
}

// AuditFilter 描述审计记录筛选条件。
type AuditFilter struct {
	Tool     string
	Decision string
	Query    string
	Limit    int
}

// AuditLogger 管理持久化 JSONL 审计日志写入、按体积轮转以及近期索引查询。
type AuditLogger struct {
	mu           sync.Mutex
	filePath     string
	maxFileBytes int64
	maxArchives  int
	maxMem       int
	entries      []AuditEntry
}

// NewAuditLogger 创建或恢复 MCP 审计日志器；若 filePath 为空默认使用 logs/mcp-audit.jsonl。
func NewAuditLogger(filePath string) *AuditLogger {
	if strings.TrimSpace(filePath) == "" {
		filePath = defaultAuditFile
	}
	l := &AuditLogger{
		filePath:     filepath.Clean(filePath),
		maxFileBytes: defaultMaxAuditBytes,
		maxArchives:  defaultMaxAuditArchives,
		maxMem:       defaultMaxAuditMemory,
	}
	l.loadRecentFromDisk()
	return l
}

// FilePath 返回当前主审计文件路径。
func (l *AuditLogger) FilePath() string {
	return l.filePath
}

// Record 写入一条 MCP 元数据审计记录并按体积轮转。
func (l *AuditLogger) Record(entry AuditEntry) {
	now := time.Now()
	if entry.Timestamp == "" {
		entry.Timestamp = now.Format("2006-01-02T15:04:05.000Z07:00")
	}
	if entry.ID == "" {
		var rnd [4]byte
		_, _ = rand.Read(rnd[:])
		entry.ID = fmt.Sprintf("aud_%d_%s", now.UnixMilli(), hex.EncodeToString(rnd[:]))
	}
	entry.DenyReason = truncateAuditText(entry.DenyReason, maxAuditErrorBytes)
	entry.Error = truncateAuditText(entry.Error, maxAuditErrorBytes)

	lineBytes, err := json.Marshal(entry)
	if err != nil {
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	l.appendMemoryLocked(entry)

	dir := filepath.Dir(l.filePath)
	if dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0755)
	}
	l.rotateIfNeededLocked()

	f, err := os.OpenFile(l.filePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return
	}
	_, _ = f.Write(append(lineBytes, '\n'))
	_ = f.Close()
}

// Query 按倒序筛选返回近期审计记录。
func (l *AuditLogger) Query(filter AuditFilter) []AuditEntry {
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > l.maxMem {
		limit = l.maxMem
	}
	toolFilter := strings.TrimSpace(filter.Tool)
	decisionFilter := strings.TrimSpace(filter.Decision)
	queryLower := strings.ToLower(strings.TrimSpace(filter.Query))

	l.mu.Lock()
	defer l.mu.Unlock()

	out := make([]AuditEntry, 0, min(limit, len(l.entries)))
	for i := len(l.entries) - 1; i >= 0; i-- {
		e := l.entries[i]
		if toolFilter != "" && !strings.EqualFold(e.Tool, toolFilter) {
			continue
		}
		if decisionFilter != "" && !strings.EqualFold(e.Decision, decisionFilter) {
			continue
		}
		if queryLower != "" && !auditEntryMatches(e, queryLower) {
			continue
		}
		out = append(out, cloneAuditEntry(e))
		if len(out) >= limit {
			break
		}
	}
	return out
}

func (l *AuditLogger) appendMemoryLocked(entry AuditEntry) {
	if len(l.entries) >= l.maxMem {
		copy(l.entries, l.entries[1:])
		l.entries[len(l.entries)-1] = cloneAuditEntry(entry)
		return
	}
	l.entries = append(l.entries, cloneAuditEntry(entry))
}

func (l *AuditLogger) rotateIfNeededLocked() {
	info, err := os.Stat(l.filePath)
	if err != nil || info.Size() < l.maxFileBytes {
		return
	}
	for i := l.maxArchives; i >= 1; i-- {
		dst := fmt.Sprintf("%s.%d", l.filePath, i)
		if i == l.maxArchives {
			_ = os.Remove(dst)
			continue
		}
		src := fmt.Sprintf("%s.%d", l.filePath, i)
		next := fmt.Sprintf("%s.%d", l.filePath, i+1)
		if _, err := os.Stat(src); err == nil {
			_ = os.Rename(src, next)
		}
	}
	_ = os.Rename(l.filePath, l.filePath+".1")
}

func (l *AuditLogger) loadRecentFromDisk() {
	f, err := os.Open(l.filePath)
	if err != nil {
		return
	}
	defer f.Close()

	var loaded []AuditEntry
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var entry AuditEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		loaded = append(loaded, entry)
	}
	if len(loaded) > l.maxMem {
		loaded = loaded[len(loaded)-l.maxMem:]
	}
	l.entries = loaded
}

func truncateAuditText(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return fmt.Sprintf("%s...", s[:cut])
}

func auditEntryMatches(e AuditEntry, q string) bool {
	for _, s := range []string{e.Tool, e.Action, e.RemoteAddr, e.Target, e.TaskID, e.DenyReason, e.Error} {
		if strings.Contains(strings.ToLower(s), q) {
			return true
		}
	}
	return false
}

func cloneAuditEntry(src AuditEntry) AuditEntry {
	out := src
	if src.ExitCode != nil {
		code := *src.ExitCode
		out.ExitCode = &code
	}
	return out
}
