package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"autonexus/internal/config"
	"autonexus/internal/engine"
	"autonexus/internal/executor"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const defaultMaxTransientHistory = 20

var errToolDenied = errors.New("权限或策略拒绝")

type structuredToolError struct {
	msg string
}

func (e structuredToolError) Error() string { return e.msg }

type metaContextKey struct{}

type requestMeta struct {
	DeviceName string
	RemoteAddr string
	Config     config.MCPConfig
}

type commandResult struct {
	executor.TaskResult
	Status string `json:"status"`
}

// Service 封装标准 MCP Streamable HTTP 服务端、策略守卫与精简持久化审计日志。
type Service struct {
	cfgMgr              *config.Manager
	engine              *engine.Engine
	broadcaster         *executor.Broadcaster
	audit               *AuditLogger
	httpHandler         http.Handler
	protectedRead       []string
	protectedWrite      []string
	transientMu         sync.Mutex
	completedTransient  []commandResult
	maxTransientHistory int
}

// NewService 创建 MCP 服务实例。
func NewService(cfgMgr *config.Manager, eng *engine.Engine, b *executor.Broadcaster, audit *AuditLogger) *Service {
	if audit == nil {
		audit = NewAuditLogger("")
	}

	var protectedRead, protectedWrite []string
	if cfgPath := strings.TrimSpace(cfgMgr.FilePath()); cfgPath != "" {
		if abs, err := filepath.Abs(cfgPath); err == nil {
			protectedRead = append(protectedRead, abs)
			protectedWrite = append(protectedWrite, abs)
		}
	}
	if exe, err := os.Executable(); err == nil && strings.TrimSpace(exe) != "" {
		protectedWrite = append(protectedWrite, exe)
	}
	if ap := strings.TrimSpace(audit.FilePath()); ap != "" {
		if abs, err := filepath.Abs(ap); err == nil {
			protectedWrite = append(protectedWrite, abs)
			for i := 1; i <= defaultMaxAuditArchives; i++ {
				protectedWrite = append(protectedWrite, fmt.Sprintf("%s.%d", abs, i))
			}
		}
	}

	s := &Service{
		cfgMgr:              cfgMgr,
		engine:              eng,
		broadcaster:         b,
		audit:               audit,
		protectedRead:       protectedRead,
		protectedWrite:      protectedWrite,
		maxTransientHistory: defaultMaxTransientHistory,
	}
	s.httpHandler = mcp.NewStreamableHTTPHandler(s.serverForRequest, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		PropagateRequestCancellation: true,
		DisableLocalhostProtection:   true, // Handler enforces the configured access scope and validates Origin.
	})
	return s
}

// QueryAudit 查询持久化的 MCP 调用审计记录。
func (s *Service) QueryAudit(filter AuditFilter) []AuditEntry {
	return s.audit.Query(filter)
}

func (s *Service) recordCompletedTransient(result *executor.TaskResult) {
	status := "failed"
	if result.Success {
		status = "completed"
	}
	s.transientMu.Lock()
	defer s.transientMu.Unlock()
	s.completedTransient = append(s.completedTransient, commandResult{TaskResult: *result, Status: status})
	for len(s.completedTransient) > s.maxTransientHistory {
		s.broadcaster.DeleteTaskHistory(s.completedTransient[0].TaskID)
		s.completedTransient = slices.Delete(s.completedTransient, 0, 1)
	}
}

func (s *Service) commandStatus() ([]string, []commandResult) {
	active := s.engine.ActiveTransientIDs()
	s.transientMu.Lock()
	recent := slices.Clone(s.completedTransient)
	s.transientMu.Unlock()
	// 先发布结果，再移出运行列表。读取跨过这两个操作时，以最终结果为准。
	active = slices.DeleteFunc(active, func(id string) bool {
		return slices.ContainsFunc(recent, func(result commandResult) bool { return result.TaskID == id })
	})
	return active, recent
}

