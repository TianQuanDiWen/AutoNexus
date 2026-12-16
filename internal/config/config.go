package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"autonexus/internal/maa"
)

// TaskConfig 自动化单项任务配置
type TaskConfig struct {
	ID                  string            `json:"id"`                           // 任务唯一标识符
	Name                string            `json:"name"`                         // 任务友好名称
	Enabled             bool              `json:"enabled"`                      // 是否参与队列轮转调度
	Executable          string            `json:"executable"`                   // 执行程序路径 (如 madoaxvv-agent.exe)
	Args                []string          `json:"args"`                         // 启动命令行参数
	WorkingDir          string            `json:"working_dir"`                  // 工作目录 (留空则使用可执行文件所在目录)
	GameProcessNames    []string          `json:"game_process_names,omitempty"` // 兼容旧配置，进程清理由任务所属作业负责
	TimeoutSeconds      int               `json:"timeout_seconds"`              // 最大运行时长限制 (秒，0 为不限)
	NoLogTimeoutSeconds int               `json:"no_log_timeout_seconds"`       // 静默无日志卡死检测阈值 (秒，0 为禁用)
	CooldownSeconds     int               `json:"cooldown_seconds"`             // 任务结束后的冷却释放时间 (秒，默认 5~10s)
	RefreshTime         string            `json:"refresh_time,omitempty"`       // 每日日常刷新时间 (如 "04:00"，留空不限制)
	LastStartTime       string            `json:"last_start_time,omitempty"`    // 最近一次启动时间 (如 2006-01-02 15:04:05)
	LastDuration        string            `json:"last_duration,omitempty"`      // 最近一次运行时长 (如 12s, 641ms)
	LastSuccess         *bool             `json:"last_success,omitempty"`       // 最近一次运行是否成功 (true=成功, false=失败)
	LastError           string            `json:"last_error,omitempty"`         // 若失败记录具体错误原因
	IsCompletedToday    bool              `json:"is_completed_today,omitempty"` // 动态状态：在当前日常周期内是否已成功执行
	IsMAA               bool              `json:"is_maa,omitempty"`             // 动态状态：是否检测到关联 MAA/MXU 自动化项目
	MAAConfigID         string            `json:"maa_config_id,omitempty"`      // 用户选中的 MAA 执行配置预设 ID
	MAAConfigName       string            `json:"maa_config_name,omitempty"`    // 用户选中的 MAA 执行配置预设名称
	MaaEntryAliases     map[string]string `json:"maa_entry_aliases,omitempty"`  // MXU 任务条目显示名映射 (entry_id -> 显示名)；只存 AutoNexus 自身配置，绝不写第三方文件

	// 运行时注入字段（仅用于受控临时任务，绝不落盘）
	MinimalEnv     bool              `json:"-"`
	ExtraEnv       map[string]string `json:"-"`
	SkipFileLog    bool              `json:"-"`
	HideConsole    bool              `json:"-"`
	OutputEncoding string            `json:"-"`
}

const (
	OutputEncodingUTF8 = "utf-8"
	OutputEncodingOEM  = "windows-oem"
)

// MCPDirPolicy MCP 目录读写授权条目。
type MCPDirPolicy struct {
	Path string `json:"path"`
	Mode string `json:"mode"` // "ro" / "rw"
}

// MCPConfig 标准化 MCP Server 接入、权限分级与授权范围配置。
type MCPConfig struct {
	Enabled         bool           `json:"enabled"`
	DeviceName      string         `json:"device_name"`
	PermissionLevel string         `json:"permission_level"` // "L0" / "L1" / "L2" / "L3"
	TokenHash       string         `json:"token_hash,omitempty"`
	PublicURL       string         `json:"public_url,omitempty"`
	OAuthKey        string         `json:"oauth_signing_key,omitempty"`
	OAuthSessions   []OAuthSession `json:"oauth_sessions,omitempty"`
	Directories     []MCPDirPolicy `json:"directories"`
	AllowedTaskIDs  []string       `json:"allowed_task_ids"` // L2 允许触发/调参的已有任务 ID 列表
}

