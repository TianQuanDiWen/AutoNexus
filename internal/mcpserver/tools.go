package mcpserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"autonexus/internal/config"
	"autonexus/internal/engine"
	"autonexus/internal/executor"
	"autonexus/internal/winsec"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (s *Service) registerReadOnlyTools(srv *mcp.Server) {
	type emptyIn struct{}
	type hostInfoOut struct {
		DeviceName      string                `json:"device_name"`
		Hostname        string                `json:"hostname"`
		OS              string                `json:"os"`
		Arch            string                `json:"arch"`
		PermissionLevel string                `json:"permission_level"`
		LocalOnly       bool                  `json:"local_only"`
		Directories     []config.MCPDirPolicy `json:"directories"`
		AllowedTaskIDs  []string              `json:"allowed_task_ids,omitempty"`
	}
	addAuditedTool(s, srv, "host_info", "获取当前受控设备系统信息、MCP 权限等级与授权范围",
		func(_ context.Context, meta requestMeta, cfg config.MCPConfig, _ emptyIn, aud *AuditEntry) (hostInfoOut, error) {
			aud.Action = "inspect"
			hostname, _ := os.Hostname()
			return hostInfoOut{
				DeviceName:      meta.DeviceName,
				Hostname:        hostname,
				OS:              runtime.GOOS,
				Arch:            runtime.GOARCH,
				PermissionLevel: cfg.PermissionLevel,
				LocalOnly:       cfg.AccessScope == config.MCPAccessLocal,
				Directories:     cfg.Directories,
				AllowedTaskIDs:  cfg.AllowedTaskIDs,
			}, nil
		})

	type taskSummary struct {
		ID               string   `json:"id"`
		Name             string   `json:"name"`
		Enabled          bool     `json:"enabled"`
		WorkingDir       string   `json:"working_dir,omitempty"`
		Args             []string `json:"args,omitempty"`
		TimeoutSeconds   int      `json:"timeout_seconds"`
		CooldownSeconds  int      `json:"cooldown_seconds"`
		RefreshTime      string   `json:"refresh_time,omitempty"`
		LastStartTime    string   `json:"last_start_time,omitempty"`
		LastDuration     string   `json:"last_duration,omitempty"`
		LastSuccess      *bool    `json:"last_success,omitempty"`
		LastError        string   `json:"last_error,omitempty"`
		IsCompletedToday bool     `json:"is_completed_today"`
		IsMAA            bool     `json:"is_maa"`
		MAAConfigID      string   `json:"maa_config_id,omitempty"`
		MAAConfigName    string   `json:"maa_config_name,omitempty"`
	}
	type schedulerStatusOut struct {
		State                engine.State           `json:"state"`
		CurrentTaskID        string                 `json:"current_task_id,omitempty"`
		CurrentTaskName      string                 `json:"current_task_name,omitempty"`
		ElapsedSeconds       int64                  `json:"elapsed_seconds"`
		ScheduleEnabled      bool                   `json:"schedule_enabled"`
		ScheduleTime         string                 `json:"schedule_time"`
		ScheduleNextRun      string                 `json:"schedule_next_run,omitempty"`
		TodaySchedule        string                 `json:"today_schedule,omitempty"`
		Tasks                []taskSummary          `json:"tasks"`
		LastResults          []*executor.TaskResult `json:"last_results,omitempty"`
		ActiveCommandIDs     []string               `json:"active_command_ids"`
		RecentCommandResults []commandResult        `json:"recent_command_results,omitempty"`
	}
	addAuditedTool(s, srv, "scheduler_status", "查看定时调度状态，以及临时命令 ID 和近期最终结果",
		func(_ context.Context, _ requestMeta, _ config.MCPConfig, _ emptyIn, aud *AuditEntry) (schedulerStatusOut, error) {
			aud.Action = "status"
			st := s.engine.GetStatus()
			activeCommands, commandResults := s.commandStatus()
			tasks := make([]taskSummary, 0, len(st.Tasks))
			for _, t := range st.Tasks {
				tasks = append(tasks, taskSummary{
					ID:               t.ID,
					Name:             t.Name,
					Enabled:          t.Enabled,
					WorkingDir:       t.WorkingDir,
					Args:             t.Args,
					TimeoutSeconds:   t.TimeoutSeconds,
					CooldownSeconds:  t.CooldownSeconds,
					RefreshTime:      t.RefreshTime,
					LastStartTime:    t.LastStartTime,
					LastDuration:     t.LastDuration,
					LastSuccess:      t.LastSuccess,
					LastError:        t.LastError,
					IsCompletedToday: t.IsCompletedToday,
					IsMAA:            t.IsMAA,
					MAAConfigID:      t.MAAConfigID,
					MAAConfigName:    t.MAAConfigName,
				})
			}
			return schedulerStatusOut{
				State:                st.State,
				CurrentTaskID:        st.CurrentTaskID,
				CurrentTaskName:      st.CurrentTaskName,
				ElapsedSeconds:       st.ElapsedSeconds,
				ScheduleEnabled:      st.ScheduleEnabled,
				ScheduleTime:         st.ScheduleTime,
				ScheduleNextRun:      st.ScheduleNextRun,
				TodaySchedule:        st.TodaySchedule,
				Tasks:                tasks,
				LastResults:          st.LastResults,
				ActiveCommandIDs:     activeCommands,
				RecentCommandResults: commandResults,
			}, nil
		})

	type getLogsIn struct {
		TaskID string `json:"task_id,omitempty" jsonschema:"可选任务 ID 或临时命令 task_id，留空返回全局近期日志"`
		Tail   int    `json:"tail,omitempty" jsonschema:"返回末尾行数，默认 100，最大 1000"`
		Query  string `json:"query,omitempty" jsonschema:"可选关键字过滤（忽略大小写）"`
		Stream string `json:"stream,omitempty" jsonschema:"可选输出流过滤: stdout/stderr/system"`
	}
	type getLogsOut struct {
		TaskID       string              `json:"task_id,omitempty"`
		TotalMatched int                 `json:"total_matched"`
		Entries      []executor.LogEntry `json:"entries"`
	}
	addAuditedTool(s, srv, "scheduler_get_logs", "读取指定任务或全局近期运行日志以定位执行失败原因",
		func(_ context.Context, _ requestMeta, _ config.MCPConfig, in getLogsIn, aud *AuditEntry) (getLogsOut, error) {
			aud.Action = "get_logs"
			aud.TaskID = strings.TrimSpace(in.TaskID)
			raw := s.broadcaster.GetHistory()
			if aud.TaskID != "" {
				raw = s.broadcaster.GetTaskHistory(aud.TaskID)
			}
			tail := clampInt(in.Tail, 100, 1, 1000)
			queryLower := strings.ToLower(strings.TrimSpace(in.Query))
			streamFilter := strings.TrimSpace(in.Stream)
			filtered := make([]executor.LogEntry, 0, len(raw))
			for _, e := range raw {
				if streamFilter != "" && !strings.EqualFold(e.Stream, streamFilter) {
					continue
				}
				if queryLower != "" && !strings.Contains(strings.ToLower(e.Message), queryLower) {
					continue
				}
				filtered = append(filtered, e)
			}
			total := len(filtered)
			if total > tail {
				filtered = filtered[total-tail:]
			}
			return getLogsOut{
				TaskID:       aud.TaskID,
				TotalMatched: total,
				Entries:      filtered,
			}, nil
		})

	type fsListIn struct {
		Path       string `json:"path" jsonschema:"要列出的绝对目录路径（必须在 MCP 授权目录内）"`
		MaxDepth   int    `json:"max_depth,omitempty" jsonschema:"最大递归深度，默认 1，最大 5"`
		MaxEntries int    `json:"max_entries,omitempty" jsonschema:"最大返回条目数，默认 200，最大 1000"`
	}
	type fsEntry struct {
		Path  string `json:"path"`
		IsDir bool   `json:"is_dir"`
		Size  int64  `json:"size,omitempty"`
	}
	type fsListOut struct {
		Root      string    `json:"root"`
		Truncated bool      `json:"truncated"`
		Entries   []fsEntry `json:"entries"`
	}
	addAuditedTool(s, srv, "fs_list", "列出授权目录内的子目录和文件",
		func(_ context.Context, _ requestMeta, cfg config.MCPConfig, in fsListIn, aud *AuditEntry) (fsListOut, error) {
			aud.Action = "list"
			aud.Target = strings.TrimSpace(in.Path)
			ap, err := OpenAuthorizedPath(cfg, in.Path, false, s.protectedRead, s.protectedWrite)
			if err != nil {
				return fsListOut{}, fmt.Errorf("%w: %v", errToolDenied, err)
			}
			defer ap.Close()
			aud.Target = ap.TargetPath

			info, err := ap.Root.Stat(ap.Rel)
			if err != nil {
				return fsListOut{}, fmt.Errorf("读取目录失败: %w", err)
			}
			if !info.IsDir() {
				return fsListOut{}, fmt.Errorf("目标不是目录: %s", ap.TargetPath)
			}
			maxDepth := clampInt(in.MaxDepth, 1, 1, 5)
			maxEntries := clampInt(in.MaxEntries, 200, 1, 1000)

			var entries []fsEntry
			truncated := false
			rank := PermissionRank(cfg.PermissionLevel)
			rootFS := ap.Root.FS()

			var walk func(relDir string, depth int) error
			walk = func(relDir string, depth int) error {
				items, err := fs.ReadDir(rootFS, relDir)
				if err != nil {
					return err
				}
				for _, item := range items {
					if item.Type()&os.ModeSymlink != 0 {
						continue
					}
					childRel := item.Name()
					if relDir != "." {
						childRel = path.Join(relDir, item.Name())
					}
					full := filepath.Join(ap.RootPath, filepath.FromSlash(childRel))
					if rank < 3 && matchesProtected(full, s.protectedRead) {
						continue
					}
					if len(entries) >= maxEntries {
						truncated = true
						return nil
					}
					var size int64
					if !item.IsDir() {
						if fi, err := item.Info(); err == nil {
							size = fi.Size()
						}
					}
					entries = append(entries, fsEntry{Path: full, IsDir: item.IsDir(), Size: size})
					if item.IsDir() && depth < maxDepth {
						if err := walk(childRel, depth+1); err != nil {
							return err
						}
						if truncated {
							return nil
						}
					}
				}
				return nil
			}
			if err := walk(ap.Rel, 1); err != nil {
				return fsListOut{}, fmt.Errorf("遍历目录失败: %w", err)
			}
			return fsListOut{Root: ap.TargetPath, Truncated: truncated, Entries: entries}, nil
		})

	type fsReadIn struct {
		Path      string `json:"path" jsonschema:"要读取的文件绝对路径"`
		StartLine int    `json:"start_line,omitempty" jsonschema:"起始行号（从 1 开始），默认 1"`
		EndLine   int    `json:"end_line,omitempty" jsonschema:"结束行号（含），留空默认从起始行起读最多 200 行"`
		MaxBytes  int    `json:"max_bytes,omitempty" jsonschema:"单次最大读取字节数，默认 65536，上限 262144"`
	}
	type fsReadOut struct {
		Path       string `json:"path"`
		StartLine  int    `json:"start_line"`
		EndLine    int    `json:"end_line"`
		TotalLines int    `json:"total_lines"`
		Truncated  bool   `json:"truncated"`
		Content    string `json:"content"`
	}
	addAuditedTool(s, srv, "fs_read", "按行号范围读取授权目录内的文本文件内容",
		func(_ context.Context, _ requestMeta, cfg config.MCPConfig, in fsReadIn, aud *AuditEntry) (fsReadOut, error) {
			aud.Action = "read"
			aud.Target = strings.TrimSpace(in.Path)
			ap, err := OpenAuthorizedPath(cfg, in.Path, false, s.protectedRead, s.protectedWrite)
			if err != nil {
				return fsReadOut{}, fmt.Errorf("%w: %v", errToolDenied, err)
			}
			defer ap.Close()
			aud.Target = ap.TargetPath

			f, err := ap.Root.Open(ap.Rel)
			if err != nil {
				return fsReadOut{}, fmt.Errorf("打开文件失败: %w", err)
			}
			defer f.Close()

			info, err := f.Stat()
			if err != nil {
				return fsReadOut{}, err
			}
			if info.IsDir() {
				return fsReadOut{}, fmt.Errorf("目标路径是目录而非文件: %s", ap.TargetPath)
			}

			const maxInspectBytes = 2 * 1024 * 1024
			if info.Size() > maxInspectBytes {
				return fsReadOut{}, fmt.Errorf("文件过大 (%d 字节)，超出文本读取上限 (%d 字节)", info.Size(), maxInspectBytes)
			}
			raw, err := io.ReadAll(io.LimitReader(f, maxInspectBytes+1))
			if err != nil {
				return fsReadOut{}, err
			}
			if bytes.IndexByte(raw[:min(len(raw), 8192)], 0) >= 0 {
				return fsReadOut{}, fmt.Errorf("检测到二进制内容，拒绝按文本读取: %s", ap.TargetPath)
			}

			lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
			totalLines := len(lines)
			startLine := in.StartLine
			if startLine <= 0 {
				startLine = 1
			}
			if startLine > totalLines {
				return fsReadOut{Path: ap.TargetPath, StartLine: startLine, EndLine: startLine - 1, TotalLines: totalLines}, nil
			}
			endLine := in.EndLine
			if endLine <= 0 {
				endLine = startLine + 199
			}
			if endLine > totalLines {
				endLine = totalLines
			}
			if endLine < startLine {
				endLine = startLine
			}
			maxBytes := clampInt(in.MaxBytes, 65536, 512, 262144)

			var b strings.Builder
			actualEnd := startLine - 1
			truncated := false
			for i := startLine; i <= endLine; i++ {
				lineStr := lines[i-1]
				needSep := i > startLine
				sepLen := 0
				if needSep {
					sepLen = 1
				}
				if needSep && b.Len()+len(lineStr)+sepLen > maxBytes {
					truncated = true
					break
				}
				if needSep {
					b.WriteByte('\n')
				}
				if !needSep && len(lineStr) > maxBytes {
					b.WriteString(lineStr[:maxBytes])
					actualEnd = i
					truncated = true
					break
				}
				b.WriteString(lineStr)
				actualEnd = i
			}
			aud.Bytes = int64(b.Len())
			return fsReadOut{
				Path:       ap.TargetPath,
				StartLine:  startLine,
				EndLine:    actualEnd,
				TotalLines: totalLines,
				Truncated:  truncated || endLine < totalLines,
				Content:    b.String(),
			}, nil
		})

	type fsSearchIn struct {
		Path       string `json:"path" jsonschema:"要搜索的根目录或文件绝对路径"`
		Query      string `json:"query" jsonschema:"搜索关键字或正则表达式"`
		IsRegex    bool   `json:"is_regex,omitempty" jsonschema:"是否把 query 视为 Go 正则表达式"`
		MaxResults int    `json:"max_results,omitempty" jsonschema:"最大匹配条数，默认 50，最大 200"`
	}
	type searchMatch struct {
		Path string `json:"path"`
		Line int    `json:"line"`
		Text string `json:"text"`
	}
	type fsSearchOut struct {
		Truncated bool          `json:"truncated"`
		Matches   []searchMatch `json:"matches"`
	}
	addAuditedTool(s, srv, "fs_search", "在授权目录内搜索匹配关键字或正则的文本行",
		func(ctx context.Context, _ requestMeta, cfg config.MCPConfig, in fsSearchIn, aud *AuditEntry) (fsSearchOut, error) {
			aud.Action = "search"
			aud.Target = strings.TrimSpace(in.Path)
			if strings.TrimSpace(in.Query) == "" {
				return fsSearchOut{}, fmt.Errorf("query 不能为空")
			}
			ap, err := OpenAuthorizedPath(cfg, in.Path, false, s.protectedRead, s.protectedWrite)
			if err != nil {
				return fsSearchOut{}, fmt.Errorf("%w: %v", errToolDenied, err)
			}
			defer ap.Close()
			aud.Target = ap.TargetPath

			var re *regexp.Regexp
			if in.IsRegex {
				re, err = regexp.Compile(in.Query)
				if err != nil {
					return fsSearchOut{}, fmt.Errorf("无效正则表达式: %w", err)
				}
			}
			maxResults := clampInt(in.MaxResults, 50, 1, 200)
			searchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()

			var matches []searchMatch
			truncated := false
			rank := PermissionRank(cfg.PermissionLevel)
			rootFS := ap.Root.FS()
			err = fs.WalkDir(rootFS, ap.Rel, func(p string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					if p == ap.Rel {
						return walkErr
					}
					return nil
				}
				if searchCtx.Err() != nil {
					truncated = true
					return fs.SkipAll
				}
				if d.Type()&os.ModeSymlink != 0 {
					if d.IsDir() {
						return fs.SkipDir
					}
					return nil
				}
				full := ap.RootPath
				if p != "." {
					full = filepath.Join(ap.RootPath, filepath.FromSlash(p))
				}
				if rank < 3 && matchesProtected(full, s.protectedRead) {
					if d.IsDir() {
						return fs.SkipDir
					}
					return nil
				}
				if d.IsDir() {
					name := d.Name()
					if name == ".git" || name == "node_modules" {
						return fs.SkipDir
					}
					return nil
				}
				info, err := d.Info()
				if err != nil && p == ap.Rel {
					return err
				}
				if err != nil || info.Size() > 2*1024*1024 {
					return nil
				}
				raw, err := fs.ReadFile(rootFS, p)
				if err != nil && p == ap.Rel {
					return err
				}
				if err != nil || bytes.IndexByte(raw[:min(len(raw), 4096)], 0) >= 0 {
					return nil
				}
				for idx, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
					matched := false
					if re != nil {
						matched = re.MatchString(line)
					} else {
						matched = strings.Contains(line, in.Query)
					}
					if matched {
						matches = append(matches, searchMatch{Path: full, Line: idx + 1, Text: limitLinePreview(line, 512)})
						if len(matches) >= maxResults {
							truncated = true
							return fs.SkipAll
						}
					}
				}
				return nil
			})
			if err != nil {
				return fsSearchOut{}, err
			}
			aud.Bytes = int64(len(matches))
			return fsSearchOut{Truncated: truncated, Matches: matches}, nil
		})
}