// Handler 返回挂载于 /mcp 的独立访问控制与令牌鉴权处理器。
func (s *Service) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := s.cfgMgr.GetMCP()
		if !cfg.Enabled {
			writeMCPError(w, http.StatusNotFound, "MCP 服务未开启")
			return
		}

		if origins := r.Header.Values("Origin"); len(origins) > 0 {
			u, err := url.Parse(origins[0])
			if len(origins) != 1 || err != nil || !matchesMCPOrigin(u, r.Host) {
				s.recordAuthFailure(r, cfg, "跨站请求被拒绝")
				writeMCPError(w, http.StatusForbidden, "跨站请求被拒绝")
				return
			}
		}

		if !allowsMCPAccess(r, cfg.AccessScope) {
			s.recordAuthFailure(r, cfg, "请求超出 MCP 访问范围")
			writeMCPError(w, http.StatusForbidden, "请求超出 MCP 访问范围")
			return
		}

		token := bearerToken(r)
		if !config.VerifyMCPToken(cfg.TokenHash, token) {
			s.recordAuthFailure(r, cfg, "MCP 访问令牌缺失或无效")
			w.Header().Set("WWW-Authenticate", `Bearer realm="autonexus-mcp"`)
			writeMCPError(w, http.StatusUnauthorized, "MCP 访问令牌无效或缺失")
			return
		}

		meta := requestMeta{
			DeviceName: EffectiveDeviceName(cfg),
			RemoteAddr: r.RemoteAddr,
			Config:     cfg,
		}
		ctx := context.WithValue(r.Context(), metaContextKey{}, meta)
		s.httpHandler.ServeHTTP(w, r.WithContext(ctx))
	})
}

func matchesMCPOrigin(origin *url.URL, host string) bool {
	if origin.Hostname() == "" || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" {
		return false
	}
	switch origin.Scheme {
	case "http":
		return strings.EqualFold(strings.TrimSuffix(origin.Host, ":80"), strings.TrimSuffix(host, ":80"))
	case "https":
		return strings.EqualFold(strings.TrimSuffix(origin.Host, ":443"), strings.TrimSuffix(host, ":443"))
	default:
		return false
	}
}

func (s *Service) serverForRequest(r *http.Request) *mcp.Server {
	meta, _ := r.Context().Value(metaContextKey{}).(requestMeta)
	rank := PermissionRank(meta.Config.PermissionLevel)

	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "autonexus",
		Version: "1.0.0",
	}, nil)

	if rank >= 0 {
		s.registerReadOnlyTools(srv)
	}
	if rank >= 1 {
		s.registerWriteTools(srv)
	}
	if rank >= 2 {
		s.registerExecutionTools(srv)
	}
	if rank >= 3 {
		s.registerExecRun(srv)
	}
	return srv
}

func (s *Service) recordAuthFailure(r *http.Request, cfg config.MCPConfig, reason string) {
	s.audit.Record(AuditEntry{
		DeviceName:      EffectiveDeviceName(cfg),
		RemoteAddr:      r.RemoteAddr,
		PermissionLevel: cfg.PermissionLevel,
		Tool:            "_auth",
		Action:          "auth",
		Decision:        "auth_failed",
		DenyReason:      reason,
		Success:         false,
		Error:           reason,
	})
}

func addAuditedTool[In, Out any](
	s *Service,
	srv *mcp.Server,
	name string,
	desc string,
	fn func(ctx context.Context, meta requestMeta, cfg config.MCPConfig, in In, aud *AuditEntry) (Out, error),
) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        name,
		Description: desc,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		var zero Out
		start := time.Now()
		meta, _ := ctx.Value(metaContextKey{}).(requestMeta)
		cfg := meta.Config

		aud := AuditEntry{
			DeviceName:      meta.DeviceName,
			RemoteAddr:      meta.RemoteAddr,
			PermissionLevel: cfg.PermissionLevel,
			Tool:            name,
			Decision:        "allowed",
		}

		out, err := fn(ctx, meta, cfg, in, &aud)
		aud.DurationMs = time.Since(start).Milliseconds()
		if err != nil {
			aud.Success = false
			aud.Error = err.Error()
			if errors.Is(err, errToolDenied) {
				aud.Decision = "denied"
				aud.DenyReason = err.Error()
			}
			s.audit.Record(aud)
			var sErr structuredToolError
			if errors.As(err, &sErr) {
				return &mcp.CallToolResult{IsError: true}, out, nil
			}
			return nil, zero, err
		}

		aud.Success = true
		s.audit.Record(aud)
		return nil, out, nil
	})
}

func bearerToken(r *http.Request) string {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(h) < len("Bearer ") || !strings.EqualFold(h[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(h[7:])
}

func writeMCPError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