// Config 全局服务配置
type Config struct {
	Host            string        `json:"host"`             // 监听地址，默认 0.0.0.0 供局域网访问
	Port            int           `json:"port"`             // 监听端口，默认 18080
	LANEnabled      bool          `json:"lan_enabled"`      // 局域网访问开关；关闭后仅本机 (127.0.0.1) 可打开控制台
	AuthToken       string        `json:"auth_token"`       // 局域网访问密码；本机回环始终免密
	Theme           string        `json:"theme"`            // 界面主题: auto(跟随系统深浅色)/dark/light
	ScheduleEnabled bool          `json:"schedule_enabled"` // 是否开启每日自动定时调度
	ScheduleTime    string        `json:"schedule_time"`    // 每日自动调度启动时间 (如 "04:05")
	MCP             MCPConfig     `json:"mcp"`              // 标准 MCP AI 接入与权限配置
	Tasks           []*TaskConfig `json:"tasks"`            // 任务列表（按调度顺序排列）

	TodaySchedule string `json:"today_schedule,omitempty"` // 今日一次性调度，本机日期及分钟
}

// DefaultConfig 生成开箱即用的默认配置模版（黑盒任务由用户通过 Web 控制台灵活添加）
func DefaultConfig() *Config {
	return &Config{
		Host:            "0.0.0.0",
		Port:            18080,
		LANEnabled:      false, // 默认仅本机可访问控制台，局域网访问需在设置中显式开启
		AuthToken:       "",
		Theme:           "auto",
		ScheduleEnabled: false,
		ScheduleTime:    "04:05",
		MCP: MCPConfig{
			Enabled:         false,
			PermissionLevel: "L0",
			Directories:     []MCPDirPolicy{},
			AllowedTaskIDs:  []string{},
		},
		Tasks: []*TaskConfig{},
	}
}

// ReadStartupPort 只读启动端口，不创建或迁移配置。
func ReadStartupPort(path string) (int, error) {
	cfg := struct{ Port int }{Port: DefaultConfig().Port}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return 0, err
		}
	} else if !os.IsNotExist(err) {
		return 0, err
	}
	if cfg.Port == 0 {
		cfg.Port = DefaultConfig().Port
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return 0, fmt.Errorf("无效的启动端口: %d", cfg.Port)
	}
	return cfg.Port, nil
}

// Manager 配置管理器，支持线程安全读写与保存
type Manager struct {
	mu       sync.RWMutex
	filePath string
	cfg      *Config
}

// NewManager 初始化或读取配置文件
func NewManager(filePath string) (*Manager, error) {
	if filePath == "" {
		filePath = "config.json"
	}

	mgr := &Manager{filePath: filePath}
	if err := mgr.loadOrCreate(); err != nil {
		return nil, err
	}
	return mgr, nil
}

func (m *Manager) loadOrCreate() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	data, err := os.ReadFile(m.filePath)
	if os.IsNotExist(err) {
		m.cfg = DefaultConfig()
		return m.saveLocked()
	} else if err != nil {
		return fmt.Errorf("read config file error: %w", err)
	}

	var cfg Config
	// 布尔开关字段在 JSON 缺失时保持零值，即默认仅本机访问；显式写入的 true/false 正常生效
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("parse config json error: %w", err)
	}

	if cfg.Port == 0 {
		cfg.Port = 18080
	}
	if cfg.Host == "" {
		cfg.Host = "0.0.0.0"
	}
	if cfg.ScheduleTime == "" {
		cfg.ScheduleTime = "04:05"
	}
	if cfg.Theme == "" {
		cfg.Theme = "auto"
	}
	if cfg.MCP.PermissionLevel == "" {
		cfg.MCP.PermissionLevel = "L0"
	}
	if cfg.MCP.PublicURL, err = NormalizeMCPPublicURL(cfg.MCP.PublicURL); err != nil {
		return err
	}
	if cfg.MCP.Directories == nil {
		cfg.MCP.Directories = []MCPDirPolicy{}
	}
	if cfg.MCP.AllowedTaskIDs == nil {
		cfg.MCP.AllowedTaskIDs = []string{}
	}
	for _, t := range cfg.Tasks {
		if t.RefreshTime == "" {
			t.RefreshTime = "04:00"
		}
	}

	migrated := false
	if cfg.AuthToken != "" && !IsHashedAuthToken(cfg.AuthToken) {
		hashed, err := HashAuthToken(cfg.AuthToken)
		if err != nil {
			return fmt.Errorf("hash legacy auth token error: %w", err)
		}
		cfg.AuthToken = hashed
		migrated = true
	}

	m.cfg = &cfg
	if migrated {
		return m.saveLocked()
	}
	return nil
}

