package server

import (
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"autonexus/internal/config"
	"autonexus/internal/engine"
	"autonexus/internal/executor"
	"autonexus/internal/maa"
	"autonexus/internal/mcpserver"
)

//go:embed web/index.html
var indexHTML []byte

//go:embed web/redesign.css
var redesignCSS []byte

//go:embed web/workspace.js
var workspaceJS []byte

//go:embed web/app-icon.svg
var appIconSVG []byte

// Server HTTP 与 WebSocket Web 服务
type Server struct {
	configMgr    *config.Manager
	engine       *engine.Engine
	broadcaster  *executor.Broadcaster
	mcpSvc       *mcpserver.Service
	mux          *http.ServeMux
	sessionToken string // 本地控制台进程内会话令牌，不落盘
	ticketMu     sync.Mutex
	ticket       string
	ticketUntil  time.Time
	logonMu      sync.Mutex
	logonStartup func(*bool) (map[string]string, bool)
	onRestart    func()
	elevated     bool // 服务启动前设置的实际 Windows 提权状态
	settingsMu   sync.Mutex
	authMu       sync.Mutex
	authFails    int // 连续认证失败次数（访问密码可能为弱口令，用于拖慢爆破）
}

// NewServer 创建 Web 服务实例并挂载路由
func NewServer(cfgMgr *config.Manager, eng *engine.Engine, b *executor.Broadcaster) *Server {
	tokenBytes := make([]byte, 32)
	_, _ = rand.Read(tokenBytes)
	s := &Server{
		configMgr:    cfgMgr,
		engine:       eng,
		broadcaster:  b,
		mux:          http.NewServeMux(),
		sessionToken: hex.EncodeToString(tokenBytes),
	}

	s.setupRoutes()
	return s
}

// SetMCPService 绑定标准 MCP 服务端，用于挂载 /mcp 入口及控制台 MCP 配置/审计接口。
func (s *Server) SetMCPService(svc *mcpserver.Service) {
	s.mcpSvc = svc
}

// SessionToken 返回当前服务实例的内存随机会话令牌。
func (s *Server) SessionToken() string {
	return s.sessionToken
}

// IssueConsoleTicket 仅供原生托盘调用；票据仅存内存，30 秒过期，新票据覆盖旧票据。
func (s *Server) IssueConsoleTicket() string {
	s.ticketMu.Lock()
	defer s.ticketMu.Unlock()
	b := make([]byte, 32)
	rand.Read(b)
	s.ticket = hex.EncodeToString(b)
	s.ticketUntil = time.Now().Add(30 * time.Second)
	return s.ticket
}

// SetLogonStartup 在服务启动前绑定自启操作与受控重启通知。
func (s *Server) SetLogonStartup(fn func(*bool) (map[string]string, bool), onRestart func()) {
	s.logonStartup, s.onRestart = fn, onRestart
}

// 本地专用接口只接受同源回环浏览器请求。
func localBrowserRequest(r *http.Request) bool {
	if !isLoopbackRequest(r) {
		return false
	}
	origin := r.Header.Get("Origin")
	// 同源 GET 通常没有 Origin，使用浏览器的 Fetch Metadata 判断来源。
	if origin == "" && r.Method == http.MethodGet {
		return r.Header.Get("Sec-Fetch-Site") == "same-origin"
	}
	return strings.EqualFold(origin, "http://"+r.Host)
}

// 自启仅接受本地启动会话的 Bearer，不接受密码、MCP 令牌或查询参数。
func (s *Server) localSessionRequest(r *http.Request) bool {
	return isLoopbackRequest(r) && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.sessionToken)) == 1
}

func (s *Server) handleAuthExchange(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !localBrowserRequest(r) {
		s.writeError(w, http.StatusForbidden, "仅限同源本机控制台兑换")
		return
	}
	var req struct {
		Ticket string `json:"ticket"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "无效的登录票据")
		return
	}
	// 校验、过期清理与消费必须在同一把锁内，避免并发重复兑换。
	s.ticketMu.Lock()
	if !time.Now().Before(s.ticketUntil) {
		s.ticket = ""
	}
	valid := s.ticket != "" && subtle.ConstantTimeCompare([]byte(s.ticket), []byte(req.Ticket)) == 1
	if valid {
		s.ticket = ""
	}
	s.ticketMu.Unlock()
	if !valid {
		s.writeError(w, http.StatusUnauthorized, "登录票据已过期或使用，请从托盘重新打开")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"session_token": s.sessionToken})
}

func (s *Server) handleLogonStartup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !localBrowserRequest(r) || !s.localSessionRequest(r) || s.logonStartup == nil {
		s.writeError(w, http.StatusForbidden, "登录自启仅限本机启动的控制台")
		return
	}
	// 自启操作可能等待用户确认或 UAC，同一时间只允许一次操作。
	if !s.logonMu.TryLock() {
		s.writeError(w, http.StatusConflict, "正在处理登录自启，请稍后再试")
		return
	}
	defer s.logonMu.Unlock()
	var enabled *bool
	if r.Method == http.MethodPost {
		var req struct {
			Enabled *bool `json:"enabled"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || req.Enabled == nil {
			s.writeError(w, http.StatusBadRequest, "缺少自启开关")
			return
		}
		enabled = req.Enabled
	}
	result, restart := s.logonStartup(enabled)
	status := http.StatusOK
	if result["error"] != "" {
		status = http.StatusBadRequest
	}
	s.writeJSON(w, status, result)
	if restart && s.onRestart != nil {
		// Shutdown 会等待本请求真正返回，再释放单实例运行权。
		s.onRestart()
	}
}

