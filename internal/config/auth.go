package config

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

const (
	authTokenPrefix     = "pbkdf2-sha256"
	authTokenIterations = 210000
	authTokenSaltBytes  = 16
	authTokenKeyBytes   = 32
)

// HashAuthToken 使用 PBKDF2-SHA256 与随机盐哈希访问密码；空串原样返回表示未设密码。
func HashAuthToken(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	salt := make([]byte, authTokenSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate auth salt failed: %w", err)
	}
	dk, err := pbkdf2.Key(sha256.New, plain, salt, authTokenIterations, authTokenKeyBytes)
	if err != nil {
		return "", fmt.Errorf("derive auth key failed: %w", err)
	}
	return fmt.Sprintf("%s$%d$%s$%s",
		authTokenPrefix,
		authTokenIterations,
		hex.EncodeToString(salt),
		hex.EncodeToString(dk),
	), nil
}

// parsePBKDF2Token 解析并校验 pbkdf2-sha256$<iter>$<salt-hex>$<dk-hex> 格式。
func parsePBKDF2Token(stored string) (iter int, salt, expectedDK []byte, ok bool) {
	parts := strings.Split(stored, "$")
	if len(parts) != 4 || parts[0] != authTokenPrefix {
		return 0, nil, nil, false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter <= 0 {
		return 0, nil, nil, false
	}
	salt, err = hex.DecodeString(parts[2])
	if err != nil || len(salt) == 0 {
		return 0, nil, nil, false
	}
	expectedDK, err = hex.DecodeString(parts[3])
	if err != nil || len(expectedDK) == 0 {
		return 0, nil, nil, false
	}
	return iter, salt, expectedDK, true
}

// IsHashedAuthToken 判断存储的凭据是否符合完整的 PBKDF2 哈希格式。
func IsHashedAuthToken(stored string) bool {
	_, _, _, ok := parsePBKDF2Token(stored)
	return ok
}

// VerifyAuthToken 校验候选密码是否与存储凭据匹配；支持 PBKDF2 哈希与旧版明文回退。
func VerifyAuthToken(stored, candidate string) bool {
	if stored == "" || candidate == "" {
		return false
	}
	iter, salt, expectedDK, ok := parsePBKDF2Token(stored)
	if !ok {
		return subtle.ConstantTimeCompare([]byte(candidate), []byte(stored)) == 1
	}
	dk, err := pbkdf2.Key(sha256.New, candidate, salt, iter, len(expectedDK))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(dk, expectedDK) == 1
}

const (
	mcpPasswordPrefix     = "anx_mcp_"
	mcpPasswordHashPrefix = "sha256$"
)

// GenerateMCPPassword 生成高熵 MCP 授权密码及其存储哈希，保留旧密码格式。
func GenerateMCPPassword() (plain, hash string, err error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", fmt.Errorf("generate mcp password failed: %w", err)
	}
	plain = mcpPasswordPrefix + hex.EncodeToString(raw)
	return plain, HashMCPPassword(plain), nil
}

// HashMCPPassword 对 MCP 授权密码做 SHA-256 哈希。
func HashMCPPassword(plain string) string {
	if plain == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(plain))
	return mcpPasswordHashPrefix + hex.EncodeToString(sum[:])
}

// VerifyMCPPassword 仅用于 OAuth 授权页校验密码，不作为 Bearer 验证。
func VerifyMCPPassword(storedHash, candidate string) bool {
	if storedHash == "" || candidate == "" || !strings.HasPrefix(storedHash, mcpPasswordHashPrefix) {
		return false
	}
	expected, err := hex.DecodeString(strings.TrimPrefix(storedHash, mcpPasswordHashPrefix))
	if err != nil || len(expected) != sha256.Size {
		return false
	}
	got := sha256.Sum256([]byte(candidate))
	return subtle.ConstantTimeCompare(got[:], expected) == 1
}

type OAuthSession struct {
	ID      string `json:"session_id"`
	Client  string `json:"client_id"`
	Gen     uint64 `json:"gen"`
	Expires int64  `json:"expires_at"`
}

var ErrOAuthChanged = errors.New("OAuth authorization changed")

// NormalizeMCPPublicURL 规范化唯一 HTTPS 接入规则；留空仅允许实际监听端口的回环 HTTP。
func NormalizeMCPPublicURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") || (u.Path != "" && u.Path != "/") {
		return "", errors.New("MCP 服务地址必须为 HTTPS 根域名或 *. 子域规则")
	}
	host := strings.ToLower(u.Hostname())
	domain := strings.TrimPrefix(host, "*.")
	if len(domain) > 253 || strings.ContainsAny(u.Host, "[]") || !strings.Contains(domain, ".") || strings.HasSuffix(u.Host, ":") {
		return "", errors.New("MCP 服务域名无效")
	}
	if _, err := netip.ParseAddr(domain); err == nil {
		return "", errors.New("MCP 服务地址必须使用域名")
	}
	for _, label := range strings.Split(domain, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", errors.New("MCP 服务域名无效")
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return "", errors.New("MCP 服务域名无效")
			}
		}
	}
	if rawPort := u.Port(); rawPort != "" {
		port, err := strconv.Atoi(rawPort)
		if err != nil || port < 1 || port > 65535 {
			return "", errors.New("MCP 服务地址端口无效")
		}
		if port != 443 {
			host += ":" + strconv.Itoa(port)
		}
	}
	return "https://" + host, nil
}

func newOAuthKey() string {
	var raw [32]byte
	rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}

// EnsureMCPOAuth 首次授权时生成独立随机密钥，成功落盘才对外使用。
func (m *Manager) EnsureMCPOAuth() (MCPConfig, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := &m.cfg.MCP
	if !c.Enabled || c.TokenHash == "" {
		return MCPConfig{}, ErrOAuthChanged
	}
	if c.OAuthKey == "" {
		c.OAuthKey = newOAuthKey()
		if err := m.saveLocked(); err != nil {
			c.OAuthKey = ""
			return MCPConfig{}, err
		}
	}
	return cloneMCPConfig(*c), nil
}

// CommitMCPOAuth 与密码重置、地址变更共享配置锁，禁止旧快照复活授权。
func (m *Manager) CommitMCPOAuth(key, address string, update func([]OAuthSession) ([]OAuthSession, error)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := &m.cfg.MCP
	if !c.Enabled || key == "" || c.OAuthKey != key || c.PublicURL != address {
		return ErrOAuthChanged
	}
	old := c.OAuthSessions
	next, err := update(slices.Clone(c.OAuthSessions))
	if err != nil {
		return err
	}
	c.OAuthSessions = next
	if err = m.saveLocked(); err != nil {
		c.OAuthSessions = old
	}
	return err
}