// Get 获取当前配置的浅拷贝
func (m *Manager) Get() Config {
	m.mu.RLock()
	defer m.mu.RUnlock()

	// 复制切片指针引用
	tasksCopy := make([]*TaskConfig, len(m.cfg.Tasks))
	for i, t := range m.cfg.Tasks {
		item := *t
		// 映射为引用类型，显式深拷贝，避免调用方修改返回副本时波及 Manager 内部状态
		if t.MaaEntryAliases != nil {
			aliases := make(map[string]string, len(t.MaaEntryAliases))
			for k, v := range t.MaaEntryAliases {
				aliases[k] = v
			}
			item.MaaEntryAliases = aliases
		}
		tasksCopy[i] = &item
	}

	return Config{
		Host:            m.cfg.Host,
		Port:            m.cfg.Port,
		LANEnabled:      m.cfg.LANEnabled,
		AuthToken:       m.cfg.AuthToken,
		Theme:           m.cfg.Theme,
		ScheduleEnabled: m.cfg.ScheduleEnabled,
		ScheduleTime:    m.cfg.ScheduleTime,
		TodaySchedule:   m.cfg.TodaySchedule,
		MCP:             cloneMCPConfig(m.cfg.MCP),
		Tasks:           tasksCopy,
	}
}

// FilePath 返回当前配置管理器关联的配置文件路径。
func (m *Manager) FilePath() string {
	return m.filePath
}

// GetMCP 获取独立的 MCP 配置快照。
func (m *Manager) GetMCP() MCPConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return cloneMCPConfig(m.cfg.MCP)
}

func cloneMCPConfig(src MCPConfig) MCPConfig {
	out := src
	out.Directories = append([]MCPDirPolicy{}, src.Directories...)
	out.AllowedTaskIDs = append([]string{}, src.AllowedTaskIDs...)
	out.OAuthSessions = slices.Clone(src.OAuthSessions)
	return out
}

// MCPUpdateInput 控制台更新 MCP 配置时的入参（不含 TokenHash）。
type MCPUpdateInput struct {
	PublicURL       *string        `json:"public_url,omitempty"`
	Enabled         bool           `json:"enabled"`
	DeviceName      string         `json:"device_name"`
	PermissionLevel string         `json:"permission_level"`
	Directories     []MCPDirPolicy `json:"directories"`
	AllowedTaskIDs  []string       `json:"allowed_task_ids"` // 省略时保留任务详情中的授权
}

// ValidMCPPermissionLevel 判断 MCP 权限等级是否合法。
func ValidMCPPermissionLevel(level string) bool {
	switch level {
	case "L0", "L1", "L2", "L3":
		return true
	default:
		return false
	}
}

