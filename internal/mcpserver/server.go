package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"autonexus/internal/config"
	"autonexus/internal/engine"
	"autonexus/internal/executor"
	"github.com/modelcontextprotocol/go-sdk/auth"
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
	localIssuer         string
	oauth               oauthState
	protectedRead       []string
	protectedWrite      []string
	transientMu         sync.Mutex
	completedTransient  []commandResult
	maxTransientHistory int
}

// NewService 创建 MCP 服务实例。
func NewService(cfgMgr *config.Manager, eng *engine.Engine, b *executor.Broadcaster, audit *AuditLogger, port int) *Service {
	if audit == nil {
		audit = NewAuditLogger("")
	}

	var protectedRead, protectedWrite []string
	if cfgPath := strings.TrimSpace(cfgMgr.FilePath()); cfgPath != "" {
		if abs, err := filepath.Abs(cfgPath); err == nil {
			protectedRead = append(protectedRead, abs, abs+".oauth-new")
			protectedWrite = append(protectedWrite, abs, abs+".oauth-new")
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

	localIssuer := "http://127.0.0.1"
	if port != 80 {
		localIssuer += ":" + fmt.Sprint(port)
	}
	s := &Service{
		cfgMgr:              cfgMgr,
		engine:              eng,
		broadcaster:         b,
		audit:               audit,
		protectedRead:       protectedRead,
		protectedWrite:      protectedWrite,
		maxTransientHistory: defaultMaxTransientHistory,
		localIssuer:         localIssuer,
		oauth:               oauthState{codes: make(map[string]authorizationCode)},
	}
	s.httpHandler = mcp.NewStreamableHTTPHandler(s.serverForRequest, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		PropagateRequestCancellation: true,
		DisableLocalhostProtection:   true, // Handler validates the concrete service origin.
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

		issuer := s.oauthIssuer(r, cfg)
		if issuer == "" {
			s.recordAuthFailure(r, cfg, "请求不符合 MCP 服务地址或传输规则")
			writeMCPError(w, http.StatusForbidden, "请求不符合 MCP 服务地址或传输规则")
			return
		}
		if r.URL.Path != "/mcp" {
			s.serveOAuth(w, r, cfg, issuer)
			return
		}
		if origins := r.Header.Values("Origin"); len(origins) > 0 && (len(origins) != 1 || origins[0] != issuer) {
			s.recordAuthFailure(r, cfg, "跨站请求被拒绝")
			writeMCPError(w, http.StatusForbidden, "跨站请求被拒绝")
			return
		} // SDK 只读取首个 Authorization 值，拒绝重复头以消除代理解析歧义。
		if len(r.Header.Values("Authorization")) > 1 {
			s.recordAuthFailure(r, cfg, "OAuth Authorization 请求头重复")
			w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer resource_metadata=%q, scope=%q", issuer+resourceMetadataPath+"/mcp", oauthScope))
			oauthError(w, http.StatusUnauthorized, "invalid_token")
			return
		}
		authenticated := false
		auth.RequireBearerToken(func(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
			return s.verifyAccess(cfg, issuer, token)
		}, &auth.RequireBearerTokenOptions{ResourceMetadataURL: issuer + resourceMetadataPath + "/mcp", Scopes: []string{oauthScope}})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authenticated = true
			meta := requestMeta{DeviceName: EffectiveDeviceName(cfg), RemoteAddr: r.RemoteAddr, Config: cfg}
			ctx := context.WithValue(r.Context(), metaContextKey{}, meta)
			s.httpHandler.ServeHTTP(w, r.WithContext(ctx))
		})).ServeHTTP(w, r)
		if !authenticated {
			s.recordAuthFailure(r, cfg, "OAuth 访问令牌缺失或无效")
		}
	})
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
	tool := &mcp.Tool{Name: name, Description: desc}
	switch name {
	case "host_info", "scheduler_status", "scheduler_get_logs", "fs_list", "fs_read", "fs_search":
		tool.Annotations = &mcp.ToolAnnotations{ReadOnlyHint: true}
	}
	mcp.AddTool(srv, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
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

func writeMCPError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
