package mcpserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuditLoggerPersistenceQueryAndRotation(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "mcp-audit.jsonl")
	logger := NewAuditLogger(auditPath)
	logger.maxFileBytes = 420
	logger.maxArchives = 2

	codeZero := 0
	logger.Record(AuditEntry{
		DeviceName:      "dev-1",
		RemoteAddr:      "127.0.0.1:50000",
		PermissionLevel: "L2",
		Tool:            "exec_run",
		Action:          "exec",
		Decision:        "allowed",
		Target:          `D:\Projects\Go\AutoNexus`,
		TaskID:          "mcp_123",
		Bytes:           64,
		Success:         true,
		DurationMs:      42,
		ExitCode:        &codeZero,
	})
	logger.Record(AuditEntry{
		PermissionLevel: "L0",
		Tool:            "fs_write",
		Action:          "overwrite",
		Decision:        "denied",
		DenyReason:      "requires L1",
		Target:          `D:\Projects\secret.txt`,
	})

	// 查询过滤与倒序排列
	all := logger.Query(AuditFilter{Limit: 10})
	if len(all) != 2 || all[0].Tool != "fs_write" || all[1].Tool != "exec_run" {
		t.Fatalf("unexpected audit query order: %+v", all)
	}
	if all[1].Action != "exec" || all[1].Bytes != 64 || all[1].TaskID != "mcp_123" {
		t.Fatalf("unexpected metadata fields: %+v", all[1])
	}

	denied := logger.Query(AuditFilter{Decision: "denied"})
	if len(denied) != 1 || denied[0].DenyReason != "requires L1" {
		t.Fatalf("expected filtered denied entry, got %+v", denied)
	}

	byQuery := logger.Query(AuditFilter{Query: "mcp_123"})
	if len(byQuery) != 1 || byQuery[0].Tool != "exec_run" {
		t.Fatalf("expected text query match, got %+v", byQuery)
	}

	// 验证持久化并可跨实例加载
	reloaded := NewAuditLogger(auditPath)
	if got := reloaded.Query(AuditFilter{Limit: 10}); len(got) == 0 {
		t.Fatal("expected reloaded AuditLogger to restore disk entries")
	}

	// 写入多条记录触发大小轮转
	for i := 0; i < 6; i++ {
		logger.Record(AuditEntry{
			Tool:     "fs_read",
			Action:   "read",
			Decision: "allowed",
			Target:   strings.Repeat("a", 120),
		})
	}
	if _, err := os.Stat(auditPath + ".1"); err != nil {
		t.Fatalf("expected rotated archive %s.1 to exist: %v", auditPath, err)
	}
}