func normalizeMCPConfigInput(in MCPUpdateInput) (MCPConfig, error) {
	level := strings.ToUpper(strings.TrimSpace(in.PermissionLevel))
	if level == "" {
		level = "L0"
	}
	if !ValidMCPPermissionLevel(level) {
		return MCPConfig{}, fmt.Errorf("无效的 MCP 权限等级 %q，仅支持 L0/L1/L2/L3", in.PermissionLevel)
	}

	dirs := make([]MCPDirPolicy, 0, len(in.Directories))
	dirIndex := make(map[string]int)
	for _, d := range in.Directories {
		p := filepath.Clean(strings.TrimSpace(d.Path))
		if p == "" || p == "." {
			continue
		}
		if !filepath.IsAbs(p) {
			return MCPConfig{}, fmt.Errorf("授权目录必须为绝对路径: %q", d.Path)
		}
		mode := strings.ToLower(strings.TrimSpace(d.Mode))
		if mode == "" {
			mode = "ro"
		}
		if mode != "ro" && mode != "rw" {
			return MCPConfig{}, fmt.Errorf("授权目录 %q 权限仅支持 ro 或 rw", p)
		}
		key := p
		if runtime.GOOS == "windows" {
			key = strings.ToLower(p)
		}
		if idx, exists := dirIndex[key]; exists {
			dirs[idx] = MCPDirPolicy{Path: p, Mode: mode}
		} else {
			dirIndex[key] = len(dirs)
			dirs = append(dirs, MCPDirPolicy{Path: p, Mode: mode})
		}
	}

	for _, rw := range dirs {
		if rw.Mode != "rw" {
			continue
		}
		for _, other := range dirs {
			if other.Mode == "ro" && isWithinDirPath(rw.Path, other.Path) {
				return MCPConfig{}, fmt.Errorf("可写目录 %q 不能包含只读目录 %q，请将 rw 配置为独立目录", rw.Path, other.Path)
			}
		}
	}

	taskIDs := make([]string, 0, len(in.AllowedTaskIDs))
	seenTask := make(map[string]bool)
	for _, rawID := range in.AllowedTaskIDs {
		id := strings.TrimSpace(rawID)
		if id == "" || seenTask[id] {
			continue
		}
		seenTask[id] = true
		taskIDs = append(taskIDs, id)
	}

	return MCPConfig{
		Enabled:         in.Enabled,
		DeviceName:      strings.TrimSpace(in.DeviceName),
		PermissionLevel: level,
		Directories:     dirs,
		AllowedTaskIDs:  taskIDs,
	}, nil
}

func isWithinDirPath(root, target string) bool {
	r := filepath.Clean(root)
	t := filepath.Clean(target)
	if runtime.GOOS == "windows" {
		r = strings.ToLower(r)
		t = strings.ToLower(t)
	}
	rel, err := filepath.Rel(r, t)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// UpdateMCP 更新 MCP 接入与权限配置；若开启且尚未设置授权密码，将自动生成并一次性返回明文密码。
func (m *Manager) UpdateMCP(in MCPUpdateInput) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	previous := cloneMCPConfig(m.cfg.MCP)

	if in.AllowedTaskIDs == nil {
		in.AllowedTaskIDs = previous.AllowedTaskIDs
	}
	next, err := normalizeMCPConfigInput(in)
	if err != nil {
		return "", err
	}

	var generated string
	next.TokenHash = previous.TokenHash
	next.PublicURL = previous.PublicURL
	next.OAuthKey, next.OAuthSessions = previous.OAuthKey, previous.OAuthSessions
	if in.PublicURL != nil {
		next.PublicURL, err = NormalizeMCPPublicURL(*in.PublicURL)
		if err != nil {
			return "", err
		}
		if next.PublicURL != previous.PublicURL {
			next.OAuthKey, next.OAuthSessions = newOAuthKey(), nil
		}
	}
	if next.Enabled && next.TokenHash == "" {
		plain, hash, genErr := GenerateMCPPassword()
		if genErr != nil {
			return "", genErr
		}
		next.TokenHash = hash
		next.OAuthKey, next.OAuthSessions = newOAuthKey(), nil
		generated = plain
	}

	m.cfg.MCP = next
	if err := m.saveLocked(); err != nil {
		m.cfg.MCP = previous
		return "", err
	}
	return generated, nil
}

// RotateMCPPassword 生成并落盘新的 MCP 授权密码，撤销旧授权。
func (m *Manager) RotateMCPPassword() (string, error) {
	plain, hash, err := GenerateMCPPassword()
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	previous := cloneMCPConfig(m.cfg.MCP)
	m.cfg.MCP.TokenHash = hash
	m.cfg.MCP.OAuthKey, m.cfg.MCP.OAuthSessions = newOAuthKey(), nil
	if err := m.saveLocked(); err != nil {
		m.cfg.MCP = previous
		return "", err
	}
	return plain, nil
}

// RevokeMCPPassword 撤销 MCP 授权密码及现有授权，并关闭 MCP 入口。
func (m *Manager) RevokeMCPPassword() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	previous := cloneMCPConfig(m.cfg.MCP)
	m.cfg.MCP.TokenHash = ""
	m.cfg.MCP.OAuthKey, m.cfg.MCP.OAuthSessions = newOAuthKey(), nil
	m.cfg.MCP.Enabled = false
	if err := m.saveLocked(); err != nil {
		m.cfg.MCP = previous
		return err
	}
	return nil
}

