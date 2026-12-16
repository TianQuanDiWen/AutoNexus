package mcpserver

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"autonexus/internal/config"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

const (
	oauthScope           = "mcp"
	oauthGrantScope      = "mcp offline_access"
	resourceMetadataPath = "/.well-known/oauth-protected-resource"
	accessLifetime       = time.Hour
	refreshLifetime      = 30 * 24 * time.Hour
	maxOAuthSessions     = 32
)

type oauthState struct {
	mu           sync.Mutex
	codes        map[string]authorizationCode
	failures     int
	blockedUntil time.Time
}

type registeredClient struct {
	Issuer    string
	ID        string
	Redirects []string
}

type authorizationRequest struct {
	Client, Redirect, Challenge, State, Resource string
	CSRF                                         string
	Expires                                      int64
}
type authorizationCode struct {
	Request authorizationRequest
	Key     string
	Expires int64
}

type oauthToken struct {
	Issuer, Session, Client string
	Gen                     uint64
	Expires                 int64
}

func signedOAuth(key, purpose string, value any) string {
	data, _ := json.Marshal(value)
	body := base64.RawURLEncoding.EncodeToString(data)
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(purpose + "\x00" + body))
	return body + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func readOAuth(key, purpose, token string, out any) bool {
	if len(key) != 64 || len(token) > 16384 {
		return false
	}
	body, signature, ok := strings.Cut(token, ".")
	if !ok {
		return false
	}
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(purpose + "\x00" + body))
	sig, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil || !hmac.Equal(sig, mac.Sum(nil)) {
		return false
	}
	data, err := base64.RawURLEncoding.DecodeString(body)
	return err == nil && json.Unmarshal(data, out) == nil
}

func clientDigest(id string) string {
	hash := sha256.Sum256([]byte(id))
	return hex.EncodeToString(hash[:])
}

func (s *Service) verifyAccess(cfg config.MCPConfig, issuer, token string) (*auth.TokenInfo, error) {
	var claim oauthToken
	now := time.Now().Unix()
	if !readOAuth(cfg.OAuthKey, "access", token, &claim) || claim.Issuer != issuer || claim.Expires <= now {
		return nil, auth.ErrInvalidToken
	}
	for _, session := range cfg.OAuthSessions {
		if session.ID == claim.Session && session.Client == claim.Client && session.Expires > now && claim.Gen > 0 && claim.Gen <= session.Gen {
			return &auth.TokenInfo{Scopes: []string{oauthScope}, Expiration: time.Unix(claim.Expires, 0), UserID: session.ID}, nil
		}
	}
	return nil, auth.ErrInvalidToken
}

// oauthIssuer 仅在实际 Host 符合规则且传输可信时返回具体身份，不信任转发 Host。
func (s *Service) oauthIssuer(r *http.Request, cfg config.MCPConfig) string {
	peer, ok := ParseClientIP(r)
	if cfg.PublicURL == "" {
		u, err := url.Parse("http://" + r.Host)
		if err != nil || u.Host != r.Host || u.User != nil || !ok || !peer.IsLoopback() || !IsLoopbackHost(r.Host) || r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
			return ""
		}
		port := 80
		if u.Port() != "" {
			port, err = strconv.Atoi(u.Port())
			if err != nil || port < 1 || port > 65535 {
				return ""
			}
		}
		local := "http://127.0.0.1"
		if port != 80 {
			local += ":" + strconv.Itoa(port)
		}
		if local != s.localIssuer || strings.HasSuffix(r.Host, ":") {
			return ""
		}
		host := strings.ToLower(u.Hostname())
		if port != 80 {
			host = net.JoinHostPort(host, strconv.Itoa(port))
		} else if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		return "http://" + host
	}
	// HTTPS 实际 Host 必须为具体域名，并符合已配置的根规则。
	if strings.ContainsAny(r.Host, "*/?#@") {
		return ""
	}
	issuer, err := config.NormalizeMCPPublicURL("https://" + r.Host)
	if err != nil {
		return ""
	}
	u, _ := url.Parse(issuer)
	rule, _ := url.Parse(cfg.PublicURL)
	domain := rule.Hostname()
	if suffix, wildcard := strings.CutPrefix(domain, "*."); wildcard {
		if !strings.HasSuffix(u.Hostname(), "."+suffix) {
			return ""
		}
	} else if u.Hostname() != domain {
		return ""
	}
	if rule.Port() != "" && rule.Port() != u.Port() {
		return ""
	}
	if r.TLS == nil && !(ok && (peer.IsLoopback() || isLANAddress(peer)) && len(r.Header.Values("X-Forwarded-Proto")) == 1 && r.Header.Get("X-Forwarded-Proto") == "https") {
		return ""
	}
	return issuer
}