// RequireAuthentication 在服务启动前设置高权限宿主的鉴权要求。
func (s *Server) RequireAuthentication(elevated bool) { s.elevated = elevated }

// Handler 返回 HTTP 处理器（外层包裹局域网访问令牌校验）
func (s *Server) Handler() http.Handler {
	return s.withAuthToken(s.mux)
}

// isPublicPath 静态页面壳不含任何敏感数据，放行以支持手机首次通过配对链接打开；API 与 WebSocket 一律校验令牌
func isPublicPath(p string) bool {
	return p == "/" || strings.HasPrefix(p, "/assets/")
}

// withAuthToken 访问控制中间件，判定顺序：
//  0. 状态变更请求先过同源校验 (在回环鉴权之前) —— 本机浏览器里的恶意网页向 127.0.0.1
//     发 no-cors POST 恰好满足「回环来源+回环 Host」，若不过此关可跨站改配置；
//  1. 局域网开关关闭时拒绝非本机回环请求；
//  2. 静态页面壳不含敏感数据，直接放行以承载登录框；
//  3. 仅普通权限宿主未设密码时开放；高权限宿主始终验证凭据；
//  4. 已设密码时，所有请求 (含本机回环) 均须校验凭据：
//     - 回环请求可接受内存随机会话令牌 (供本机桌面会话使用，不作为同一用户进程间的安全隔离)；
//     - 或校验 PBKDF2 访问密码 (Bearer 头 / token 查询参数)。
func (s *Server) withAuthToken(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" {
			next.ServeHTTP(w, r)
			return
		}
		if !sameOriginRequest(r) {
			s.writeError(w, http.StatusForbidden, "跨站请求被拒绝")
			return
		}
		// 仅这两个专用接口有独立、更严格的鉴权。
		if r.URL.Path == "/api/v1/auth/exchange" || r.URL.Path == "/api/v1/system/logon-startup" {
			next.ServeHTTP(w, r)
			return
		}
		isLoopback := isLoopbackRequest(r)
		if !isLoopback && strings.HasPrefix(r.URL.Path, "/api/v1/mcp/") {
			s.writeError(w, http.StatusForbidden, "MCP 管理接口仅限本机控制台访问")
			return
		}
		cfg := s.configMgr.Get()
		if !isLoopback && s.elevated && cfg.AuthToken == "" {
			s.writeError(w, http.StatusForbidden, "管理员模式请先设置访问密码，再开启局域网访问")
			return
		}
		if !isLoopback && !cfg.LANEnabled {
			s.writeError(w, http.StatusForbidden, "局域网访问已关闭，请在电脑端控制台的设置中开启")
			return
		}
		if isPublicPath(r.URL.Path) || (!s.elevated && cfg.AuthToken == "") {
			next.ServeHTTP(w, r)
			return
		}
		candidate := requestToken(r)
		if candidate == "" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="autonexus"`)
			s.writeError(w, http.StatusUnauthorized, "访问密码错误或缺失，请在打开的页面中输入访问密码")
			return
		}
		if isLoopback && s.sessionToken != "" && subtle.ConstantTimeCompare([]byte(candidate), []byte(s.sessionToken)) == 1 {
			s.recordAuthResult(true)
			next.ServeHTTP(w, r)
			return
		}
		if config.VerifyAuthToken(cfg.AuthToken, candidate) {
			s.recordAuthResult(true)
			next.ServeHTTP(w, r)
			return
		}
		// 访问密码可能为用户自设的弱口令：连续失败达到阈值后每次失败延迟响应，拖慢局域网内的爆破尝试
		if s.recordAuthResult(false) >= 5 {
			time.Sleep(2 * time.Second)
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="autonexus"`)
		s.writeError(w, http.StatusUnauthorized, "访问密码错误或缺失，请在打开的页面中输入访问密码")
	})
}