// UpdateTasks 更新任务列表并落盘持久化
func (m *Manager) UpdateTasks(tasks []*TaskConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.cfg.Tasks = tasks
	return m.saveLocked()
}

// UpdateSchedule 更新每日自动定时调度配置并落盘
func (m *Manager) UpdateSchedule(enabled bool, scheduleTime string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	previous := *m.cfg
	m.cfg.ScheduleEnabled = enabled
	if scheduleTime != "" {
		m.cfg.ScheduleTime = scheduleTime
	}
	if !enabled {
		m.cfg.TodaySchedule = ""
	}
	if err := m.saveLocked(); err != nil {
		*m.cfg = previous
		return err
	}
	return nil
}

const TodayScheduleLayout = "2006-01-02 15:04"

// TodayScheduleAt 仅返回本机当日有效的一次性计划，含到点后等待引擎空闲的计划。
func (c Config) TodayScheduleAt(now time.Time) time.Time {
	at, err := time.ParseInLocation(TodayScheduleLayout, c.TodaySchedule, now.Location())
	if !c.ScheduleEnabled || err != nil || at.Format("2006-01-02") != now.Format("2006-01-02") {
		return time.Time{}
	}
	return at
}

// UpdateTodaySchedule 设置或取消一次性计划，不修改每日固定时间。
func (m *Manager) UpdateTodaySchedule(value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if value != "" {
		now := time.Now()
		at, err := time.ParseInLocation(TodayScheduleLayout, value, now.Location())
		if err != nil || at.Format(TodayScheduleLayout) != value || !at.After(now) || at.Format("2006-01-02") != now.Format("2006-01-02") {
			return fmt.Errorf("请选择今日尚未到达的执行时间")
		}
		if !m.cfg.ScheduleEnabled {
			return fmt.Errorf("请先开启每日自动调度")
		}
		if !m.cfg.TodayScheduleAt(now).IsZero() && m.cfg.TodaySchedule != value {
			return fmt.Errorf("今日已有调度安排，请先取消")
		}
	}
	return m.saveTodayScheduleLocked(value)
}

// ClearTodaySchedule 仅清理指定计划，避免覆盖期间新保存的安排。
func (m *Manager) ClearTodaySchedule(expected string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cfg.TodaySchedule != expected {
		return nil
	}
	return m.saveTodayScheduleLocked("")
}