// 固定授权包含 MCP 和自动续期；拒绝仅请求 offline_access 或未知权限。
func validOAuthScope(raw string) bool {
	if raw == "" {
		return true
	}
	fields := strings.Fields(raw)
	return slices.Contains(fields, oauthScope) && !slices.ContainsFunc(fields, func(v string) bool { return v != oauthScope && v != "offline_access" })
}

// 仅兼容当前具体身份的四种表示，内部统一为 issuer/mcp。
func validOAuthResource(issuer, resource string) bool {
	switch resource {
	case "", issuer, issuer + "/", issuer + "/mcp", issuer + "/mcp/":
		return true
	}
	return false
}

func oauthError(w http.ResponseWriter, status int, code string) {
	oauthJSON(w, status, map[string]string{"error": code})
}
func oauthJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Service) serveOAuth(w http.ResponseWriter, r *http.Request, cfg config.MCPConfig, issuer string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Referrer-Policy", "no-referrer")

	resource := issuer + "/mcp"
	switch r.URL.Path {
	case resourceMetadataPath, resourceMetadataPath + "/mcp":
		auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
			Resource: resource, AuthorizationServers: []string{issuer}, ScopesSupported: strings.Fields(oauthGrantScope), BearerMethodsSupported: []string{"header"}, ResourceName: "AutoNexus",
		}).ServeHTTP(w, r)
		return
	case "/.well-known/oauth-authorization-server":
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != "GET" {
			oauthError(w, 405, "invalid_request")
			return
		}
		oauthJSON(w, 200, map[string]any{
			"issuer": issuer, "authorization_endpoint": issuer + "/oauth/authorize", "token_endpoint": issuer + "/oauth/token", "registration_endpoint": issuer + "/oauth/register",
			"response_types_supported": []string{"code"}, "response_modes_supported": []string{"query"}, "grant_types_supported": []string{"authorization_code", "refresh_token"},
			"token_endpoint_auth_methods_supported": []string{"none"}, "code_challenge_methods_supported": []string{"S256"}, "scopes_supported": strings.Fields(oauthGrantScope),
		})
		return
	}
	if r.URL.Path != "/oauth/register" && r.URL.Path != "/oauth/authorize" && r.URL.Path != "/oauth/token" {
		http.NotFound(w, r)
		return
	}
	if r.Method != "POST" && !(r.URL.Path == "/oauth/authorize" && r.Method == "GET") {
		oauthError(w, 405, "invalid_request")
		return
	}
	if len(r.URL.RawQuery) > 16384 {
		oauthError(w, 400, "invalid_request")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32768)
	fresh, err := s.cfgMgr.EnsureMCPOAuth()
	if err != nil || fresh.PublicURL != cfg.PublicURL {
		oauthError(w, 503, "temporarily_unavailable")
		return
	}
	cfg = fresh
	switch r.URL.Path {
	case "/oauth/register":
		s.registerOAuth(w, r, cfg, issuer)
	case "/oauth/authorize":
		s.authorizeOAuth(w, r, cfg, issuer)
	case "/oauth/token":
		s.exchangeOAuth(w, r, cfg, issuer)
	}
}

