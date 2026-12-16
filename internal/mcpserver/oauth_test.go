package mcpserver

import (
	"autonexus/internal/config"
	"autonexus/internal/testutil"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestOAuthSessionRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test-config.json")
	mgr, err := config.NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	fixturePassword, err := mgr.UpdateMCP(config.MCPUpdateInput{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	audit := NewAuditLogger(filepath.Join(filepath.Dir(path), "test-audit.jsonl"))
	restart := func() *Service {
		t.Helper()
		mgr, err = config.NewManager(path)
		if err != nil {
			t.Fatal(err)
		}
		return NewService(mgr, nil, nil, audit, 18080)
	}
	svc := NewService(mgr, nil, nil, audit, 18080)
	h := svc.Handler()
	check := func(rec *httptest.ResponseRecorder, want int) {
		t.Helper()
		if rec.Code != want {
			t.Fatalf("HTTP %d want %d", rec.Code, want)
		}
	}
	call := func(value string, want int) {
		t.Helper()
		rec, _ := callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", value, "tools/list", map[string]any{})
		check(rec, want)
	}
	client, first := testutil.Authorize(t, h, svc.localIssuer, fixturePassword)
	call(first.Access, 200)
	call(fixturePassword, 401)
	call(first.Refresh, 401)
	req := httptest.NewRequest("POST", svc.localIssuer+"/mcp", nil)
	req.RemoteAddr = "127.0.0.1:50000"
	req.Header.Add("Authorization", "Bearer "+first.Access)
	req.Header.Add("Authorization", "Bearer "+fixturePassword)
	duplicate := httptest.NewRecorder()
	h.ServeHTTP(duplicate, req)
	check(duplicate, 401)
	if !strings.Contains(duplicate.Header().Get("WWW-Authenticate"), svc.localIssuer+resourceMetadataPath+"/mcp") {
		t.Fatal("duplicate header missing discovery challenge")
	}
	svc = restart()
	h = svc.Handler()
	call(first.Access, 200)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	restore := testutil.BlockConfigSave(t, path)
	check(client.Exchange(h, client.RefreshParams(first.Refresh)), 503)
	restore()
	after, err := os.ReadFile(path)
	if err != nil || string(before) != string(after) {
		t.Fatal("failed refresh changed disk config")
	}
	if mgr.GetMCP().OAuthSessions[0].Gen != 1 {
		t.Fatal("failed refresh changed in-memory generation")
	}
	svc = restart()
	h = svc.Handler()
	call(first.Access, 200)
	next := testutil.Tokens(t, client.Exchange(h, client.RefreshParams(first.Refresh)))
	if next.Refresh == first.Refresh {
		t.Fatal("refresh was not rotated")
	}
	svc = restart()
	h = svc.Handler()
	call(next.Access, 200)
	check(client.Exchange(h, client.RefreshParams(first.Refresh)), 400)
	call(first.Access, 401)
	call(next.Access, 401)
	svc = restart()
	h = svc.Handler()
	check(client.Exchange(h, client.RefreshParams(next.Refresh)), 400)
	call(next.Access, 401)
	client, first = testutil.Authorize(t, h, svc.localIssuer, fixturePassword)
	replies := make(chan *httptest.ResponseRecorder, 2)
	for i := 0; i < 2; i++ {
		go func() { replies <- client.Exchange(h, client.RefreshParams(first.Refresh)) }()
	}
	good, bad := 0, 0
	for i := 0; i < 2; i++ {
		r := <-replies
		switch r.Code {
		case 200:
			good++
			next = testutil.Tokens(t, r)
		case 400:
			bad++
		default:
			t.Fatalf("unexpected status %d", r.Code)
		}
	}
	if good != 1 || bad != 1 {
		t.Fatal("refresh must be atomic")
	}
	call(next.Access, 401)
}

func TestOAuthAuthorizationValidation(t *testing.T) {
	dir := t.TempDir()
	mgr, err := config.NewManager(filepath.Join(dir, "test-config.json"))
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := mgr.UpdateMCP(config.MCPUpdateInput{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(mgr, nil, nil, NewAuditLogger(filepath.Join(dir, "audit.jsonl")), 18080)
	h := svc.Handler()
	issuer := svc.localIssuer
	check := func(rec *httptest.ResponseRecorder, want int) {
		t.Helper()
		if rec.Code != want {
			t.Fatalf("HTTP %d want %d", rec.Code, want)
		}
	}
	for _, ep := range []string{resourceMetadataPath, resourceMetadataPath + "/mcp", "/.well-known/oauth-authorization-server"} {
		r := testutil.OAuthRequest(h, "GET", issuer+ep, "", "", nil)
		check(r, 200)
		var metadata struct {
			Scopes []string `json:"scopes_supported"`
		}
		if !strings.Contains(r.Body.String(), issuer) || json.Unmarshal(r.Body.Bytes(), &metadata) != nil ||
			strings.Join(metadata.Scopes, " ") != oauthGrantScope {
			t.Fatal("metadata missing canonical origin or grant scope")
		}
		preflight := testutil.OAuthRequest(h, "OPTIONS", issuer+ep, "", "", nil)
		check(preflight, 204)
		if preflight.Header().Get("Access-Control-Allow-Origin") != "*" ||
			preflight.Header().Get("Access-Control-Allow-Methods") != "GET, OPTIONS" ||
			preflight.Header().Get("Access-Control-Allow-Headers") != "Content-Type" {
			t.Fatal("metadata preflight headers")
		}
	}
	for _, ep := range []string{"/oauth/authorize", "/oauth/token"} {
		preflight := testutil.OAuthRequest(h, "OPTIONS", issuer+ep, "", "", nil)
		check(preflight, 405)
		if preflight.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatal("sensitive endpoint exposed CORS")
		}
	}
	r := testutil.OAuthRequest(h, "POST", issuer+"/mcp", "", "", nil)
	check(r, 401)
	if !strings.Contains(r.Header().Get("WWW-Authenticate"), issuer+resourceMetadataPath+"/mcp") {
		t.Fatal("missing metadata challenge")
	}
	check(testutil.OAuthRequest(h, "POST", issuer+"/oauth/register", `{"redirect_uris":["http://outside.invalid/callback"],"token_endpoint_auth_method":"none"}`, "application/json", nil), 400)
	// 真实授权 GET 中，客户端控制的回调文本必须转义且 CSP 不变。
	redirect := `https://example.invalid/callback?x="><img src=x onerror=alert(1)>&z=1`
	redirects := []string{redirect}
	for i := 0; i < 15; i++ {
		redirects = append(redirects, "https://example.invalid/callback?index="+strconv.Itoa(i))
	}
	body, _ := json.Marshal(map[string]any{"redirect_uris": redirects})
	reg := testutil.OAuthRequest(h, "POST", issuer+"/oauth/register", string(body), "application/json", nil)
	check(reg, 201)
	body, _ = json.Marshal(map[string]any{"redirect_uris": append(redirects, "https://example.invalid/extra")})
	check(testutil.OAuthRequest(h, "POST", issuer+"/oauth/register", string(body), "application/json", nil), 400)
	var registered struct {
		ID string `json:"client_id"`
	}
	if json.Unmarshal(reg.Body.Bytes(), &registered) != nil {
		t.Fatal("invalid registration")
	}
	escapedClient := testutil.OAuthClient{Issuer: issuer, ID: registered.ID, Redirect: redirect, Verifier: strings.Repeat("x", 43)}
	legacyScope := escapedClient.AuthParams()
	legacyScope.Set("scope", "mcp")
	page := testutil.OAuthRequest(h, "GET", issuer+"/oauth/authorize?"+legacyScope.Encode(), "", "", nil)
	check(page, 200)
	if page.Header().Get("Referrer-Policy") != "same-origin" || strings.Contains(page.Header().Get("Content-Security-Policy"), "form-action") {
		t.Fatal("browser authorization policy")
	}
	cookies := page.Result().Cookies()
	if len(cookies) != 1 || cookies[0].SameSite != http.SameSiteLaxMode || !cookies[0].HttpOnly || cookies[0].Path != "/oauth/authorize" || cookies[0].MaxAge != 300 {
		t.Fatal("CSRF cookie attributes")
	}
	if !strings.Contains(page.Body.String(), html.EscapeString(redirect)) || strings.Contains(page.Body.String(), "<img src=x") ||
		!strings.Contains(page.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") || !strings.Contains(page.Body.String(), "width:100%;") || !strings.Contains(page.Body.String(), oauthGrantScope) {
		t.Fatal("authorization page escaping or CSP changed")
	}
	c := testutil.Register(t, h, issuer)
	resources := []string{"", issuer, issuer + "/", issuer + "/mcp", issuer + "/mcp/"}
	invalidResources := []string{"https://outside.invalid/mcp", issuer + "/other", issuer + "/mcp?x=1", issuer + "/mcp#x", issuer + "/mcpx", "http://127.0.0.1:18081/mcp", "https://127.0.0.1:18080/mcp"}
	for _, resource := range resources {
		v := c.AuthParams()
		v.Set("resource", resource)
		check(testutil.OAuthRequest(h, "GET", issuer+"/oauth/authorize?"+v.Encode(), "", "", nil), 200)
	}
	for _, resource := range invalidResources {
		v := c.AuthParams()
		v.Set("resource", resource)
		check(testutil.OAuthRequest(h, "GET", issuer+"/oauth/authorize?"+v.Encode(), "", "", nil), 400)
	}
	for _, bad := range []struct{ k, v string }{{"redirect_uri", "https://outside.invalid/callback"}, {"resource", "https://outside.invalid/mcp"}, {"code_challenge_method", "plain"}, {"scope", "other"}, {"scope", "offline_access"}} {
		v := c.AuthParams()
		v.Set(bad.k, bad.v)
		r := testutil.OAuthRequest(h, "GET", issuer+"/oauth/authorize?"+v.Encode(), "", "", nil)
		check(r, 400)
		if r.Header().Get("Location") != "" {
			t.Fatal("invalid request redirected")
		}
	}
	ticket, cookie := c.Begin(t, h)
	submit := func(p string, ck *http.Cookie, origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", issuer+"/oauth/authorize", strings.NewReader(url.Values{"request": {ticket}, "password": {p}}.Encode()))
		req.RemoteAddr = "127.0.0.1:50000"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", origin)
		if ck != nil {
			req.AddCookie(ck)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	check(submit(fixture, nil, issuer), 400)
	check(submit(fixture, cookie, "null"), 400)
	check(submit(fixture, cookie, "https://outside.invalid"), 400)
	retry := submit("wrong-test-value", cookie, issuer)
	check(retry, 401)
	if !strings.Contains(retry.Body.String(), "密码错误") || !strings.Contains(retry.Body.String(), ticket) || retry.Header().Get("Set-Cookie") != "" || retry.Header().Get("Referrer-Policy") != "same-origin" {
		t.Fatal("retry must retain original ticket and cookie TTL")
	}
	approved := submit(fixture, cookie, issuer)
	check(approved, 303)
	clear := approved.Result().Cookies()
	if len(clear) != 1 || clear[0].MaxAge >= 0 || clear[0].SameSite != http.SameSiteLaxMode || !clear[0].HttpOnly || clear[0].Path != cookie.Path {
		t.Fatal("CSRF clear attributes")
	}
	loc, err := url.Parse(approved.Header().Get("Location"))
	if err != nil || loc.Query().Get("state") != "state+&=测试" || loc.Query().Get("code") == "" {
		t.Fatal("invalid callback")
	}
	code := loc.Query().Get("code")
	for _, bad := range []struct{ k, v string }{{"code_verifier", strings.Repeat("y", 43)}, {"redirect_uri", "http://127.0.0.1:9877/callback"}, {"resource", "https://outside.invalid/mcp"}} {
		v := c.CodeParams(code)
		v.Set(bad.k, bad.v)
		check(c.Exchange(h, v), 400)
	}
	r, _ = callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", code, "tools/list", map[string]any{})
	check(r, 401)
	for _, resource := range invalidResources {
		v := c.CodeParams(code)
		v.Set("resource", resource)
		check(c.Exchange(h, v), 400)
	}
	codeParams := c.CodeParams(code)
	codeParams.Set("resource", issuer+"/")
	pair := testutil.Tokens(t, c.Exchange(h, codeParams))
	check(c.Exchange(h, c.CodeParams(code)), 400)
	for _, resource := range resources {
		v := c.RefreshParams(pair.Refresh)
		v.Set("resource", resource)
		pair = testutil.Tokens(t, c.Exchange(h, v))
	}
	for _, invalidScope := range []string{"offline_access", "mcp unknown"} {
		v := c.RefreshParams(pair.Refresh)
		v.Set("scope", invalidScope)
		check(c.Exchange(h, v), 400)
	}
	cfg := mgr.GetMCP()
	var claim oauthToken
	if !readOAuth(cfg.OAuthKey, "access", pair.Access, &claim) {
		t.Fatal("test token parse")
	}
	claim.Expires = time.Now().Add(-time.Second).Unix()
	if _, err = svc.verifyAccess(cfg, issuer, signedOAuth(cfg.OAuthKey, "access", claim)); err == nil {
		t.Fatal("expired token accepted")
	}
	ticket, cookie = c.Begin(t, h)
	code = c.Approve(t, h, fixture, ticket, cookie)
	pending := svc.oauth.codes[code]
	pending.Expires = time.Now().Add(-time.Second).Unix()
	svc.oauth.codes[code] = pending
	check(c.Exchange(h, c.CodeParams(code)), 400)

}

// 重置密码、撤销和规范地址变更必须使原授权及待兑换授权码失效。
func TestOAuthAuthorizationInvalidation(t *testing.T) {
	dir := t.TempDir()
	mgr, err := config.NewManager(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	password, err := mgr.UpdateMCP(config.MCPUpdateInput{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(mgr, nil, nil, NewAuditLogger(filepath.Join(dir, "audit.jsonl")), 18080)
	h := svc.Handler()
	c, pair := testutil.Authorize(t, h, svc.localIssuer, password)
	ticket, cookie := c.Begin(t, h)
	code := c.Approve(t, h, password, ticket, cookie)
	oldKey := mgr.GetMCP().OAuthKey
	nextPassword, err := mgr.RotateMCPPassword()
	if err != nil {
		t.Fatal(err)
	}
	if cfg := mgr.GetMCP(); cfg.OAuthKey == oldKey || len(cfg.OAuthSessions) != 0 {
		t.Fatal("rotation did not clear sessions and key")
	}
	if _, err = svc.verifyAccess(mgr.GetMCP(), svc.localIssuer, pair.Access); err == nil {
		t.Fatal("old access accepted")
	}
	if c.Exchange(h, c.CodeParams(code)).Code != 400 || c.Exchange(h, c.RefreshParams(pair.Refresh)).Code != 400 {
		t.Fatal("old grant accepted")
	}
	c, pair = testutil.Authorize(t, h, svc.localIssuer, nextPassword)
	addr := "https://mcp.example.invalid"
	if _, err = mgr.UpdateMCP(config.MCPUpdateInput{Enabled: true, PublicURL: &addr}); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.verifyAccess(mgr.GetMCP(), svc.localIssuer, pair.Access); err == nil {
		t.Fatal("old resource accepted")
	}
	if err = mgr.RevokeMCPPassword(); err != nil {
		t.Fatal(err)
	}
	if len(mgr.GetMCP().OAuthSessions) != 0 {
		t.Fatal("revoke incomplete")
	}
}

func TestOAuthConcreteOrigins(t *testing.T) {
	dir := t.TempDir()
	mgr, err := config.NewManager(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(mgr, nil, nil, NewAuditLogger(filepath.Join(dir, "audit.jsonl")), 18080)
	h := svc.Handler()
	setRule := func(rule string) string {
		t.Helper()
		password, err := mgr.UpdateMCP(config.MCPUpdateInput{Enabled: true, PublicURL: &rule})
		if err != nil {
			t.Fatal(err)
		}
		return password
	}
	password := setRule("")
	for _, tc := range []struct{ rule, target, peer, forwarded, want string }{
		{"", "http://127.0.0.1:18080", "127.0.0.1:50000", "", "http://127.0.0.1:18080"},
		{"", "http://localhost:18080", "127.0.0.1:50000", "", "http://localhost:18080"},
		{"", "http://[::1]:18080", "[::1]:50000", "", "http://[::1]:18080"},
		{"", "http://127.0.0.1:8443", "127.0.0.1:50000", "", ""},
		{"", "http://127.0.0.1:18080", "192.168.3.9:50000", "", ""},
		{"", "https://a.example.invalid", "127.0.0.1:50000", "", ""},
		{"a.example.invalid", "https://a.example.invalid:443", "203.0.113.10:50000", "", "https://a.example.invalid"},
		{"a.example.invalid", "https://a.example.invalid:8443", "203.0.113.10:50000", "", "https://a.example.invalid:8443"},
		{"a.example.invalid", "https://b.example.invalid", "127.0.0.1:50000", "", ""},
		{"a.example.invalid", "http://a.example.invalid", "192.168.3.9:50000", "", ""},
		{"a.example.invalid", "http://a.example.invalid", "192.168.3.9:50000", "https", "https://a.example.invalid"},
		{"a.example.invalid", "http://a.example.invalid", "203.0.113.10:50000", "https", ""},
		{"a.example.invalid", "http://127.0.0.1:18080", "127.0.0.1:50000", "", ""},
		{"*.example.invalid", "https://a.example.invalid", "127.0.0.1:50000", "", "https://a.example.invalid"},
		{"*.example.invalid", "https://a.b.example.invalid:8443", "127.0.0.1:50000", "", "https://a.b.example.invalid:8443"},
		{"*.example.invalid", "https://example.invalid", "127.0.0.1:50000", "", ""},
		{"*.example.invalid", "https://a.notexample.invalid", "127.0.0.1:50000", "", ""},
		{"*.example.invalid", "https://a.example.invalid.evil.invalid", "127.0.0.1:50000", "", ""},
		{"*.example.invalid:8443", "https://a.example.invalid:8443", "127.0.0.1:50000", "", "https://a.example.invalid:8443"},
		{"*.example.invalid:8443", "https://a.example.invalid", "127.0.0.1:50000", "", ""},
		{"a.example.invalid:8443", "https://a.example.invalid:443", "127.0.0.1:50000", "", ""},
	} {
		setRule(tc.rule)
		req := httptest.NewRequest("GET", tc.target+resourceMetadataPath+"/mcp", nil)
		req.RemoteAddr = tc.peer
		req.Header.Set("X-Forwarded-Host", "a.example.invalid")
		if tc.forwarded != "" {
			req.Header.Set("X-Forwarded-Proto", tc.forwarded)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if tc.want == "" {
			if rec.Code != 403 {
				t.Fatalf("%s %s: HTTP %d want 403", tc.rule, tc.target, rec.Code)
			}
			continue
		}
		var meta struct {
			Resource             string   `json:"resource"`
			AuthorizationServers []string `json:"authorization_servers"`
		}
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &meta) != nil || meta.Resource != tc.want+"/mcp" || len(meta.AuthorizationServers) != 1 || meta.AuthorizationServers[0] != tc.want {
			t.Fatalf("wrong metadata for %s: HTTP %d", tc.target, rec.Code)
		}
	}
	setRule("*.example.invalid")
	const a = "https://a.example.invalid"
	c := testutil.Register(t, h, a)
	ticket, cookie := c.Begin(t, h)
	if !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode {
		t.Fatal("HTTPS CSRF cookie attributes")
	}
	code := c.Approve(t, h, password, ticket, cookie)
	for _, other := range []string{"https://b.example.invalid", "https://a.example.invalid:8443"} {
		b := c
		b.Issuer = other
		if r := testutil.OAuthRequest(h, "GET", other+"/oauth/authorize?"+b.AuthParams().Encode(), "", "", nil); r.Code != 400 {
			t.Fatal("cross-origin client accepted")
		}
		if r := testutil.OAuthRequest(h, "POST", other+"/oauth/authorize", url.Values{"request": {ticket}, "password": {password}}.Encode(), "application/x-www-form-urlencoded", cookie); r.Code != 400 {
			t.Fatal("cross-origin ticket accepted")
		}
		if b.Exchange(h, b.CodeParams(code)).Code != 400 {
			t.Fatal("cross-origin code accepted")
		}
	}
	pair := testutil.Tokens(t, c.Exchange(h, c.CodeParams(code)))
	refresh := c.RefreshParams(pair.Refresh)
	refresh.Set("scope", "offline_access mcp")
	pair = testutil.Tokens(t, c.Exchange(h, refresh))
	for _, other := range []string{"https://b.example.invalid", "https://a.example.invalid:8443"} {
		b := c
		b.Issuer = other
		if b.Exchange(h, b.RefreshParams(pair.Refresh)).Code != 400 {
			t.Fatal("cross-origin refresh accepted")
		}
		u, _ := url.Parse(other)
		rec, _ := callMCPRPC(t, h, "127.0.0.1:50000", u.Host, pair.Access, "tools/list", map[string]any{})
		if rec.Code != 401 {
			t.Fatal("cross-origin access accepted")
		}
		metadata := testutil.OAuthRequest(h, "GET", other+"/.well-known/oauth-authorization-server", "", "", nil)
		var authMetadata struct {
			Issuer        string `json:"issuer"`
			TokenEndpoint string `json:"token_endpoint"`
		}
		if metadata.Code != 200 || json.Unmarshal(metadata.Body.Bytes(), &authMetadata) != nil || authMetadata.Issuer != other || authMetadata.TokenEndpoint != other+"/oauth/token" {
			t.Fatal("wrong concrete authorization metadata")
		}
		// Each matched concrete endpoint can issue and refresh its own authorization.
		b, otherPair := testutil.Authorize(t, h, other, password)
		otherPair = testutil.Tokens(t, b.Exchange(h, b.RefreshParams(otherPair.Refresh)))
		rec, _ = callMCPRPC(t, h, "203.0.113.10:50000", u.Host, otherPair.Access, "tools/list", map[string]any{})
		if rec.Code != 200 {
			t.Fatal("concrete origin access denied")
		}
	}
	rec, _ := callMCPRPC(t, h, "127.0.0.1:50000", "a.example.invalid", pair.Access, "tools/list", map[string]any{})
	if rec.Code != 200 {
		t.Fatal("original access denied")
	}
}

func TestOAuthCapacityEviction(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	mgr, err := config.NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	password, err := mgr.UpdateMCP(config.MCPUpdateInput{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	audit := NewAuditLogger(filepath.Join(dir, "audit.jsonl"))
	svc := NewService(mgr, nil, nil, audit, 18080)
	h := svc.Handler()
	c, old := testutil.Authorize(t, h, svc.localIssuer, password)
	cfg := mgr.GetMCP()
	oldest := cfg.OAuthSessions[0]
	if err = mgr.CommitMCPOAuth(cfg.OAuthKey, cfg.PublicURL, func(all []config.OAuthSession) ([]config.OAuthSession, error) {
		fill := make([]config.OAuthSession, 0, maxOAuthSessions+1)
		for i := 1; i < maxOAuthSessions; i++ {
			fill = append(fill, config.OAuthSession{ID: strconv.Itoa(i), Client: "fixture", Gen: 1, Expires: oldest.Expires + int64(i)})
		}
		return append(fill, all[0], config.OAuthSession{ID: "expired", Expires: time.Now().Add(-time.Second).Unix()}), nil
	}); err != nil {
		t.Fatal(err)
	}
	before := mgr.GetMCP().OAuthSessions
	disk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ticket, cookie := c.Begin(t, h)
	code := c.Approve(t, h, password, ticket, cookie)
	restore := testutil.BlockConfigSave(t, path)
	failed := c.Exchange(h, c.CodeParams(code))
	restore()
	after, err := os.ReadFile(path)
	if failed.Code != 503 || err != nil || string(disk) != string(after) || !slices.Equal(before, mgr.GetMCP().OAuthSessions) {
		t.Fatal("capacity eviction persisted on failed save")
	}
	if _, err = svc.verifyAccess(mgr.GetMCP(), svc.localIssuer, old.Access); err != nil {
		t.Fatal("failed eviction revoked old access")
	}
	ticket, cookie = c.Begin(t, h)
	code = c.Approve(t, h, password, ticket, cookie)
	next := testutil.Tokens(t, c.Exchange(h, c.CodeParams(code)))
	mgr, err = config.NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	svc = NewService(mgr, nil, nil, audit, 18080)
	h = svc.Handler()
	remaining := mgr.GetMCP().OAuthSessions
	if len(remaining) != maxOAuthSessions || !slices.Equal(before[:maxOAuthSessions-1], remaining[:maxOAuthSessions-1]) || remaining[len(remaining)-1].ID == oldest.ID {
		t.Fatal("wrong eviction or survivor order")
	}
	if _, err = svc.verifyAccess(mgr.GetMCP(), svc.localIssuer, old.Access); err == nil || c.Exchange(h, c.RefreshParams(old.Refresh)).Code != 400 {
		t.Fatal("evicted credentials accepted")
	}
	if _, err = svc.verifyAccess(mgr.GetMCP(), svc.localIssuer, next.Access); err != nil {
		t.Fatal("new access invalid")
	}
	testutil.Tokens(t, c.Exchange(h, c.RefreshParams(next.Refresh)))
}