// sameOriginRequest 校验状态变更请求的来源：浏览器对 POST/PUT/DELETE 恒携带 Origin，
// 同源请求的 Origin 主机部分必然等于 r.Host (本机浏览器与回环、局域网手机与自身地址皆然)；
// 非浏览器客户端 (curl/脚本) 不携带 Origin，凭据校验由后续鉴权逻辑兜底
func sameOriginRequest(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && u.Host != "" && strings.EqualFold(u.Host, r.Host)
}

// isLoopbackRequest 判断请求是否为本机可信请求：来源地址与 Host 头必须同为回环。
// 仅看 RemoteAddr 会留下 DNS rebinding 面——恶意网页把域名解析到 127.0.0.1 后，
// 请求虽来自回环但 Host 仍是攻击者域名，不能享受免密豁免。
func isLoopbackRequest(r *http.Request) bool {
	remoteHost, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		remoteHost = r.RemoteAddr
	}
	ip := net.ParseIP(remoteHost)
	if ip == nil || !ip.IsLoopback() {
		return false
	}

	reqHost := r.Host
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		reqHost = h
	}
	reqHost = strings.ToLower(strings.Trim(reqHost, "[]"))
	if reqHost == "localhost" {
		return true
	}
	hostIP := net.ParseIP(reqHost)
	return hostIP != nil && hostIP.IsLoopback()
}

// recordAuthResult 记录认证结果：成功清零连续失败计数并返回 0，失败自增并返回当前连续失败次数
func (s *Server) recordAuthResult(success bool) int {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if success {
		s.authFails = 0
		return 0
	}
	s.authFails++
	return s.authFails
}

// requestToken 提取访问令牌：优先 Authorization: Bearer 请求头；浏览器 WebSocket 无法自定义请求头，故同时接受 token 查询参数
func requestToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	}
	return r.URL.Query().Get("token")
}

func (s *Server) setupRoutes() {
	s.mux.HandleFunc("POST /api/v1/auth/exchange", s.handleAuthExchange)
	s.mux.HandleFunc("GET /api/v1/system/logon-startup", s.handleLogonStartup)
	s.mux.HandleFunc("POST /api/v1/system/logon-startup", s.handleLogonStartup)
	// REST API
	s.mux.HandleFunc("GET /api/v1/status", s.handleGetStatus)
	s.mux.HandleFunc("POST /api/v1/queue/start", s.handleStartQueue)
	s.mux.HandleFunc("POST /api/v1/queue/stop", s.handleStopQueue)
	s.mux.HandleFunc("POST /api/v1/queue/skip-wait", s.handleSkipWait)
	s.mux.HandleFunc("POST /api/v1/schedule", s.handleUpdateSchedule)
	s.mux.HandleFunc("POST /api/v1/schedule/today", s.handleUpdateTodaySchedule)
	s.mux.HandleFunc("POST /api/v1/settings", s.handleUpdateSettings)
	s.mux.HandleFunc("POST /api/v1/auth/token", s.handleUpdateAuthToken)
	s.mux.HandleFunc("POST /api/v1/tasks", s.handleCreateTask)
	s.mux.HandleFunc("PUT /api/v1/tasks/{id}", s.handleUpdateTask)
	s.mux.HandleFunc("DELETE /api/v1/tasks/{id}", s.handleDeleteTask)
	s.mux.HandleFunc("GET /api/v1/tasks/{id}/logs", s.handleGetTaskLogs)
	s.mux.HandleFunc("GET /api/v1/tasks/{id}/maa", s.handleGetTaskMAAConfig)
	s.mux.HandleFunc("POST /api/v1/tasks/{id}/maa", s.handleUpdateTaskMAAConfig)
	s.mux.HandleFunc("POST /api/v1/tasks/{id}/maa/task-entries/duplicate", s.handleDuplicateTaskMAAEntry)
	s.mux.HandleFunc("PUT /api/v1/tasks/{id}/maa/task-entries/{entry_id}/alias", s.handleUpdateTaskMAAEntryAlias)
	s.mux.HandleFunc("POST /api/v1/tasks/{id}/run", s.handleRunTask)
	s.mux.HandleFunc("POST /api/v1/tasks/{id}/toggle", s.handleToggleTask)
	s.mux.HandleFunc("POST /api/v1/tasks/reorder", s.handleReorderTasks)

	// 本地/宿主机文件浏览器 API
	s.mux.HandleFunc("GET /api/v1/fs/browse", s.handleBrowseFS)

	// MCP 控制台配置与审计 API（仅接受控制台凭据，绝不接受 MCP Token）
	s.mux.HandleFunc("GET /api/v1/mcp/config", s.handleGetMCPConfig)
	s.mux.HandleFunc("POST /api/v1/mcp/config", s.handleUpdateMCPConfig)
	s.mux.HandleFunc("POST /api/v1/mcp/token/rotate", s.handleRotateMCPToken)
	s.mux.HandleFunc("POST /api/v1/mcp/token/revoke", s.handleRevokeMCPToken)
	s.mux.HandleFunc("GET /api/v1/mcp/audit", s.handleGetMCPAudit)

	// 标准 MCP Streamable HTTP 入口（由 mcpSvc.Handler 独立做网段与 MCP Token 鉴权）
	s.mux.HandleFunc("/mcp", s.handleMCP)

	// WebSocket 日志流
	s.mux.HandleFunc("GET /ws/logs", s.handleWSLogs)

	// 嵌入式 Web 控制台
	s.mux.HandleFunc("GET /assets/app-icon.svg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(appIconSVG)
	})
	s.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(indexHTML)
	})
	s.mux.HandleFunc("GET /assets/redesign.css", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		_, _ = w.Write(redesignCSS)
	})
	s.mux.HandleFunc("GET /assets/workspace.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(workspaceJS)
	})
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func (s *Server) writeError(w http.ResponseWriter, status int, msg string) {
	s.writeJSON(w, status, map[string]string{"error": msg})
}