func validRedirect(raw string) bool {
	if len(raw) > 1024 {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && u.Hostname() != "" && u.User == nil && u.Fragment == "" && u.Opaque == "" &&
		(u.Scheme == "https" || (u.Scheme == "http" && IsLoopbackHost(u.Host)))
}

func allowedRedirect(registered []string, candidate string) bool {
	if !validRedirect(candidate) {
		return false
	}
	for _, raw := range registered {
		if raw == candidate {
			return true
		}
		a, _ := url.Parse(raw)
		b, _ := url.Parse(candidate)
		// RFC 8252：回环重定向允许临时监听端口，其余部分必须完全匹配。
		if a.Scheme == "http" && b.Scheme == "http" && IsLoopbackHost(a.Host) && strings.EqualFold(a.Hostname(), b.Hostname()) &&
			a.EscapedPath() == b.EscapedPath() && a.RawQuery == b.RawQuery && a.ForceQuery == b.ForceQuery {
			return true
		}
	}
	return false
}

func (s *Service) registerOAuth(w http.ResponseWriter, r *http.Request, cfg config.MCPConfig, issuer string) {
	var in struct {
		Redirects     []string `json:"redirect_uris"`
		AuthMethod    string   `json:"token_endpoint_auth_method"`
		GrantTypes    []string `json:"grant_types"`
		ResponseTypes []string `json:"response_types"`
	}
	if json.NewDecoder(r.Body).Decode(&in) != nil || len(in.Redirects) == 0 || len(in.Redirects) > 16 ||
		(in.AuthMethod != "" && in.AuthMethod != "none") ||
		slices.ContainsFunc(in.Redirects, func(v string) bool { return !validRedirect(v) }) ||
		slices.ContainsFunc(in.GrantTypes, func(v string) bool { return v != "authorization_code" && v != "refresh_token" }) ||
		slices.ContainsFunc(in.ResponseTypes, func(v string) bool { return v != "code" }) {
		oauthError(w, 400, "invalid_client_metadata")
		return
	}
	id := signedOAuth(cfg.OAuthKey, "client", registeredClient{Issuer: issuer, ID: rand.Text(), Redirects: in.Redirects})
	if len(id) > 8192 {
		oauthError(w, 400, "invalid_client_metadata")
		return
	}
	oauthJSON(w, 201, map[string]any{"client_id": id, "redirect_uris": in.Redirects, "token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"}})
}

func (s *Service) client(cfg config.MCPConfig, issuer, id string) (registeredClient, bool) {
	var c registeredClient
	ok := readOAuth(cfg.OAuthKey, "client", id, &c) && c.Issuer == issuer
	return c, ok
}

func validPKCE(v string, min, max int) bool {
	if len(v) < min || len(v) > max {
		return false
	}
	for _, c := range v {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-._~", c)) {
			return false
		}
	}
	return true
}

func oneForm(r *http.Request) bool {
	if r.ParseForm() != nil {
		return false
	}
	for _, v := range r.Form {
		if len(v) != 1 {
			return false
		}
	}
	return true
}

const authorizePage = `<!doctype html><html lang="zh-CN"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>AutoNexus MCP 授权</title><style>:root{color-scheme:light dark}body{font:16px system-ui;margin:0;min-height:100vh;display:grid;place-items:center;background:light-dark(#f2f5fa,#111827);color:light-dark(#182235,#e5e7eb)}main{box-sizing:border-box;width:min(100%%,520px);margin:24px;padding:28px;border-radius:16px;background:light-dark(#fff,#1f2937);box-shadow:0 12px 36px #0002}h1{margin:0 0 20px;font-size:24px}p{overflow-wrap:anywhere;line-height:1.5}small{display:block;opacity:.85}input,button{box-sizing:border-box;width:100%%;padding:12px;margin-top:12px;border-radius:8px;font:inherit}input{border:1px solid light-dark(#b8c1d0,#667085)}button{border:0;background:#2563eb;color:white;cursor:pointer;font-weight:600}.error{color:light-dark(#b91c1c,#fca5a5)}</style><main><h1>AutoNexus MCP 授权</h1><p><small>实际服务地址</small>%s</p><p><small>客户端回调</small>%s</p><p>当前权限：<strong>%s</strong>。授权客户端将获得本机设置允许的 MCP 权限；L3 可执行宿主权限命令。授权包含 MCP 工具访问和自动续期（mcp offline_access）。仅授权你信任的客户端。</p>%s<form method="post" action="/oauth/authorize"><input type="hidden" name="request" value="%s"><label>MCP 授权密码（原 MCP Token）<input type="password" name="password" autocomplete="current-password" required></label><button>确认授权</button></form></main></html>`

func renderAuthorizePage(w http.ResponseWriter, a authorizationRequest, level, ticket string, failed bool) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
	message := ""
	if failed {
		w.WriteHeader(http.StatusUnauthorized)
		message = `<p class="error" role="alert">授权密码错误，请重试。</p>`
	}
	_, _ = fmt.Fprintf(w, authorizePage, html.EscapeString(a.Resource), html.EscapeString(a.Redirect), html.EscapeString(level), message, html.EscapeString(ticket))
}

