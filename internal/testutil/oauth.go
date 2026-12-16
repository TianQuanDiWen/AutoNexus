package testutil

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

type OAuthClient struct {
	Issuer, ID, Redirect, Verifier string
}
type OAuthTokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Scope   string `json:"scope"`
}

func OAuthRequest(h http.Handler, method, target, body, contentType string, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:50000"
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}
func Register(t *testing.T, h http.Handler, issuer string) OAuthClient {
	t.Helper()
	redirect := "http://127.0.0.1:9876/callback"
	rec := OAuthRequest(h, "POST", issuer+"/oauth/register", `{"redirect_uris":["`+redirect+`"],"token_endpoint_auth_method":"none"}`, "application/json", nil)
	var data struct {
		ID string `json:"client_id"`
	}
	if rec.Code != 201 || json.Unmarshal(rec.Body.Bytes(), &data) != nil || data.ID == "" {
		t.Fatalf("registration HTTP %d", rec.Code)
	}
	return OAuthClient{Issuer: issuer, ID: data.ID, Redirect: redirect, Verifier: strings.Repeat("x", 43)}
}
func (c OAuthClient) AuthParams() url.Values {
	hash := sha256.Sum256([]byte(c.Verifier))
	return url.Values{"client_id": {c.ID}, "redirect_uri": {c.Redirect}, "response_type": {"code"}, "code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(hash[:])}, "state": {"state+&=测试"}, "resource": {c.Issuer + "/mcp"}, "scope": {"offline_access mcp"}}
}
func (c OAuthClient) Begin(t *testing.T, h http.Handler) (string, *http.Cookie) {
	t.Helper()
	rec := OAuthRequest(h, "GET", c.Issuer+"/oauth/authorize?"+c.AuthParams().Encode(), "", "", nil)
	m := regexp.MustCompile("name=\"request\" value=\"([^\"]+)\"").FindStringSubmatch(rec.Body.String())
	cookies := rec.Result().Cookies()
	if rec.Code != 200 || len(m) != 2 || len(cookies) != 1 {
		t.Fatalf("authorize GET HTTP %d", rec.Code)
	}
	return m[1], cookies[0]
}
func (c OAuthClient) Approve(t *testing.T, h http.Handler, password, ticket string, cookie *http.Cookie) string {
	t.Helper()
	rec := OAuthRequest(h, "POST", c.Issuer+"/oauth/authorize", url.Values{"request": {ticket}, "password": {password}}.Encode(), "application/x-www-form-urlencoded", cookie)
	loc, err := url.Parse(rec.Header().Get("Location"))
	if rec.Code != 303 || err != nil || loc.Query().Get("state") != "state+&=测试" || loc.Query().Get("code") == "" {
		t.Fatalf("authorize POST HTTP %d", rec.Code)
	}
	return loc.Query().Get("code")
}
func (c OAuthClient) CodeParams(code string) url.Values {
	return url.Values{"grant_type": {"authorization_code"}, "client_id": {c.ID}, "redirect_uri": {c.Redirect}, "code": {code}, "code_verifier": {c.Verifier}, "resource": {c.Issuer + "/mcp"}}
}
func (c OAuthClient) RefreshParams(refresh string) url.Values {
	return url.Values{"grant_type": {"refresh_token"}, "client_id": {c.ID}, "refresh_token": {refresh}, "resource": {c.Issuer + "/mcp"}}
}
func (c OAuthClient) Exchange(h http.Handler, v url.Values) *httptest.ResponseRecorder {
	return OAuthRequest(h, "POST", c.Issuer+"/oauth/token", v.Encode(), "application/x-www-form-urlencoded", nil)
}
func Tokens(t *testing.T, rec *httptest.ResponseRecorder) OAuthTokens {
	t.Helper()
	var result OAuthTokens
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Access == "" || result.Refresh == "" || result.Scope != "mcp offline_access" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("token exchange HTTP %d", rec.Code)
	}
	return result
}
func Authorize(t *testing.T, h http.Handler, issuer, password string) (OAuthClient, OAuthTokens) {
	t.Helper()
	c := Register(t, h, issuer)
	ticket, cookie := c.Begin(t, h)
	code := c.Approve(t, h, password, ticket, cookie)
	return c, Tokens(t, c.Exchange(h, c.CodeParams(code)))
}

// BlockConfigSave 模拟实际保存失败；Unix rename 不受目标文件只读位限制。
func BlockConfigSave(t *testing.T, path string) func() {
	t.Helper()
	var restore func() error
	if runtime.GOOS == "windows" {
		if err := os.Chmod(path, 0444); err != nil {
			t.Fatal(err)
		}
		restore = func() error { return os.Chmod(path, 0600) }
	} else {
		tmp := path + ".oauth-new"
		if err := os.MkdirAll(filepath.Join(tmp, "block"), 0700); err != nil {
			t.Fatal(err)
		}
		restore = func() error { return os.RemoveAll(tmp) }
	}
	done := func() {
		if err := restore(); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(done)
	return done
}
