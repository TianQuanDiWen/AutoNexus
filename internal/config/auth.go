package config

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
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