func (s *Service) authorizeOAuth(w http.ResponseWriter, r *http.Request, cfg config.MCPConfig, issuer string) {

	if !oneForm(r) {
		oauthError(w, 400, "invalid_request")
		return
	}
	if r.Method == "GET" {
		v := r.Form
		a := authorizationRequest{Client: v.Get("client_id"), Redirect: v.Get("redirect_uri"), Challenge: v.Get("code_challenge"), State: v.Get("state"), Resource: v.Get("resource"), CSRF: rand.Text(), Expires: time.Now().Add(5 * time.Minute).Unix()}
		c, ok := s.client(cfg, issuer, a.Client)
		if !ok || !allowedRedirect(c.Redirects, a.Redirect) {
			oauthError(w, 400, "invalid_request")
			return
		}
		challenge, err := base64.RawURLEncoding.DecodeString(a.Challenge)
		if v.Get("response_type") != "code" || v.Get("code_challenge_method") != "S256" || len(a.Challenge) != 43 || err != nil || len(challenge) != 32 ||
			!validOAuthResource(issuer, a.Resource) || !validOAuthScope(v.Get("scope")) || len(a.State) > 1024 {
			oauthError(w, 400, "invalid_request")
			return
		}
		a.Resource = issuer + "/mcp"
		http.SetCookie(w, &http.Cookie{Name: "anx_oauth_csrf", Value: a.CSRF, Path: "/oauth/authorize", MaxAge: 300, HttpOnly: true, Secure: strings.HasPrefix(issuer, "https:"), SameSite: http.SameSiteLaxMode})
		renderAuthorizePage(w, a, cfg.PermissionLevel, signedOAuth(cfg.OAuthKey, "request", a), false)
		return
	}
	var a authorizationRequest
	cookie, err := r.Cookie("anx_oauth_csrf")
	origins := r.Header.Values("Origin")
	if err != nil || !readOAuth(cfg.OAuthKey, "request", r.PostForm.Get("request"), &a) || a.Expires <= time.Now().Unix() ||
		a.Resource != issuer+"/mcp" || !hmac.Equal([]byte(cookie.Value), []byte(a.CSRF)) ||
		(len(origins) > 0 && (len(origins) != 1 || origins[0] != issuer)) {
		oauthError(w, 400, "invalid_request")
		return
	}
	s.oauth.mu.Lock()
	defer s.oauth.mu.Unlock()
	now := time.Now()
	if now.Before(s.oauth.blockedUntil) {
		oauthError(w, 429, "temporarily_unavailable")
		return
	}
	if !config.VerifyMCPPassword(cfg.TokenHash, r.PostForm.Get("password")) {
		s.oauth.failures++
		if s.oauth.failures >= 5 {
			s.oauth.blockedUntil = now.Add(30 * time.Second)
			s.oauth.failures = 0
		}
		s.recordAuthFailure(r, cfg, "OAuth 授权密码错误")
		renderAuthorizePage(w, a, cfg.PermissionLevel, r.PostForm.Get("request"), true)
		return
	}
	s.oauth.failures = 0
	for code, pending := range s.oauth.codes {
		if pending.Expires <= now.Unix() || pending.Key != cfg.OAuthKey {
			delete(s.oauth.codes, code)
		}
	}
	if len(s.oauth.codes) >= 128 {
		oauthError(w, 503, "temporarily_unavailable")
		return
	}
	code := rand.Text()
	s.oauth.codes[code] = authorizationCode{Request: a, Key: cfg.OAuthKey, Expires: now.Add(time.Minute).Unix()}
	http.SetCookie(w, &http.Cookie{Name: "anx_oauth_csrf", Path: "/oauth/authorize", MaxAge: -1, HttpOnly: true, Secure: strings.HasPrefix(issuer, "https:"), SameSite: http.SameSiteLaxMode})
	dest, _ := url.Parse(a.Redirect)
	q := dest.Query()
	q.Set("code", code)
	if a.State != "" {
		q.Set("state", a.State)
	}
	dest.RawQuery = q.Encode()
	http.Redirect(w, r, dest.String(), http.StatusSeeOther)
}

var errOAuthGrant = errors.New("invalid grant")

