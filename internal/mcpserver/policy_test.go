package mcpserver

import (
	"os"
	"path/filepath"
	"testing"

	"autonexus/internal/config"
)

func TestOpenAuthorizedPathLongestPrefixAndProtectedFiles(t *testing.T) {
	base := t.TempDir()
	projects := filepath.Join(base, "projects")
	rwClean := filepath.Join(base, "writable")
	rwRepo := filepath.Join(projects, "editable")
	roNested := filepath.Join(rwRepo, "readonly_sub")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{projects, rwClean, rwRepo, roNested, outside} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	cfgFile := filepath.Join(rwRepo, "config.json")
	auditDir := filepath.Join(rwRepo, "logs")
	if err := os.WriteFile(cfgFile, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}

	// 1. 独立 rw 目录允许 os.Root 写入；ro 允许读拒绝写；outside 拒绝
	cfg := config.MCPConfig{
		PermissionLevel: "L2",
		Directories: []config.MCPDirPolicy{
			{Path: projects, Mode: "ro"},
			{Path: rwClean, Mode: "rw"},
		},
	}

	apRead, err := OpenAuthorizedPath(cfg, filepath.Join(projects, "readme.txt"), false, nil, nil)
	if err != nil {
		t.Fatalf("expected read in ro dir to succeed: %v", err)
	}
	_ = apRead.Close()

	if ap, err := OpenAuthorizedPath(cfg, filepath.Join(projects, "readme.txt"), true, nil, nil); err == nil {
		_ = ap.Close()
		t.Fatal("expected write in ro dir to fail")
	}

	apWrite, err := OpenAuthorizedPath(cfg, filepath.Join(rwClean, "new.txt"), true, []string{cfgFile}, []string{cfgFile, auditDir})
	if err != nil {
		t.Fatalf("expected write in independent rw dir to succeed: %v", err)
	}
	if err := apWrite.Root.WriteFile(apWrite.Rel, []byte("ok"), 0644); err != nil {
		t.Fatalf("expected os.Root write to succeed: %v", err)
	}
	_ = apWrite.Close()

	if ap, err := OpenAuthorizedPath(cfg, filepath.Join(outside, "secret.txt"), false, nil, nil); err == nil {
		_ = ap.Close()
		t.Fatal("expected outside path to fail")
	}

	// 2. 当配置中 rw 包含 ro 子目录时，禁止写入该 rw 根及子目录（防止 os.Root 内链接越入 ro）
	nestedCfg := config.MCPConfig{
		PermissionLevel: "L2",
		Directories: []config.MCPDirPolicy{
			{Path: projects, Mode: "ro"},
			{Path: rwRepo, Mode: "rw"},
			{Path: roNested, Mode: "ro"},
		},
	}
	for _, blocked := range []string{filepath.Join(rwRepo, "new.txt"), filepath.Join(roNested, "sub.txt")} {
		if ap, err := OpenAuthorizedPath(nestedCfg, blocked, true, nil, nil); err == nil {
			_ = ap.Close()
			t.Fatalf("expected write under rw root covering ro child (%s) to fail", blocked)
		}
	}

	// 3. L0-L2 下 rw 若包含受保护文件（config.json/auditDir）则禁止写入；可读审计但不可读 config.json；L3 解除
	protCfg := config.MCPConfig{
		PermissionLevel: "L2",
		Directories:     []config.MCPDirPolicy{{Path: rwRepo, Mode: "rw"}},
	}
	if ap, err := OpenAuthorizedPath(protCfg, filepath.Join(rwRepo, "normal.txt"), true, []string{cfgFile}, []string{cfgFile, auditDir}); err == nil {
		_ = ap.Close()
		t.Fatal("expected write in rw root overlapping protected files to fail below L3")
	}
	if ap, err := OpenAuthorizedPath(protCfg, cfgFile, false, []string{cfgFile}, []string{cfgFile, auditDir}); err == nil {
		_ = ap.Close()
		t.Fatal("expected reading protected config.json to fail below L3")
	}
	if ap, err := OpenAuthorizedPath(protCfg, filepath.Join(auditDir, "mcp-audit.jsonl"), false, []string{cfgFile}, []string{cfgFile, auditDir}); err != nil {
		t.Fatalf("expected reading audit log to succeed: %v", err)
	} else {
		_ = ap.Close()
	}

	protCfg.PermissionLevel = "L3"
	if ap, err := OpenAuthorizedPath(protCfg, cfgFile, false, []string{cfgFile}, []string{cfgFile, auditDir}); err != nil {
		t.Fatalf("expected L3 to allow reading config file: %v", err)
	} else {
		_ = ap.Close()
	}
	if ap, err := OpenAuthorizedPath(protCfg, filepath.Join(rwRepo, "l3_ok.txt"), true, []string{cfgFile}, []string{cfgFile, auditDir}); err != nil {
		t.Fatalf("expected L3 to allow writing in rw root: %v", err)
	} else {
		_ = ap.Close()
	}

	// 4. 跨规则符号链接写入拒绝（ro -> rw、rw1 -> rw2）
	t.Run("symlink_write_restrictions", func(t *testing.T) {
		rwOther := filepath.Join(base, "rw_other")
		if err := os.MkdirAll(rwOther, 0755); err != nil {
			t.Fatal(err)
		}
		roLinkToRW := filepath.Join(projects, "link_to_rw")
		if err := os.Symlink(rwClean, roLinkToRW); err != nil {
			t.Skipf("symlink creation unavailable in current environment: %v", err)
		}
		rwLinkToOtherRW := filepath.Join(rwClean, "link_to_other_rw")
		if err := os.Symlink(rwOther, rwLinkToOtherRW); err != nil {
			t.Skipf("symlink creation unavailable in current environment: %v", err)
		}

		symCfg := config.MCPConfig{
			PermissionLevel: "L2",
			Directories: []config.MCPDirPolicy{
				{Path: projects, Mode: "ro"},
				{Path: rwClean, Mode: "rw"},
				{Path: rwOther, Mode: "rw"},
			},
		}
		for _, blockedTarget := range []string{
			filepath.Join(roLinkToRW, "escape.txt"),
			filepath.Join(rwLinkToOtherRW, "cross.txt"),
		} {
			if ap, err := OpenAuthorizedPath(symCfg, blockedTarget, true, nil, nil); err == nil {
				_ = ap.Close()
				t.Fatalf("expected cross-rule symlink write to %s to be denied", blockedTarget)
			}
		}
	})
}

func TestIsLoopbackHost(t *testing.T) {
	for _, host := range []string{"127.0.0.1:18080", "localhost:18080", "[::1]:18080", "localhost"} {
		if !IsLoopbackHost(host) {
			t.Fatalf("expected %q to be treated as loopback host", host)
		}
	}
	for _, bad := range []string{"", "192.168.3.9:18080", "evil.example.com:18080"} {
		if IsLoopbackHost(bad) {
			t.Fatalf("expected %q to be rejected as loopback host", bad)
		}
	}
}
