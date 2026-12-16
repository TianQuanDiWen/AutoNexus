package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHashAndVerifyAuthToken(t *testing.T) {
	empty, err := HashAuthToken("")
	if err != nil {
		t.Fatalf("HashAuthToken empty failed: %v", err)
	}
	if empty != "" {
		t.Fatalf("expected empty hash for empty token, got %q", empty)
	}
	if VerifyAuthToken("", "") || VerifyAuthToken("", "anything") {
		t.Fatal("empty stored token must never verify")
	}

	h1, err := HashAuthToken("secret-pass-1")
	if err != nil {
		t.Fatalf("HashAuthToken failed: %v", err)
	}
	h2, err := HashAuthToken("secret-pass-1")
	if err != nil {
		t.Fatalf("HashAuthToken failed: %v", err)
	}
	if !IsHashedAuthToken(h1) {
		t.Fatalf("expected hashed format, got %q", h1)
	}
	if h1 == h2 {
		t.Fatal("salted hashes for the same password should differ")
	}
	if !VerifyAuthToken(h1, "secret-pass-1") {
		t.Fatal("expected valid password to verify")
	}
	if VerifyAuthToken(h1, "wrong-pass") {
		t.Fatal("expected wrong password to fail verification")
	}
	if VerifyAuthToken(h1, "") {
		t.Fatal("expected empty candidate to fail verification")
	}
}

func TestLegacyPlaintextAuthTokenAutoMigration(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	legacy := `{"host":"0.0.0.0","port":18080,"lan_enabled":true,"auth_token":"legacy-plain-123","tasks":[]}`
	if err := os.WriteFile(cfgPath, []byte(legacy), 0644); err != nil {
		t.Fatalf("write legacy config failed: %v", err)
	}

	mgr, err := NewManager(cfgPath)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	stored := mgr.Get().AuthToken
	if !IsHashedAuthToken(stored) {
		t.Fatalf("expected legacy plaintext token to migrate to PBKDF2 hash, got %q", stored)
	}
	if !VerifyAuthToken(stored, "legacy-plain-123") {
		t.Fatal("migrated hash should verify original plaintext password")
	}

	// Reload from disk to confirm migration persisted.
	reloaded, err := NewManager(cfgPath)
	if err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	if reloaded.Get().AuthToken != stored {
		t.Fatalf("expected persisted hash %q, got %q", stored, reloaded.Get().AuthToken)
	}
}

func TestUpdateAuthTokenHashesPrefixLikePassword(t *testing.T) {
	if IsHashedAuthToken("pbkdf2-sha256$demo") {
		t.Fatal("prefix-only string must not be treated as a valid PBKDF2 hash")
	}

	cfgPath := filepath.Join(t.TempDir(), "config.json")
	mgr, err := NewManager(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate user setting a password starting with "pbkdf2-sha256$" or even a full hash-like string.
	for _, pass := range []string{"pbkdf2-sha256$demo", "pbkdf2-sha256$1000$abcd$ef01"} {
		if err := mgr.UpdateAuthToken(pass); err != nil {
			t.Fatalf("UpdateAuthToken(%q) failed: %v", pass, err)
		}
		stored := mgr.Get().AuthToken
		if stored == pass || !IsHashedAuthToken(stored) {
			t.Fatalf("expected %q to be freshly hashed, got %q", pass, stored)
		}
		if !VerifyAuthToken(stored, pass) {
			t.Fatalf("expected VerifyAuthToken to accept %q", pass)
		}
	}
}

func TestMCPPasswordGenerateAndVerify(t *testing.T) {
	plain, hash, err := GenerateMCPPassword()
	if err != nil {
		t.Fatalf("GenerateMCPPassword failed: %v", err)
	}
	if len(plain) < 40 || hash == plain {
		t.Fatalf("unexpected generated token/hash: plain=%q hash=%q", plain, hash)
	}
	if !VerifyMCPPassword(hash, plain) {
		t.Fatal("expected VerifyMCPPassword to accept generated password")
	}
	if VerifyMCPPassword(hash, plain+"x") || VerifyMCPPassword("", plain) || VerifyMCPPassword(hash, "") {
		t.Fatal("expected VerifyMCPPassword to reject invalid/empty password")
	}
	if VerifyMCPPassword("not-sha256", "not-sha256") {
		t.Fatal("VerifyMCPPassword must reject unhashed stored value")
	}
}