func (s *Service) exchangeOAuth(w http.ResponseWriter, r *http.Request, cfg config.MCPConfig, issuer string) {
	if !oneForm(r) || r.PostForm.Get("client_secret") != "" {
		oauthError(w, 400, "invalid_request")
		return
	}
	v := r.PostForm

	if _, ok := s.client(cfg, issuer, v.Get("client_id")); !ok {
		oauthError(w, 400, "invalid_client")
		return
	}
	if !validOAuthResource(issuer, v.Get("resource")) {
		oauthError(w, 400, "invalid_target")
		return
	}
	if !validOAuthScope(v.Get("scope")) {
		oauthError(w, 400, "invalid_scope")
		return
	}
	client := clientDigest(v.Get("client_id"))
	now := time.Now()
	var session config.OAuthSession
	replay := false
	switch v.Get("grant_type") {
	case "authorization_code":
		code := v.Get("code")
		verifier := v.Get("code_verifier")
		hash := sha256.Sum256([]byte(verifier))
		s.oauth.mu.Lock()
		a, ok := s.oauth.codes[code]
		if !ok || a.Expires <= now.Unix() || a.Key != cfg.OAuthKey || a.Request.Client != v.Get("client_id") || a.Request.Redirect != v.Get("redirect_uri") ||
			a.Request.Resource != issuer+"/mcp" || !validPKCE(verifier, 43, 128) || !hmac.Equal([]byte(base64.RawURLEncoding.EncodeToString(hash[:])), []byte(a.Request.Challenge)) {
			s.oauth.mu.Unlock()
			oauthError(w, 400, "invalid_grant")
			return
		}
		delete(s.oauth.codes, code)
		s.oauth.mu.Unlock()
		session = config.OAuthSession{ID: rand.Text(), Client: client, Gen: 1, Expires: now.Add(refreshLifetime).Unix()}
	case "refresh_token":
		var claim oauthToken
		if !readOAuth(cfg.OAuthKey, "refresh", v.Get("refresh_token"), &claim) || claim.Issuer != issuer || claim.Client != client || claim.Gen == 0 {
			oauthError(w, 400, "invalid_grant")
			return
		}
		session = config.OAuthSession{ID: claim.Session, Client: client, Gen: claim.Gen, Expires: claim.Expires}
	default:
		oauthError(w, 400, "unsupported_grant_type")
		return
	}
	err := s.cfgMgr.CommitMCPOAuth(cfg.OAuthKey, cfg.PublicURL, func(all []config.OAuthSession) ([]config.OAuthSession, error) {
		all = slices.DeleteFunc(all, func(x config.OAuthSession) bool { return x.Expires <= now.Unix() })
		if v.Get("grant_type") == "authorization_code" {
			if len(all) >= maxOAuthSessions {
				oldest := 0
				for i := 1; i < len(all); i++ {
					if all[i].Expires < all[oldest].Expires {
						oldest = i
					}
				}
				all = slices.Delete(all, oldest, oldest+1)
			}
			return append(all, session), nil
		}
		for i, current := range all {
			if current.ID != session.ID || current.Client != session.Client {
				continue
			}
			if session.Gen < current.Gen {
				replay = true
				return slices.Delete(all, i, i+1), nil
			}
			if session.Gen != current.Gen || session.Expires != current.Expires || session.Expires <= now.Unix() {
				break
			}
			session.Gen++
			session.Expires = now.Add(refreshLifetime).Unix()
			all[i] = session
			return all, nil
		}
		return nil, errOAuthGrant
	})
	if err != nil {
		if errors.Is(err, errOAuthGrant) || errors.Is(err, config.ErrOAuthChanged) {
			oauthError(w, 400, "invalid_grant")
		} else {
			oauthError(w, 503, "temporarily_unavailable")
		}
		return
	}
	if replay {
		s.recordAuthFailure(r, cfg, "OAuth 刷新令牌重放，授权会话已撤销")
		oauthError(w, 400, "invalid_grant")
		return
	}
	s.audit.Record(AuditEntry{DeviceName: EffectiveDeviceName(cfg), RemoteAddr: r.RemoteAddr, Tool: "_auth", Action: v.Get("grant_type"), Decision: "allowed", Target: client, Success: true})
	claim := oauthToken{Issuer: issuer, Session: session.ID, Client: session.Client, Gen: session.Gen, Expires: session.Expires}
	refresh := signedOAuth(cfg.OAuthKey, "refresh", claim)
	claim.Expires = now.Add(accessLifetime).Unix()
	oauthJSON(w, 200, map[string]any{"access_token": signedOAuth(cfg.OAuthKey, "access", claim), "refresh_token": refresh, "token_type": "Bearer", "expires_in": int(accessLifetime.Seconds()), "scope": oauthGrantScope})
}