func (s *Service) registerWriteTools(srv *mcp.Server) {
	type fsWriteIn struct {
		Path       string `json:"path" jsonschema:"目标文件或目录的绝对路径（必须在 rw 授权目录内）"`
		Mode       string `json:"mode,omitempty" jsonschema:"写入模式: overwrite(默认) / replace / append / mkdir"`
		Content    string `json:"content,omitempty" jsonschema:"overwrite 或 append 模式写入的内容"`
		OldText    string `json:"old_text,omitempty" jsonschema:"replace 模式要替换的原始文本"`
		NewText    string `json:"new_text,omitempty" jsonschema:"replace 模式替换后的文本"`
		ReplaceAll bool   `json:"replace_all,omitempty" jsonschema:"replace 模式是否替换全部匹配项"`
		CreateDirs bool   `json:"create_dirs,omitempty" jsonschema:"若父目录不存在是否自动创建"`
	}
	type fsWriteOut struct {
		Path         string `json:"path"`
		Mode         string `json:"mode"`
		BytesWritten int    `json:"bytes_written"`
		Replacements int    `json:"replacements,omitempty"`
	}
	addAuditedTool(s, srv, "fs_write", "在 rw 授权目录内创建目录、覆写/追加或精准局部替换文本文件",
		func(_ context.Context, _ requestMeta, cfg config.MCPConfig, in fsWriteIn, aud *AuditEntry) (fsWriteOut, error) {
			mode := strings.ToLower(strings.TrimSpace(in.Mode))
			if mode == "" {
				mode = "overwrite"
			}
			aud.Action = mode
			aud.Target = strings.TrimSpace(in.Path)

			switch mode {
			case "overwrite", "append", "replace", "mkdir":
			default:
				return fsWriteOut{}, fmt.Errorf("不支持的写入模式 %q，仅支持 overwrite/replace/append/mkdir", in.Mode)
			}
			if mode == "replace" && in.OldText == "" {
				return fsWriteOut{}, fmt.Errorf("replace 模式要求 old_text 不能为空")
			}
			protectedWrite := s.protectedWrite
			if PermissionRank(cfg.PermissionLevel) < 3 {
				protectedWrite = append(taskProgramDirs(s.cfgMgr.Get().Tasks), s.protectedWrite...)
			}
			ap, err := OpenAuthorizedPath(cfg, in.Path, true, s.protectedRead, protectedWrite)
			if err != nil {
				return fsWriteOut{}, fmt.Errorf("%w: %v", errToolDenied, err)
			}
			defer ap.Close()
			aud.Target = ap.TargetPath

			if mode == "mkdir" {
				if err := ap.Root.MkdirAll(ap.Rel, 0755); err != nil {
					return fsWriteOut{}, err
				}
				return fsWriteOut{Path: ap.TargetPath, Mode: mode}, nil
			}
			if ap.Rel == "." {
				return fsWriteOut{}, fmt.Errorf("%w: 禁止把授权根目录本身作为文件写入", errToolDenied)
			}
			if in.CreateDirs {
				if parentRel := path.Dir(ap.Rel); parentRel != "." {
					if err := ap.Root.MkdirAll(parentRel, 0755); err != nil {
						return fsWriteOut{}, err
					}
				}
			}

			switch mode {
			case "overwrite":
				if err := ap.Root.WriteFile(ap.Rel, []byte(in.Content), 0644); err != nil {
					return fsWriteOut{}, err
				}
				aud.Bytes = int64(len(in.Content))
				return fsWriteOut{Path: ap.TargetPath, Mode: mode, BytesWritten: len(in.Content)}, nil
			case "append":
				f, err := ap.Root.OpenFile(ap.Rel, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
				if err != nil {
					return fsWriteOut{}, err
				}
				n, wErr := f.WriteString(in.Content)
				cErr := f.Close()
				if wErr != nil {
					return fsWriteOut{}, wErr
				}
				if cErr != nil {
					return fsWriteOut{}, cErr
				}
				aud.Bytes = int64(n)
				return fsWriteOut{Path: ap.TargetPath, Mode: mode, BytesWritten: n}, nil
			default: // replace，写入模式已校验
				raw, err := ap.Root.ReadFile(ap.Rel)
				if err != nil {
					return fsWriteOut{}, err
				}
				src := string(raw)
				count := strings.Count(src, in.OldText)
				if count == 0 {
					return fsWriteOut{}, fmt.Errorf("未找到匹配的 old_text")
				}
				if count > 1 && !in.ReplaceAll {
					return fsWriteOut{}, fmt.Errorf("old_text 匹配了 %d 处；请提供更精确上下文或设置 replace_all=true", count)
				}
				replacements := 1
				var updated string
				if in.ReplaceAll {
					replacements = count
					updated = strings.ReplaceAll(src, in.OldText, in.NewText)
				} else {
					updated = strings.Replace(src, in.OldText, in.NewText, 1)
				}
				if err := ap.Root.WriteFile(ap.Rel, []byte(updated), 0644); err != nil {
					return fsWriteOut{}, err
				}
				aud.Bytes = int64(len(updated))
				return fsWriteOut{Path: ap.TargetPath, Mode: mode, BytesWritten: len(updated), Replacements: replacements}, nil
			}
		})
}

func (s *Service) registerExecutionTools(srv *mcp.Server) {
	type runTaskIn struct {
		TaskID string `json:"task_id" jsonschema:"要触发运行的本地定时任务 ID（L2 仅限在控制台明确授权的任务，且按宿主权限运行）"`
	}
	type runTaskOut struct {
		TaskID  string `json:"task_id"`
		Message string `json:"message"`
	}
	addAuditedTool(s, srv, "scheduler_run_task", "异步触发指定本地定时任务（L2 仅限明确授权的已有任务且按宿主权限运行）",
		func(_ context.Context, _ requestMeta, cfg config.MCPConfig, in runTaskIn, aud *AuditEntry) (runTaskOut, error) {
			aud.Action = "run"
			aud.TaskID = strings.TrimSpace(in.TaskID)
			aud.Target = aud.TaskID
			if aud.TaskID == "" {
				return runTaskOut{}, fmt.Errorf("task_id 不能为空")
			}
			if !IsTaskAuthorized(cfg, aud.TaskID) {
				return runTaskOut{}, fmt.Errorf("%w: L2 仅允许触发控制台明确授权的任务 (%s 未授权)", errToolDenied, aud.TaskID)
			}
			if err := s.engine.RunSingleTask(aud.TaskID); err != nil {
				return runTaskOut{}, err
			}
			return runTaskOut{
				TaskID:  aud.TaskID,
				Message: fmt.Sprintf("任务 [%s] 已触发运行，请通过 scheduler_status 或 scheduler_get_logs 查看进度", aud.TaskID),
			}, nil
		})

	type emptyIn struct{}
	type stopOut struct {
		Message string `json:"message"`
	}
	addAuditedTool(s, srv, "scheduler_stop", "中止当前调度队列或单独触发的已有任务",
		func(_ context.Context, _ requestMeta, _ config.MCPConfig, _ emptyIn, aud *AuditEntry) (stopOut, error) {
			aud.Action = "stop"
			if err := s.engine.StopQueue(); err != nil {
				return stopOut{}, err
			}
			return stopOut{Message: "已发送急停指令"}, nil
		})

	type updateTaskIn struct {
		TaskID              string    `json:"task_id" jsonschema:"要修改的已有任务 ID"`
		Name                *string   `json:"name,omitempty"`
		Enabled             *bool     `json:"enabled,omitempty"`
		Executable          *string   `json:"executable,omitempty" jsonschema:"仅 L3 允许修改任务可执行程序路径"`
		Args                *[]string `json:"args,omitempty" jsonschema:"仅 L3 允许修改任务启动参数"`
		WorkingDir          *string   `json:"working_dir,omitempty" jsonschema:"仅 L3 允许修改任务工作目录"`
		TimeoutSeconds      *int      `json:"timeout_seconds,omitempty"`
		NoLogTimeoutSeconds *int      `json:"no_log_timeout_seconds,omitempty"`
		CooldownSeconds     *int      `json:"cooldown_seconds,omitempty"`
		RefreshTime         *string   `json:"refresh_time,omitempty"`
		MAAConfigID         *string   `json:"maa_config_id,omitempty"`
		MAAConfigName       *string   `json:"maa_config_name,omitempty"`
	}
	type updateTaskOut struct {
		TaskID  string `json:"task_id"`
		Message string `json:"message"`
	}
	addAuditedTool(s, srv, "scheduler_update_task", "增量修改已有任务配置（L2 仅限授权任务的开关/超时/冷却/刷新/MAA预设；程序/参数/工作目录仅 L3 可改）",
		func(_ context.Context, _ requestMeta, cfg config.MCPConfig, in updateTaskIn, aud *AuditEntry) (updateTaskOut, error) {
			aud.Action = "update"
			aud.TaskID = strings.TrimSpace(in.TaskID)
			aud.Target = aud.TaskID
			if aud.TaskID == "" {
				return updateTaskOut{}, fmt.Errorf("task_id 不能为空")
			}
			if !IsTaskAuthorized(cfg, aud.TaskID) {
				return updateTaskOut{}, fmt.Errorf("%w: L2 仅允许调整控制台明确授权的任务 (%s 未授权)", errToolDenied, aud.TaskID)
			}

			isL3 := PermissionRank(cfg.PermissionLevel) >= 3
			if !isL3 && (in.Executable != nil || in.Args != nil || in.WorkingDir != nil) {
				return updateTaskOut{}, fmt.Errorf("%w: 修改任务可执行文件、启动参数或工作目录需要 L3 权限", errToolDenied)
			}

			err := s.cfgMgr.UpdateTaskFields(aud.TaskID, func(task *config.TaskConfig) error {
				if isL3 {
					if in.Executable != nil {
						task.Executable = strings.TrimSpace(*in.Executable)
					}
					if in.Args != nil {
						task.Args = append([]string{}, (*in.Args)...)
					}
					if in.WorkingDir != nil {
						task.WorkingDir = strings.TrimSpace(*in.WorkingDir)
					}
				}
				if in.Name != nil {
					task.Name = strings.TrimSpace(*in.Name)
				}
				if in.Enabled != nil {
					task.Enabled = *in.Enabled
				}
				if in.TimeoutSeconds != nil {
					task.TimeoutSeconds = *in.TimeoutSeconds
				}
				if in.NoLogTimeoutSeconds != nil {
					task.NoLogTimeoutSeconds = *in.NoLogTimeoutSeconds
				}
				if in.CooldownSeconds != nil {
					task.CooldownSeconds = *in.CooldownSeconds
				}
				if in.RefreshTime != nil {
					task.RefreshTime = strings.TrimSpace(*in.RefreshTime)
				}
				if in.MAAConfigID != nil {
					task.MAAConfigID = strings.TrimSpace(*in.MAAConfigID)
				}
				if in.MAAConfigName != nil {
					task.MAAConfigName = strings.TrimSpace(*in.MAAConfigName)
				}
				return nil
			})
			if err != nil {
				return updateTaskOut{}, err
			}
			return updateTaskOut{TaskID: aud.TaskID, Message: "任务配置已更新"}, nil
		})
}

func (s *Service) registerExecRun(srv *mcp.Server) {
	type execCancelIn struct {
		TaskID string `json:"task_id" jsonschema:"exec_run 返回的临时命令 ID"`
	}
	type execCancelOut struct {
		TaskID string `json:"task_id"`
		Status string `json:"status"`
	}
	addAuditedTool(s, srv, "exec_cancel", "按 task_id 取消指定的临时命令",
		func(_ context.Context, _ requestMeta, _ config.MCPConfig, in execCancelIn, aud *AuditEntry) (execCancelOut, error) {
			aud.Action = "cancel"
			aud.TaskID = strings.TrimSpace(in.TaskID)
			if !s.engine.CancelTransient(aud.TaskID) {
				return execCancelOut{}, fmt.Errorf("没有正在运行的临时命令 %q", aud.TaskID)
			}
			return execCancelOut{TaskID: aud.TaskID, Status: "cancelling"}, nil
		})

	type execRunIn struct {
		Command        string   `json:"command" jsonschema:"要执行的命令或可执行程序路径"`
		Args           []string `json:"args,omitempty" jsonschema:"命令行参数数组"`
		WorkingDir     string   `json:"working_dir" jsonschema:"执行工作目录（必须位于 MCP 授权目录内；授权目录仅限制 working_dir，不限制命令内部访问路径）"`
		TimeoutSeconds int      `json:"timeout_seconds,omitempty" jsonschema:"进程最大超时秒数，默认 120，最大 1800"`
		WaitSeconds    int      `json:"wait_seconds,omitempty" jsonschema:"本次调用同步等待秒数（超时不杀进程转为后台并返回 task_id），默认 25，最大 55"`
		Async          bool     `json:"async,omitempty" jsonschema:"是否立即异步返回 task_id（不创建输出镜像，通过 scheduler_get_logs 读取输出）"`
		OutputEncoding string   `json:"output_encoding,omitempty" jsonschema:"stdout 和 stderr 编码，默认 utf-8。Windows 命令以系统 OEM 代码页输出时可指定 windows-oem"`
	}
	type execRunOut struct {
		Status   string `json:"status"` // completed / running / failed
		TaskID   string `json:"task_id"`
		Success  bool   `json:"success"`
		ExitCode *int   `json:"exit_code,omitempty"`
		Output   string `json:"output,omitempty"`
		Error    string `json:"error,omitempty"`
	}
	addAuditedTool(s, srv, "exec_run", "以宿主权限执行可并行的临时命令（仅 L3；授权目录仅限制 working_dir）",
		func(ctx context.Context, _ requestMeta, cfg config.MCPConfig, in execRunIn, aud *AuditEntry) (execRunOut, error) {
			if err := ctx.Err(); err != nil {
				return execRunOut{}, err
			}
			cmdStr := strings.TrimSpace(in.Command)
			if cmdStr == "" {
				return execRunOut{}, fmt.Errorf("command 不能为空")
			}
			switch in.OutputEncoding {
			case "", config.OutputEncodingUTF8:
			case config.OutputEncodingOEM:
				if runtime.GOOS != "windows" {
					return execRunOut{}, fmt.Errorf("windows-oem 仅支持 Windows")
				}
			default:
				return execRunOut{}, fmt.Errorf("output_encoding 仅支持 utf-8 或 windows-oem")
			}
			aud.Action = "exec"
			aud.Target = strings.TrimSpace(in.WorkingDir)

			ap, err := OpenAuthorizedPath(cfg, in.WorkingDir, false, s.protectedRead, s.protectedWrite)
			if err != nil {
				return execRunOut{}, fmt.Errorf("%w: %v", errToolDenied, err)
			}
			matchedRoot, cleanedDir := ap.RootPath, ap.TargetPath
			info, statErr := ap.Root.Stat(ap.Rel)
			_ = ap.Close()
			if statErr != nil || !info.IsDir() {
				return execRunOut{}, fmt.Errorf("工作目录不存在或不是目录: %s", cleanedDir)
			}
			aud.Target = filepath.Base(cmdStr) + " @ " + cleanedDir

			var pinnedCloser io.Closer
			if runtime.GOOS == "windows" {
				pinnedCloser, err = winsec.OpenPinnedDirectory(matchedRoot, cleanedDir)
				if err != nil {
					return execRunOut{}, fmt.Errorf("%w: 锁定工作目录失败: %v", errToolDenied, err)
				}
			}

			jobID := "mcp_" + rand.Text()
			aud.TaskID = jobID

			timeoutSec := clampInt(in.TimeoutSeconds, 120, 1, 1800)
			waitSec := clampInt(in.WaitSeconds, 25, 1, 55)

			var buf *lockedMirrorBuffer
			var stopMirror func() error
			finishMirror := func() {
				if stopMirror != nil {
					_ = stopMirror()
					stopMirror = nil
				}
			}
			if !in.Async {
				buf = newLockedMirrorBuffer(256 * 1024)
				stopMirror = s.broadcaster.StartTaskMirror(jobID, buf, 256*1024, time.Second)
				defer finishMirror()
			}

			resCh := make(chan *executor.TaskResult, 1)
			task := &config.TaskConfig{
				ID:             jobID,
				Name:           "MCP: " + filepath.Base(cmdStr),
				Executable:     cmdStr,
				Args:           append([]string{}, in.Args...),
				WorkingDir:     cleanedDir,
				TimeoutSeconds: timeoutSec,
				OutputEncoding: in.OutputEncoding,
			}

			if err := s.engine.RunTransient(task, func(res *executor.TaskResult) {
				if pinnedCloser != nil {
					_ = pinnedCloser.Close()
				}
				s.recordCompletedTransient(res)
				resCh <- res
			}); err != nil {
				if pinnedCloser != nil {
					_ = pinnedCloser.Close()
				}
				return execRunOut{}, err
			}

			if in.Async {
				return execRunOut{
					Status:  "running",
					TaskID:  jobID,
					Success: true,
					Output:  "命令已在后台启动，可通过 scheduler_status 或 scheduler_get_logs(task_id=...) 跟踪进度",
				}, nil
			}

			waitTimer := time.NewTimer(time.Duration(waitSec) * time.Second)
			defer waitTimer.Stop()

			select {
			case res := <-resCh:
				finishMirror()
				outText := buf.String()
				aud.Bytes = int64(len(outText))
				code := -1
				var success bool
				var errMsg string
				if res != nil {
					code = res.ExitCode
					success = res.Success
					errMsg = res.ErrorMsg
				}
				aud.ExitCode = &code
				status := "completed"
				if !success {
					status = "failed"
				}
				out := execRunOut{
					Status:   status,
					TaskID:   jobID,
					Success:  success,
					ExitCode: &code,
					Output:   outText,
					Error:    errMsg,
				}
				if !success {
					return out, structuredToolError{msg: fmt.Sprintf("命令执行失败 (exit=%d): %s", code, errMsg)}
				}
				return out, nil

			case <-waitTimer.C:
				partial := collectTaskLogSnapshot(s.broadcaster.GetTaskHistory(jobID))
				aud.Bytes = int64(len(partial))
				return execRunOut{
					Status:  "running",
					TaskID:  jobID,
					Success: true,
					Output:  partial,
				}, nil

			case <-ctx.Done():
				s.engine.CancelTransient(jobID)
				select {
				case <-resCh:
				case <-time.After(time.Second):
				}
				return execRunOut{}, ctx.Err()
			}
		})
}

func clampInt(val, defVal, minVal, maxVal int) int {
	if val <= 0 {
		return defVal
	}
	if val < minVal {
		return minVal
	}
	if val > maxVal {
		return maxVal
	}
	return val
}

func limitLinePreview(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + "..."
}

func collectTaskLogSnapshot(entries []executor.LogEntry) string {
	if len(entries) == 0 {
		return ""
	}
	var b strings.Builder
	for _, e := range entries {
		b.WriteString(fmt.Sprintf("%s\t[%s]\t%s\n", e.Timestamp, e.Stream, e.Message))
	}
	return limitLinePreview(b.String(), 16*1024)
}

type lockedMirrorBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func newLockedMirrorBuffer(max int) *lockedMirrorBuffer {
	return &lockedMirrorBuffer{max: max}
}

func (b *lockedMirrorBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.max > 0 && b.buf.Len() < b.max {
		remain := b.max - b.buf.Len()
		if len(p) > remain {
			b.buf.Write(p[:remain])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *lockedMirrorBuffer) Close() error { return nil }

func (b *lockedMirrorBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