// ClaimScheduledRun 核对触发计划，并在引擎接管队列前持久化消费已到点的一次性安排。
func (m *Manager) ClaimScheduledRun(daily, today string, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	at := m.cfg.TodayScheduleAt(now)
	due := !at.IsZero() && !at.After(now)
	if !m.cfg.ScheduleEnabled || !(daily != "" && m.cfg.ScheduleTime == daily || today != "" && m.cfg.TodaySchedule == today && due) {
		return false, nil
	}
	if due {
		if err := m.saveTodayScheduleLocked(""); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (m *Manager) saveTodayScheduleLocked(value string) error {
	previous := m.cfg.TodaySchedule
	if previous == value {
		return nil
	}
	m.cfg.TodaySchedule = value
	if err := m.saveLocked(); err != nil {
		m.cfg.TodaySchedule = previous
		return err
	}
	return nil
}

// ConsoleTitle 使用实际监听端口区分控制台窗口，默认端口保持原有标题。
func ConsoleTitle(port int) string {
	const title = "AutoNexus - 自动化任务批量调度"
	if port == 18080 {
		return title
	}
	return fmt.Sprintf("%s (:%d)", title, port)
}

// UpdateAuthToken 更新局域网访问密码并落盘；非空密码始终存储为 PBKDF2 哈希。
func (m *Manager) UpdateAuthToken(token string) error {
	stored := token
	if stored != "" {
		hashed, err := HashAuthToken(stored)
		if err != nil {
			return err
		}
		stored = hashed
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	previous := m.cfg.AuthToken
	m.cfg.AuthToken = stored
	if err := m.saveLocked(); err != nil {
		// 落盘失败必须回滚内存状态，避免内存与文件不一致导致鉴权判断漂移
		m.cfg.AuthToken = previous
		return err
	}
	return nil
}

// UpdateLANEnabled 更新局域网访问开关并落盘
func (m *Manager) UpdateLANEnabled(enabled bool) error {
	return m.UpdateSettings(&enabled, "")
}

// UpdateTheme 更新界面主题 (auto/dark/light) 并落盘
func (m *Manager) UpdateTheme(theme string) error {
	return m.UpdateSettings(nil, theme)
}

// UpdateSettings 校验全部通用设置后，在同一把锁下更新并一次落盘。
// 未提供的字段保持原值；写入失败时恢复内存中的设置。
func (m *Manager) UpdateSettings(lanEnabled *bool, theme string) error {
	if theme != "" && theme != "auto" && theme != "dark" && theme != "light" {
		return fmt.Errorf("无效的主题设置，仅支持 auto/dark/light")
	}
	if lanEnabled == nil && theme == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	previousLAN, previousTheme := m.cfg.LANEnabled, m.cfg.Theme
	if lanEnabled != nil {
		m.cfg.LANEnabled = *lanEnabled
	}
	if theme != "" {
		m.cfg.Theme = theme
	}
	if err := m.saveLocked(); err != nil {
		m.cfg.LANEnabled, m.cfg.Theme = previousLAN, previousTheme
		return err
	}
	return nil
}

// SetTaskEnabled 设置特定任务的启停开关
func (m *Manager) SetTaskEnabled(taskID string, enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	found := false
	for _, t := range m.cfg.Tasks {
		if t.ID == taskID {
			t.Enabled = enabled
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("task %s not found", taskID)
	}
	return m.saveLocked()
}

// AddTask 动态新增一个任务并落盘
func (m *Manager) AddTask(task *TaskConfig) error {
	return m.AddTaskWithAgentAccess(task, nil)
}

func (m *Manager) AddTaskWithAgentAccess(task *TaskConfig, allowed *bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if task.ID == "" {
		task.ID = fmt.Sprintf("task_%d", time.Now().UnixMilli())
	}
	if task.Name == "" {
		task.Name = task.ID
	}
	if task.Executable == "" {
		return fmt.Errorf("可执行文件路径不能为空")
	}
	if task.RefreshTime == "" {
		task.RefreshTime = "04:00"
	}

	for _, t := range m.cfg.Tasks {
		if t.ID == task.ID {
			return fmt.Errorf("任务 ID '%s' 已存在", task.ID)
		}
	}

	previous := m.cfg.Tasks
	m.cfg.Tasks = append(m.cfg.Tasks, task)
	// 新任务默认不继承同 ID 的残留授权。
	allow := allowed != nil && *allowed
	if err := m.saveTaskLocked(task.ID, &allow); err != nil {
		m.cfg.Tasks = previous
		return err
	}
	return nil
}

// UpdateTask 更新已有任务配置并落盘，落盘失败时回滚内存值。
func (m *Manager) UpdateTask(task *TaskConfig) error {
	return m.UpdateTaskWithAgentAccess(task, nil)
}

func (m *Manager) UpdateTaskWithAgentAccess(task *TaskConfig, allowed *bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if task.ID == "" {
		return fmt.Errorf("缺少任务 ID")
	}
	if task.Executable == "" {
		return fmt.Errorf("可执行文件路径不能为空")
	}

	idx := -1
	var previous *TaskConfig
	for i, t := range m.cfg.Tasks {
		if t.ID == task.ID {
			if task.GameProcessNames == nil {
				task.GameProcessNames = t.GameProcessNames
			}
			if task.RefreshTime == "" {
				task.RefreshTime = t.RefreshTime
			}
			if task.LastStartTime == "" {
				task.LastStartTime = t.LastStartTime
			}
			if task.LastDuration == "" {
				task.LastDuration = t.LastDuration
			}
			if task.LastSuccess == nil {
				task.LastSuccess = t.LastSuccess
			}
			if task.LastError == "" {
				task.LastError = t.LastError
			}
			if task.MaaEntryAliases == nil {
				// 与既有"新值零值回退旧值"模式一致：更新请求未携带别名映射时保留原有别名
				task.MaaEntryAliases = t.MaaEntryAliases
			}
			normalizeTaskMAABinding(task, t)
			previous = t
			idx = i
			m.cfg.Tasks[i] = task
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("未找到任务 ID '%s'", task.ID)
	}
	if err := m.saveTaskLocked(task.ID, allowed); err != nil {
		m.cfg.Tasks[idx] = previous
		return err
	}
	return nil
}

// saveTaskLocked 同时保存任务和 L2 授权，落盘失败时恢复授权列表。
func (m *Manager) saveTaskLocked(taskID string, allowed *bool) error {
	if allowed == nil {
		return m.saveLocked()
	}
	previous := m.cfg.MCP.AllowedTaskIDs
	contains := slices.Contains(previous, taskID)
	if *allowed && !contains {
		m.cfg.MCP.AllowedTaskIDs = append(slices.Clone(previous), taskID)
	} else if !*allowed && contains {
		m.cfg.MCP.AllowedTaskIDs = slices.DeleteFunc(slices.Clone(previous), func(id string) bool { return id == taskID })
	}
	if err := m.saveLocked(); err != nil {
		m.cfg.MCP.AllowedTaskIDs = previous
		return err
	}
	return nil
}

// UpdateTaskFields 在同一互斥锁内基于最新任务快照增量更新指定字段并落盘；失败时恢复原任务，避免覆盖并发写入的运行统计。
func (m *Manager) UpdateTaskFields(taskID string, mutate func(task *TaskConfig) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	for i, current := range m.cfg.Tasks {
		if current.ID != taskID {
			continue
		}
		updated := cloneTaskConfig(current)
		if err := mutate(updated); err != nil {
			return err
		}
		if updated.Executable == "" {
			return fmt.Errorf("可执行文件路径不能为空")
		}
		normalizeTaskMAABinding(updated, current)
		m.cfg.Tasks[i] = updated
		if err := m.saveLocked(); err != nil {
			m.cfg.Tasks[i] = current
			return err
		}
		return nil
	}
	return fmt.Errorf("未找到任务 ID '%s'", taskID)
}

func cloneTaskConfig(t *TaskConfig) *TaskConfig {
	item := *t
	if t.Args != nil {
		item.Args = append([]string{}, t.Args...)
	}
	if t.GameProcessNames != nil {
		item.GameProcessNames = append([]string{}, t.GameProcessNames...)
	}
	if t.LastSuccess != nil {
		v := *t.LastSuccess
		item.LastSuccess = &v
	}
	if t.MaaEntryAliases != nil {
		aliases := make(map[string]string, len(t.MaaEntryAliases))
		for k, v := range t.MaaEntryAliases {
			aliases[k] = v
		}
		item.MaaEntryAliases = aliases
	}
	return &item
}

func normalizeTaskMAABinding(updated, previous *TaskConfig) {
	effectiveWorkingDir := func(dir, executable string) string {
		if dir == "" {
			dir = filepath.Dir(executable)
		}
		return filepath.Clean(dir)
	}
	pathChanged := updated.Executable != previous.Executable || effectiveWorkingDir(updated.WorkingDir, updated.Executable) != effectiveWorkingDir(previous.WorkingDir, previous.Executable)
	if pathChanged || !maa.HasInterface(updated.WorkingDir, updated.Executable) {
		updated.MAAConfigID = ""
		updated.MAAConfigName = ""
	} else if updated.MAAConfigID == "" {
		updated.MAAConfigID = previous.MAAConfigID
		updated.MAAConfigName = previous.MAAConfigName
	}
}

// UpdateTaskMAABinding updates only the two saved MAA binding fields atomically.
func (m *Manager) UpdateTaskMAABinding(taskID, configID, configName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, task := range m.cfg.Tasks {
		if task.ID != taskID {
			continue
		}
		oldID, oldName := task.MAAConfigID, task.MAAConfigName
		task.MAAConfigID, task.MAAConfigName = configID, configName
		if err := m.saveLocked(); err != nil {
			task.MAAConfigID, task.MAAConfigName = oldID, oldName
			return err
		}
		return nil
	}
	return fmt.Errorf("未找到任务 ID '%s'", taskID)
}

// UpdateTaskRunStats 更新任务的最近启动时间、运行时长与执行结果并落盘持久化
func (m *Manager) UpdateTaskRunStats(taskID string, startTime string, duration string, success bool, errorMsg string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, t := range m.cfg.Tasks {
		if t.ID == taskID {
			t.LastStartTime = startTime
			t.LastDuration = duration
			t.LastSuccess = &success
			t.LastError = errorMsg
			break
		}
	}
	return m.saveLocked()
}

// DeleteTask 删除指定任务并落盘
func (m *Manager) DeleteTask(taskID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	newTasks := make([]*TaskConfig, 0, len(m.cfg.Tasks))
	found := false
	for _, t := range m.cfg.Tasks {
		if t.ID == taskID {
			found = true
			continue
		}
		newTasks = append(newTasks, t)
	}
	if !found {
		return fmt.Errorf("未找到任务 ID '%s'", taskID)
	}
	previous := m.cfg.Tasks
	m.cfg.Tasks = newTasks
	deny := false
	if err := m.saveTaskLocked(taskID, &deny); err != nil {
		m.cfg.Tasks = previous
		return err
	}
	return nil
}

func (m *Manager) saveLocked() error {

	dir := filepath.Dir(m.filePath)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}

	data, err := json.MarshalIndent(m.cfg, "", "  ")
	if err != nil {
		return err
	}
	return replaceConfigFile(m.filePath, data)
}

// 统一原子替换，避免刷新成功后普通配置写入又恢复旧代次。
// 固定暂存路径与配置文件一起受 MCP 文件策略保护。
func replaceConfigFile(path string, data []byte) error {
	tmp := path + ".oauth-new"
	// 上次未完成的暂存内容从不作为有效配置读取。
	if err := os.Remove(tmp); err != nil && !os.IsNotExist(err) {
		return err
	}
	f, err := createConfigTemp(tmp)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = replaceConfigPath(tmp, path); err != nil {
		return fmt.Errorf("保存配置: %w", err)
	}
	return nil
}

// ParseHourMinute 解析 "HH:MM" 格式，若不符合格式返回默认时分
func ParseHourMinute(s string, defaultHour, defaultMin int) (int, int) {
	if len(s) == 5 && s[2] == ':' {
		var h, m int
		if _, err := fmt.Sscanf(s, "%02d:%02d", &h, &m); err == nil {
			if h >= 0 && h < 24 && m >= 0 && m < 60 {
				return h, m
			}
		}
	}
	return defaultHour, defaultMin
}

// GetCycleStartTime 计算指定刷新时间在当前时刻下的日常周期起始时间
func GetCycleStartTime(refreshTimeStr string, now time.Time) time.Time {
	h, m := ParseHourMinute(refreshTimeStr, 4, 0)
	todayRefresh := time.Date(now.Year(), now.Month(), now.Day(), h, m, 0, 0, now.Location())
	if now.Before(todayRefresh) {
		// 尚未到达今天的刷新时间，属于昨日日常周期
		return todayRefresh.AddDate(0, 0, -1)
	}
	// 已到达或超过今天的刷新时间，属于今日日常周期
	return todayRefresh
}

// IsTaskCompletedInCurrentCycle 判断任务在当前日常周期内是否已成功执行完成
func IsTaskCompletedInCurrentCycle(task *TaskConfig, now time.Time) bool {
	if task == nil || task.LastSuccess == nil || !*task.LastSuccess || task.LastStartTime == "" {
		return false
	}
	lastStart, err := time.ParseInLocation("2006-01-02 15:04:05", task.LastStartTime, now.Location())
	if err != nil {
		return false
	}
	cycleStart := GetCycleStartTime(task.RefreshTime, now)
	return !lastStart.Before(cycleStart)
}

// GetWaitDurationUntilRefresh 计算距任务下一次日常刷新还需等待的时间 (未到刷新时间返回 > 0，已过刷新时间返回 0)
func GetWaitDurationUntilRefresh(refreshTimeStr string, now time.Time) time.Duration {
	if refreshTimeStr == "" {
		return 0
	}
	h, m := ParseHourMinute(refreshTimeStr, 4, 0)
	todayRefresh := time.Date(now.Year(), now.Month(), now.Day(), h, m, 0, 0, now.Location())
	if now.Before(todayRefresh) {
		return todayRefresh.Sub(now)
	}
	return 0
}