func (s *Server) handleGetStatus(w http.ResponseWriter, r *http.Request) {
	status := s.engine.GetStatus()
	s.writeJSON(w, http.StatusOK, struct {
		engine.StatusSnapshot
		AuthRequired bool `json:"auth_required"`
		LocalSession bool `json:"local_session"`
	}{status, s.elevated, s.localSessionRequest(r)})
}

func (s *Server) handleStartQueue(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("force") == "true"
	if r.Header.Get("Content-Type") == "application/json" {
		var req struct {
			Force bool `json:"force"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil && req.Force {
			force = true
		}
	}

	if err := s.engine.StartQueue(force); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"message": "队列调度已触发启动"})
}

func (s *Server) handleStopQueue(w http.ResponseWriter, r *http.Request) {
	if err := s.engine.StopQueue(); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"message": "急停指令已发送"})
}

func (s *Server) handleSkipWait(w http.ResponseWriter, r *http.Request) {
	if err := s.engine.SkipScheduleWait(); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"message": "已取消刷新等待"})
}

func (s *Server) handleUpdateSchedule(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ScheduleEnabled bool   `json:"schedule_enabled"`
		ScheduleTime    string `json:"schedule_time"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "解析请求参数失败")
		return
	}

	if err := s.configMgr.UpdateSchedule(req.ScheduleEnabled, req.ScheduleTime); err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.engine.NotifyScheduleChanged()
	s.writeJSON(w, http.StatusOK, map[string]string{"message": "定时调度配置已更新"})
}

func (s *Server) handleUpdateTodaySchedule(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TodaySchedule *string `json:"today_schedule"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.TodaySchedule == nil {
		s.writeError(w, http.StatusBadRequest, "解析请求参数失败")
		return
	}
	if err := s.configMgr.UpdateTodaySchedule(*req.TodaySchedule); err != nil {
		status := http.StatusBadRequest
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			status = http.StatusInternalServerError
		}
		s.writeError(w, status, err.Error())
		return
	}
	s.engine.NotifyScheduleChanged()
	s.writeJSON(w, http.StatusOK, map[string]string{"message": "今日调度已更新"})
}

// handleUpdateSettings 更新局域网访问、界面主题等通用设置
func (s *Server) handleUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LANEnabled *bool  `json:"lan_enabled"`
		Theme      string `json:"theme"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "解析请求参数失败")
		return
	}
	if req.Theme != "" && req.Theme != "auto" && req.Theme != "dark" && req.Theme != "light" {
		s.writeError(w, http.StatusBadRequest, "无效的主题设置，仅支持 auto/dark/light")
		return
	}
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	if s.elevated && req.LANEnabled != nil && *req.LANEnabled && s.configMgr.Get().AuthToken == "" {
		s.writeError(w, http.StatusBadRequest, "管理员模式请先设置访问密码，再开启局域网访问")
		return
	}
	if err := s.configMgr.UpdateSettings(req.LANEnabled, req.Theme); err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"message": "设置已保存"})
}

// handleUpdateAuthToken 设置自定义访问密码；传空串表示清除密码回到免密访问
func (s *Server) handleUpdateAuthToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "解析请求参数失败")
		return
	}
	req.Token = strings.TrimSpace(req.Token)
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	if req.Token == "" {
		if s.elevated && s.configMgr.Get().LANEnabled {
			s.writeError(w, http.StatusBadRequest, "请先关闭局域网访问，再清除访问密码")
			return
		}
		if err := s.configMgr.UpdateAuthToken(""); err != nil {
			s.writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		message := "访问密码已清除，所有设备可直接访问"
		if s.elevated {
			message = "访问密码已清除，仅本机桌面可访问"
		}
		s.writeJSON(w, http.StatusOK, map[string]string{"message": message})
		return
	}
	// 按字符数而非字节数校验，与界面文案「6~128 位」语义一致 (UTF-8 下一个汉字占 3 字节)
	if n := len([]rune(req.Token)); n < 6 || n > 128 {
		s.writeError(w, http.StatusBadRequest, "访问密码长度需在 6~128 个字符之间")
		return
	}
	if err := s.configMgr.UpdateAuthToken(req.Token); err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"message": "访问密码已更新，其他设备需重新验证"})
}

func (s *Server) handleRunTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		s.writeError(w, http.StatusBadRequest, "缺少 task id")
		return
	}

	if err := s.engine.RunSingleTask(id); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"message": fmt.Sprintf("单项任务 [%s] 已启动", id)})
}

func (s *Server) handleToggleTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		s.writeError(w, http.StatusBadRequest, "缺少 task id")
		return
	}

	// 查找当前状态并翻转
	cfg := s.configMgr.Get()
	var currentVal bool
	found := false
	for _, t := range cfg.Tasks {
		if t.ID == id {
			currentVal = t.Enabled
			found = true
			break
		}
	}
	if !found {
		s.writeError(w, http.StatusNotFound, "未找到该任务")
		return
	}

	newVal := !currentVal
	// 支持请求体覆盖
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err == nil && body.Enabled != nil {
		newVal = *body.Enabled
	}

	if err := s.configMgr.SetTaskEnabled(id, newVal); err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]any{
		"id":      id,
		"enabled": newVal,
	})
}

func (s *Server) handleReorderTasks(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TaskIDs []string `json:"task_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.TaskIDs) == 0 {
		s.writeError(w, http.StatusBadRequest, "无效的任务顺序请求体")
		return
	}

	cfg := s.configMgr.Get()
	taskMap := make(map[string]*config.TaskConfig)
	for _, t := range cfg.Tasks {
		taskMap[t.ID] = t
	}

	var newTasks []*config.TaskConfig
	seen := make(map[string]bool)

	for _, id := range body.TaskIDs {
		id = strings.TrimSpace(id)
		if t, ok := taskMap[id]; ok && !seen[id] {
			newTasks = append(newTasks, t)
			seen[id] = true
		}
	}

	// 把未包含进来的原有任务追加在后面
	for _, t := range cfg.Tasks {
		if !seen[t.ID] {
			newTasks = append(newTasks, t)
		}
	}

	if err := s.configMgr.UpdateTasks(newTasks); err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]any{
		"tasks": newTasks,
	})
}

type taskConfigInput struct {
	config.TaskConfig
	AllowAgent *bool `json:"allow_agent"`
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	var task taskConfigInput
	if err := json.NewDecoder(r.Body).Decode(&task); err != nil {
		s.writeError(w, http.StatusBadRequest, "解析任务 JSON 失败: "+err.Error())
		return
	}
	if err := s.configMgr.AddTaskWithAgentAccess(&task.TaskConfig, task.AllowAgent); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.writeJSON(w, http.StatusCreated, task.TaskConfig)
}

func (s *Server) handleUpdateTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		s.writeError(w, http.StatusBadRequest, "缺少 task id")
		return
	}
	var task taskConfigInput
	if err := json.NewDecoder(r.Body).Decode(&task); err != nil {
		s.writeError(w, http.StatusBadRequest, "解析任务 JSON 失败: "+err.Error())
		return
	}
	task.ID = id
	if err := s.configMgr.UpdateTaskWithAgentAccess(&task.TaskConfig, task.AllowAgent); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, task.TaskConfig)
}

func (s *Server) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		s.writeError(w, http.StatusBadRequest, "缺少 task id")
		return
	}
	if err := s.configMgr.DeleteTask(id); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"message": "任务已删除"})
}

func (s *Server) handleGetTaskLogs(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	if taskID == "" {
		s.writeError(w, http.StatusBadRequest, "缺少 task id")
		return
	}

	cfg := s.configMgr.Get()
	var taskName string
	for _, t := range cfg.Tasks {
		if t.ID == taskID {
			taskName = t.Name
			break
		}
	}
	if taskName == "" {
		taskName = taskID
	}

	logs := s.broadcaster.GetTaskHistory(taskID)
	s.writeJSON(w, http.StatusOK, map[string]any{
		"task_id":   taskID,
		"task_name": taskName,
		"total":     len(logs),
		"logs":      logs,
	})
}

func (s *Server) handleGetTaskMAAConfig(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	if taskID == "" {
		s.writeError(w, http.StatusBadRequest, "缺少 task id")
		return
	}

	cfg := s.configMgr.Get()
	var targetTask *config.TaskConfig
	for _, t := range cfg.Tasks {
		if t.ID == taskID {
			targetTask = t
			break
		}
	}
	if targetTask == nil {
		s.writeError(w, http.StatusNotFound, "未找到任务")
		return
	}

	// 保留任务当前存储的原始绑定值，供控制台诊断绑定漂移。
	bindingID := targetTask.MAAConfigID
	bindingName := targetTask.MAAConfigName

	proj, err := maa.DetectProject(targetTask.WorkingDir, targetTask.Executable)
	if err != nil {
		s.writeJSON(w, http.StatusOK, map[string]any{
			"is_maa": false,
			"error":  err.Error(),
		})
		return
	}

	selectedConfigID := r.URL.Query().Get("config_id")
	if selectedConfigID == "" && targetTask.MAAConfigID != "" {
		selectedConfigID = targetTask.MAAConfigID
	}

	view, err := maa.GetConfigViewWithAliases(proj, selectedConfigID, targetTask.MaaEntryAliases)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "解析 MAA 配置失败: "+err.Error())
		return
	}

	// 任务尚未保存预设名称时，补齐绑定的显示信息。
	if view.ActiveConfigID != "" && targetTask.MAAConfigName == "" {
		for _, p := range view.Profiles {
			if p.ID == view.ActiveConfigID {
				targetTask.MAAConfigID = p.ID
				targetTask.MAAConfigName = p.Name
				_ = s.configMgr.UpdateTask(targetTask)
				break
			}
		}
	}

	// 绑定漂移诊断：任务绑定的预设 ID 已不在当前可用列表中（MXU 重建后实例 ID 换代）
	bindingStale := false
	if bindingID != "" {
		bindingStale = true
		for _, p := range view.Profiles {
			if p.ID == bindingID {
				bindingStale = false
				break
			}
		}
	}

	s.writeJSON(w, http.StatusOK, taskMAAConfigResponse{
		ConfigView:   view,
		BindingStale: bindingStale,
		BindingID:    bindingID,
		BindingName:  bindingName,
	})
}

// taskMAAConfigResponse 包含 MAA 配置视图与绑定漂移诊断字段。
type taskMAAConfigResponse struct {
	*maa.ConfigView
	BindingStale bool   `json:"binding_stale"` // 任务绑定的 maa_config_id 不在当前可用预设列表中
	BindingID    string `json:"binding_id"`    // 任务当前存储的绑定预设 ID（原样回显）
	BindingName  string `json:"binding_name"`  // 任务当前存储的绑定预设名称（原样回显）
}

func (s *Server) handleUpdateTaskMAAConfig(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	if taskID == "" {
		s.writeError(w, http.StatusBadRequest, "缺少 task id")
		return
	}

	cfg := s.configMgr.Get()
	var targetTask *config.TaskConfig
	for _, t := range cfg.Tasks {
		if t.ID == taskID {
			targetTask = t
			break
		}
	}
	if targetTask == nil {
		s.writeError(w, http.StatusNotFound, "未找到任务")
		return
	}

	proj, err := maa.DetectProject(targetTask.WorkingDir, targetTask.Executable)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "该任务未检测到有效的 MAA 项目: "+err.Error())
		return
	}

	var req maa.TaskUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "解析请求 JSON 失败: "+err.Error())
		return
	}

	if err := maa.SaveConfig(proj, &req); err != nil {
		s.writeError(w, http.StatusInternalServerError, "保存 MAA 配置失败: "+err.Error())
		return
	}

	// 记录选定的执行配置预设
	if req.ConfigID != "" {
		targetTask.MAAConfigID = req.ConfigID
		if view, err := maa.GetConfigView(proj, req.ConfigID); err == nil {
			for _, p := range view.Profiles {
				if p.ID == req.ConfigID {
					targetTask.MAAConfigName = p.Name
					break
				}
			}
		}
		_ = s.configMgr.UpdateTask(targetTask)
	}

	s.writeJSON(w, http.StatusOK, map[string]any{
		"message":            "MAA 自动化配置已成功保存并在执行时生效",
		"active_config_id":   targetTask.MAAConfigID,
		"active_config_name": targetTask.MAAConfigName,
	})
}

// handleDuplicateTaskMAAEntry 复制 MXU 实例内的一条任务条目（紧随原条目插入深拷贝，新条目重新生成随机 id）。
// 官方设计允许同名任务多条目（如制衣任务可自行添加额外的制衣任务）；这是唯一允许写入第三方 MXU 文件的条目级操作。
func (s *Server) handleDuplicateTaskMAAEntry(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	if taskID == "" {
		s.writeError(w, http.StatusBadRequest, "缺少 task id")
		return
	}
	var req struct {
		EntryID  string `json:"entry_id"`
		ConfigID string `json:"config_id"` // 前端面板当前选中的预设；空则回退任务绑定的预设
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "解析请求 JSON 失败: "+err.Error())
		return
	}
	req.EntryID = strings.TrimSpace(req.EntryID)
	if req.EntryID == "" {
		s.writeError(w, http.StatusBadRequest, "缺少 entry_id")
		return
	}
	req.ConfigID = strings.TrimSpace(req.ConfigID)

	cfg := s.configMgr.Get()
	var targetTask *config.TaskConfig
	for _, t := range cfg.Tasks {
		if t.ID == taskID {
			targetTask = t
			break
		}
	}
	if targetTask == nil {
		s.writeError(w, http.StatusNotFound, "未找到任务")
		return
	}

	proj, err := maa.DetectProject(targetTask.WorkingDir, targetTask.Executable)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "该任务未检测到有效的 MAA 项目: "+err.Error())
		return
	}
	if proj.ConfigType != "mxu" {
		s.writeError(w, http.StatusBadRequest, "任务条目操作仅支持 MXU 类型项目")
		return
	}

	// 条目操作必须作用于面板当前可见的预设，避免"看 A 改 B"：显式传参优先，缺省回退任务绑定
	instanceID := req.ConfigID
	if instanceID == "" {
		instanceID = targetTask.MAAConfigID
	}
	newID, err := maa.DuplicateTaskEntry(proj, instanceID, req.EntryID)
	if err != nil {
		if errors.Is(err, maa.ErrEntryNotFound) {
			s.writeError(w, http.StatusNotFound, err.Error())
			return
		}
		if errors.Is(err, maa.ErrMXUInstanceNotFound) {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.writeError(w, http.StatusInternalServerError, "复制任务条目失败: "+err.Error())
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]any{
		"message":  "任务条目已复制",
		"entry_id": newID,
	})
}

// handleUpdateTaskMAAEntryAlias 设置/清除 MXU 任务条目的显示名别名。
// display_name 传空串表示删除该别名；别名数据只存 AutoNexus 自身的 config.json，绝不写第三方文件。
func (s *Server) handleUpdateTaskMAAEntryAlias(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	entryID := r.PathValue("entry_id")
	if taskID == "" || entryID == "" {
		s.writeError(w, http.StatusBadRequest, "缺少 task id 或 entry_id")
		return
	}
	var req struct {
		DisplayName string `json:"display_name"`
		ConfigID    string `json:"config_id"` // 前端面板当前选中的预设；空则回退任务绑定的预设
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "解析请求 JSON 失败: "+err.Error())
		return
	}
	req.DisplayName = strings.TrimSpace(req.DisplayName)
	req.ConfigID = strings.TrimSpace(req.ConfigID)

	cfg := s.configMgr.Get()
	var targetTask *config.TaskConfig
	for _, t := range cfg.Tasks {
		if t.ID == taskID {
			targetTask = t
			break
		}
	}
	if targetTask == nil {
		s.writeError(w, http.StatusNotFound, "未找到任务")
		return
	}

	proj, err := maa.DetectProject(targetTask.WorkingDir, targetTask.Executable)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "该任务未检测到有效的 MAA 项目: "+err.Error())
		return
	}
	if proj.ConfigType != "mxu" {
		s.writeError(w, http.StatusBadRequest, "任务条目别名仅支持 MXU 类型项目")
		return
	}

	// 条目存在性校验必须作用于面板当前可见的预设，避免"看 A 改 B"：显式传参优先，缺省回退任务绑定
	instanceID := req.ConfigID
	if instanceID == "" {
		instanceID = targetTask.MAAConfigID
	}
	// 仅对实时读 MXU 文件确认存在的条目生效
	exists, err := maa.TaskEntryExists(proj, instanceID, entryID)
	if err != nil {
		if errors.Is(err, maa.ErrMXUInstanceNotFound) {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.writeError(w, http.StatusInternalServerError, "校验任务条目失败: "+err.Error())
		return
	}
	if !exists {
		s.writeError(w, http.StatusNotFound, "未找到指定的任务条目: "+entryID)
		return
	}

	// 重建映射而非原地修改，避免波及 Manager 内部共享的 map
	newAliases := make(map[string]string, len(targetTask.MaaEntryAliases)+1)
	for k, v := range targetTask.MaaEntryAliases {
		newAliases[k] = v
	}
	if req.DisplayName == "" {
		delete(newAliases, entryID)
	} else {
		newAliases[entryID] = req.DisplayName
	}
	targetTask.MaaEntryAliases = newAliases
	if err := s.configMgr.UpdateTask(targetTask); err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]any{
		"message":      "任务条目显示名已更新",
		"display_name": req.DisplayName,
	})
}

// FSItem 文件系统项目（目录或文件）
type FSItem struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// BrowseFSResponse 文件浏览器响应结构
type BrowseFSResponse struct {
	Current string   `json:"current"`
	Parent  string   `json:"parent,omitempty"`
	Drives  []string `json:"drives,omitempty"`
	Folders []FSItem `json:"folders"`
	Files   []FSItem `json:"files"`
}

func listSystemDrives() []string {
	var drives []string
	for _, drive := range "CDEFGHIJKLMNOPQRSTUVWXYZ" {
		root := string(drive) + ":\\"
		if _, err := os.Stat(root); err == nil {
			drives = append(drives, string(drive)+":")
		}
	}
	if len(drives) == 0 {
		drives = append(drives, "C:")
	}
	return drives
}

func (s *Server) handleBrowseFS(w http.ResponseWriter, r *http.Request) {
	dirPath := strings.TrimSpace(r.URL.Query().Get("path"))

	resp := BrowseFSResponse{
		Folders: []FSItem{},
		Files:   []FSItem{},
	}

	if dirPath == "" {
		resp.Drives = listSystemDrives()
		s.writeJSON(w, http.StatusOK, resp)
		return
	}

	cleanPath := filepath.Clean(dirPath)
	if len(cleanPath) == 2 && cleanPath[1] == ':' {
		cleanPath += string(filepath.Separator)
	}

	entries, err := os.ReadDir(cleanPath)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "无法读取目录: "+err.Error())
		return
	}

	resp.Current = cleanPath
	parent := filepath.Dir(cleanPath)
	if parent != cleanPath {
		resp.Parent = parent
	}

	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, "$") || strings.HasPrefix(name, ".") {
			continue
		}

		fullPath := filepath.Join(cleanPath, name)
		if entry.IsDir() {
			resp.Folders = append(resp.Folders, FSItem{Name: name, Path: fullPath})
		} else {
			ext := strings.ToLower(filepath.Ext(name))
			if ext == ".exe" || ext == ".bat" || ext == ".cmd" || ext == ".ps1" || ext == ".py" || ext == ".sh" {
				resp.Files = append(resp.Files, FSItem{Name: name, Path: fullPath})
			}
		}
	}

	s.writeJSON(w, http.StatusOK, resp)
}

type mcpConfigView struct {
	Enabled         bool                  `json:"enabled"`
	LocalOnly       bool                  `json:"local_only"`
	AccessScope     string                `json:"access_scope"`
	DeviceName      string                `json:"device_name"`
	EffectiveDevice string                `json:"effective_device"`
	PermissionLevel string                `json:"permission_level"`
	TokenSet        bool                  `json:"token_set"`
	Directories     []config.MCPDirPolicy `json:"directories"`
	AllowedTaskIDs  []string              `json:"allowed_task_ids"`
	GeneratedToken  string                `json:"generated_token,omitempty"`
}

func toMCPConfigView(cfg config.MCPConfig, generated string) mcpConfigView {
	return mcpConfigView{
		Enabled:         cfg.Enabled,
		LocalOnly:       cfg.AccessScope == config.MCPAccessLocal,
		AccessScope:     cfg.AccessScope,
		DeviceName:      cfg.DeviceName,
		EffectiveDevice: mcpserver.EffectiveDeviceName(cfg),
		PermissionLevel: cfg.PermissionLevel,
		TokenSet:        cfg.TokenHash != "",
		Directories:     cfg.Directories,
		AllowedTaskIDs:  cfg.AllowedTaskIDs,
		GeneratedToken:  generated,
	}
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if s.mcpSvc == nil {
		s.writeError(w, http.StatusServiceUnavailable, "MCP 服务未初始化")
		return
	}
	s.mcpSvc.Handler().ServeHTTP(w, r)
}

func (s *Server) handleGetMCPConfig(w http.ResponseWriter, _ *http.Request) {
	s.writeJSON(w, http.StatusOK, toMCPConfigView(s.configMgr.Get().MCP, ""))
}

func (s *Server) handleUpdateMCPConfig(w http.ResponseWriter, r *http.Request) {
	var in config.MCPUpdateInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		s.writeError(w, http.StatusBadRequest, "解析请求参数失败")
		return
	}
	generated, err := s.configMgr.UpdateMCP(in)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, toMCPConfigView(s.configMgr.Get().MCP, generated))
}

func (s *Server) handleRotateMCPToken(w http.ResponseWriter, _ *http.Request) {
	plain, err := s.configMgr.RotateMCPToken()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, toMCPConfigView(s.configMgr.Get().MCP, plain))
}

func (s *Server) handleRevokeMCPToken(w http.ResponseWriter, _ *http.Request) {
	if err := s.configMgr.RevokeMCPToken(); err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, toMCPConfigView(s.configMgr.Get().MCP, ""))
}

func (s *Server) handleGetMCPAudit(w http.ResponseWriter, r *http.Request) {
	if s.mcpSvc == nil {
		s.writeJSON(w, http.StatusOK, map[string]any{"entries": []mcpserver.AuditEntry{}})
		return
	}
	limit := 50
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	entries := s.mcpSvc.QueryAudit(mcpserver.AuditFilter{
		Tool:     r.URL.Query().Get("tool"),
		Decision: r.URL.Query().Get("decision"),
		Query:    r.URL.Query().Get("q"),
		Limit:    limit,
	})
	s.writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}
