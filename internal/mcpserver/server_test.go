package mcpserver

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"autonexus/internal/config"
	"autonexus/internal/engine"
	"autonexus/internal/executor"
)

func setupTestMCPService(t *testing.T, level string, dirMode string) (*Service, *config.Manager, string, string) {
	t.Helper()
	base := t.TempDir()
	workDir := filepath.Join(base, "work")
	if err := os.MkdirAll(workDir, 0755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(base, "config.json")
	cfgMgr, err := config.NewManager(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	token, err := cfgMgr.UpdateMCP(config.MCPUpdateInput{
		Enabled:         true,
		DeviceName:      "test-device",
		PermissionLevel: level,
		Directories:     []config.MCPDirPolicy{{Path: workDir, Mode: dirMode}},
	})
	if err != nil {
		t.Fatal(err)
	}

	b := executor.NewBroadcaster(50)
	r := executor.NewRunner(b)
	eng := engine.NewEngine(cfgMgr, r, b)
	t.Cleanup(eng.Close)
	audit := NewAuditLogger(filepath.Join(base, "logs", "mcp-audit.jsonl"))
	svc := NewService(cfgMgr, eng, b, audit)
	return svc, cfgMgr, token, workDir
}

func callMCPRPC(t *testing.T, handler http.Handler, remoteAddr, hostHeader, token, method string, params any) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(payload))
	req.RemoteAddr = remoteAddr
	req.Host = hostHeader
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec, resp
}

func extractToolErrorText(resp map[string]any) string {
	res, _ := resp["result"].(map[string]any)
	if res == nil {
		if errObj, ok := resp["error"].(map[string]any); ok {
			msg, _ := errObj["message"].(string)
			return msg
		}
		return ""
	}
	items, _ := res["content"].([]any)
	for _, it := range items {
		m, _ := it.(map[string]any)
		if txt, _ := m["text"].(string); txt != "" {
			return txt
		}
	}
	return ""
}

func requireToolStructuredContent(t *testing.T, rec *httptest.ResponseRecorder, resp map[string]any, toolName string) map[string]any {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("%s HTTP %d: %s", toolName, rec.Code, rec.Body.String())
	}
	res, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("%s missing result: %s", toolName, rec.Body.String())
	}
	if isErr, _ := res["isError"].(bool); isErr {
		t.Fatalf("%s returned MCP error: %s", toolName, extractToolErrorText(resp))
	}
	sc, ok := res["structuredContent"].(map[string]any)
	if !ok {
		t.Fatalf("%s missing structuredContent (raw=%s)", toolName, rec.Body.String())
	}
	return sc
}

func TestMCPAuthLoopbackOnlyAndToolVisibility(t *testing.T) {
	svc, cfgMgr, token, _ := setupTestMCPService(t, "L0", "rw")
	if _, err := cfgMgr.UpdateMCP(config.MCPUpdateInput{
		Enabled:     true,
		AccessScope: config.MCPAccessLocal,
		Directories: cfgMgr.Get().MCP.Directories,
	}); err != nil {
		t.Fatal(err)
	}
	if err := cfgMgr.UpdateAuthToken("console-pass-1"); err != nil {
		t.Fatal(err)
	}
	h := svc.Handler()

	// 1. 仅本机模式拒绝局域网请求和未知 Host。
	recNonLoopbackIP, _ := callMCPRPC(t, h, "192.168.3.20:50000", "192.168.3.9:18080", token, "tools/list", map[string]any{})
	if recNonLoopbackIP.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-loopback IP, got %d", recNonLoopbackIP.Code)
	}
	recRebindHost, _ := callMCPRPC(t, h, "127.0.0.1:50000", "evil.example.com:18080", token, "tools/list", map[string]any{})
	if recRebindHost.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-loopback Host header, got %d", recRebindHost.Code)
	}

	// 2. 无令牌/错误令牌/控制台密码均被 MCP 拒绝 401
	for _, badTok := range []string{"", "wrong", "console-pass-1"} {
		rec, _ := callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", badTok, "tools/list", map[string]any{})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for token=%q, got %d", badTok, rec.Code)
		}
	}

	// 3. L0 仅暴露 6 个只读工具
	recList, respList := callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", token, "tools/list", map[string]any{})
	if recList.Code != http.StatusOK {
		t.Fatalf("tools/list failed: %d %s", recList.Code, recList.Body.String())
	}
	tools := respList["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 6 {
		t.Fatalf("expected 6 L0 tools, got %d", len(tools))
	}

	// 4. L2 可见调度工具，直接调用 L3 的临时命令也会被拒绝。
	if _, err := cfgMgr.UpdateMCP(config.MCPUpdateInput{
		Enabled:         true,
		PermissionLevel: "L2",
		Directories:     cfgMgr.Get().MCP.Directories,
	}); err != nil {
		t.Fatal(err)
	}
	_, respListL2 := callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", token, "tools/list", map[string]any{})
	toolsL2 := respListL2["result"].(map[string]any)["tools"].([]any)
	if len(toolsL2) != 10 {
		t.Fatalf("expected 10 tools at L2, got %d", len(toolsL2))
	}
	for _, tool := range toolsL2 {
		if tool.(map[string]any)["name"] == "exec_run" {
			t.Fatal("L2 tools/list exposed exec_run")
		}
	}
	_, respExecL2 := callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", token, "tools/call", map[string]any{
		"name":      "exec_run",
		"arguments": map[string]any{"command": "unused", "working_dir": cfgMgr.GetMCP().Directories[0].Path},
	})
	if !strings.Contains(strings.ToLower(extractToolErrorText(respExecL2)), "unknown tool") {
		t.Fatalf("expected exec_run to be unavailable at L2, got %+v", respExecL2)
	}

	audits := svc.QueryAudit(AuditFilter{Decision: "auth_failed"})
	if len(audits) < 3 {
		t.Fatalf("expected auth_failed audit entries, got %+v", audits)
	}
}

func TestMCPHostInfoLocalOnly(t *testing.T) {
	svc, cfgMgr, token, _ := setupTestMCPService(t, "L0", "ro")
	for _, tc := range []struct {
		scope, peer, host string
		wantLocalOnly     bool
	}{
		{config.MCPAccessLocal, "127.0.0.1:50000", "127.0.0.1:18080", true},
		{config.MCPAccessLAN, "192.168.3.20:50000", "192.168.3.9:18080", false},
		{config.MCPAccessRemote, "203.0.113.10:50000", "mcp.example.com", false},
	} {
		t.Run(tc.scope, func(t *testing.T) {
			if _, err := cfgMgr.UpdateMCP(config.MCPUpdateInput{Enabled: true, AccessScope: tc.scope}); err != nil {
				t.Fatal(err)
			}
			rec, resp := callMCPRPC(t, svc.Handler(), tc.peer, tc.host, token, "tools/call", map[string]any{
				"name": "host_info", "arguments": map[string]any{},
			})
			info := requireToolStructuredContent(t, rec, resp, "host_info")
			if got := info["local_only"]; got != tc.wantLocalOnly {
				t.Fatalf("local_only = %v, want %t", got, tc.wantLocalOnly)
			}
		})
	}
}

func TestMCPAccessThroughTLSProxy(t *testing.T) {
	svc, cfgMgr, token, _ := setupTestMCPService(t, "L0", "ro")
	backend := httptest.NewServer(svc.Handler())
	defer backend.Close()
	upstream, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(upstream))
	defer proxy.Close()
	const publicHost = "mcp.example.com"
	const rpcBody = `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`

	callProxy := func(host, origin, bearer string, want int) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, proxy.URL+"/mcp", strings.NewReader(rpcBody))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := proxy.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("proxy request to %s with origin %q: got HTTP %d, want %d", host, origin, resp.StatusCode, want)
		}
	}
	callProxy(publicHost, "", token, http.StatusForbidden)
	callProxy("192.168.3.9:18080", "", token, http.StatusOK)
	if _, err := cfgMgr.UpdateMCP(config.MCPUpdateInput{
		Enabled:     true,
		AccessScope: config.MCPAccessRemote,
	}); err != nil {
		t.Fatal(err)
	}
	callProxy(publicHost, "https://"+publicHost, token, http.StatusOK)
	callProxy(publicHost+":443", "https://"+publicHost, token, http.StatusOK)
	callProxy(publicHost, "", "", http.StatusUnauthorized)
	callProxy(publicHost, "https://cross-origin.example", token, http.StatusForbidden)
	callProxy("another.example.com", "", token, http.StatusOK)

	rec, _ := callMCPRPC(t, svc.Handler(), "203.0.113.10:50000", publicHost, token, "tools/list", map[string]any{})
	if rec.Code != http.StatusOK {
		t.Errorf("expected valid token from a public peer to be accepted in remote mode, got %d: %s", rec.Code, rec.Body)
	}
	rec, _ = callMCPRPC(t, svc.Handler(), "203.0.113.10:50000", publicHost, "wrong", "tools/list", map[string]any{})
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected invalid token from a public peer to be rejected, got %d: %s", rec.Code, rec.Body)
	}
}

func TestMCPHelperSleep(t *testing.T) {
	if os.Getenv("AUTONEXUS_TEST_HELPER") != "sleep" {
		return
	}
	time.Sleep(15 * time.Second)
	fmt.Println("bg_done")
}

func TestMCPFileAndExecutionEndToEnd(t *testing.T) {
	svc, cfgMgr, token, workDir := setupTestMCPService(t, "L1", "rw")
	svc.maxTransientHistory = 2
	h := svc.Handler()

	// 1. fs_write + fs_read 保留文件开头空行 + 精简审计不保存正文/参数
	targetFile := filepath.Join(workDir, "notes", "hello.txt")
	recWrite, respWrite := callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", token, "tools/call", map[string]any{
		"name": "fs_write",
		"arguments": map[string]any{
			"path":        targetFile,
			"mode":        "overwrite",
			"content":     "\n\nalpha\nbeta\n",
			"create_dirs": true,
		},
	})
	_ = requireToolStructuredContent(t, recWrite, respWrite, "fs_write")

	recRead, respRead := callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", token, "tools/call", map[string]any{
		"name":      "fs_read",
		"arguments": map[string]any{"path": targetFile},
	})
	readSC := requireToolStructuredContent(t, recRead, respRead, "fs_read")
	if got := readSC["content"].(string); !strings.HasPrefix(got, "\n\nalpha") {
		t.Fatalf("fs_read dropped leading empty lines: %q", got)
	}

	missingDir := filepath.Join(workDir, "missing")
	_, respSearch := callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", token, "tools/call", map[string]any{
		"name":      "fs_search",
		"arguments": map[string]any{"path": missingDir, "query": "alpha"},
	})
	if res, _ := respSearch["result"].(map[string]any); res["isError"] != true {
		t.Fatalf("expected search of missing path to fail, got %+v", respSearch)
	}
	if entries := svc.QueryAudit(AuditFilter{Tool: "fs_search"}); len(entries) != 1 || entries[0].Success {
		t.Fatalf("expected failed search audit, got %+v", entries)
	}
	_, respInvalidMode := callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", token, "tools/call", map[string]any{
		"name": "fs_write",
		"arguments": map[string]any{
			"path": filepath.Join(missingDir, "file.txt"), "mode": "invalid", "create_dirs": true,
		},
	})
	if !strings.Contains(extractToolErrorText(respInvalidMode), "不支持的写入模式") {
		t.Fatalf("expected invalid write mode to fail, got %+v", respInvalidMode)
	}
	if _, err := os.Stat(missingDir); !os.IsNotExist(err) {
		t.Fatalf("invalid write mode must leave parent absent, stat returned %v", err)
	}

	// 验证磁盘审计 JSONL 不包含文件正文或敏感参数
	auditRaw, err := os.ReadFile(svc.audit.FilePath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(auditRaw), "alpha") {
		t.Fatalf("audit log unexpectedly persisted file contents: %s", string(auditRaw))
	}

	// 验证启动后添加的任务，以及独立脚本路径和组合 Shell 命令的工作目录。
	task := &config.TaskConfig{ID: "t1", Name: "T1", Executable: filepath.Join(workDir, "task.exe"), Enabled: true}
	if err := cfgMgr.AddTask(task); err != nil {
		t.Fatal(err)
	}
	dirs := cfgMgr.GetMCP().Directories
	scriptCases := [][]string{nil, {filepath.Join(workDir, "task.py")}, {"-Command", "& './daily.ps1' -Mode Check"}}
	for i, args := range scriptCases {
		if i != 0 {
			if err := cfgMgr.UpdateTaskFields(task.ID, func(task *config.TaskConfig) error {
				task.Executable = "powershell.exe"
				task.Args = args
				if i == 1 {
					task.WorkingDir = t.TempDir()
				} else {
					task.WorkingDir = workDir
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		_, denied := callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", token, "tools/call", map[string]any{
			"name":      "fs_write",
			"arguments": map[string]any{"path": targetFile, "content": "changed"},
		})
		if !strings.Contains(extractToolErrorText(denied), "任务程序目录") {
			t.Fatalf("expected L1 write to overlapping task directory to be denied, args=%q, got %+v", args, denied)
		}
	}

	// 2. L3 exec_run 同步执行、保留失败结果、转后台并回收临时历史。
	if _, err := cfgMgr.UpdateMCP(config.MCPUpdateInput{
		Enabled: true, PermissionLevel: "L3", Directories: dirs,
	}); err != nil {
		t.Fatal(err)
	}
	cmdExec, cmdArgs := "sh", []string{"-c", "echo mcp_sync_ok"}
	failExec, failArgs := "sh", []string{"-c", "echo mcp_fail_out; exit 7"}
	if runtime.GOOS == "windows" {
		cmdExec, cmdArgs = "cmd.exe", []string{"/c", "echo mcp_sync_ok"}
		failExec, failArgs = "cmd.exe", []string{"/c", "echo mcp_fail_out && exit /b 7"}
	}
	sleepCmd, sleepArgs := os.Args[0], []string{"-test.run=^TestMCPHelperSleep$"}
	syncExec, syncArgs := cmdExec, cmdArgs
	var oemArgs []string
	if runtime.GOOS == "windows" {
		script := `Add-Type -Name ConsoleProbe -Namespace AutoNexus -MemberDefinition '[System.Runtime.InteropServices.DllImport("kernel32.dll")] public static extern System.IntPtr GetConsoleWindow(); [System.Runtime.InteropServices.DllImport("kernel32.dll")] public static extern uint GetOEMCP();';
if ([AutoNexus.ConsoleProbe]::GetConsoleWindow() -ne [IntPtr]::Zero) { exit 9 };
Write-Progress -Activity 'MCP progress probe' -Status 'working'; [Console]::WriteLine('mcp_sync_ok');
$oem = [System.Text.Encoding]::GetEncoding([int][AutoNexus.ConsoleProbe]::GetOEMCP());
[Console]::WriteLine('mcp_oem_base64=' + [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($oem.GetString([byte[]](0xc2, 0xa3)))));
[Console]::OpenStandardOutput().Write([byte[]](0xc2, 0xa3, 13, 10), 0, 4)`
		powershellArgs := func(script string) []string {
			var encoded []byte
			for _, unit := range utf16.Encode([]rune(script)) {
				encoded = binary.LittleEndian.AppendUint16(encoded, unit)
			}
			return []string{"-NoProfile", "-NonInteractive", "-EncodedCommand", base64.StdEncoding.EncodeToString(encoded)}
		}
		syncExec = "powershell"
		syncArgs = powershellArgs("[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false); " + script)
		oemArgs = powershellArgs(script)
	}
	runSync := func(command string, args []string, encoding string) map[string]any {
		t.Helper()
		input := map[string]any{"command": command, "args": args, "working_dir": workDir, "wait_seconds": 10}
		if encoding != "" {
			input["output_encoding"] = encoding
		}
		rec, resp := callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", token, "tools/call", map[string]any{
			"name": "exec_run", "arguments": input,
		})
		return requireToolStructuredContent(t, rec, resp, "exec_run(sync)")
	}
	syncSC := runSync(syncExec, syncArgs, "")
	if syncSC["status"] != "completed" || !strings.Contains(syncSC["output"].(string), "mcp_sync_ok") {
		t.Fatalf("expected sync exec_run completion with output, got %+v", syncSC)
	}
	if runtime.GOOS == "windows" {
		output := syncSC["output"].(string)
		if !strings.Contains(output, "[stdout]\t£\n") || strings.Contains(output, "#< CLIXML") {
			t.Fatalf("expected default UTF-8 output and progress filtering, got %q", output)
		}
		oemSC := runSync(syncExec, oemArgs, config.OutputEncodingOEM)
		output = oemSC["output"].(string)
		_, expected, present := strings.Cut(output, "mcp_oem_base64=")
		encoded, _, _ := strings.Cut(expected, "\n")
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if oemSC["status"] != "completed" || !present || err != nil || len(decoded) == 0 ||
			!strings.Contains(output, "[stdout]\t"+string(decoded)+"\n") || strings.Contains(output, "#< CLIXML") {
			t.Fatalf("expected OEM interpretation of the UTF-8-compatible bytes and progress filtering, got %q", output)
		}
	}
	firstJobID := syncSC["task_id"].(string)

	// 同步命令失败时保留 isError=true 与 structuredContent（task_id/exit_code/output/error），并正确记为失败审计
	recFail, respFail := callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", token, "tools/call", map[string]any{
		"name": "exec_run",
		"arguments": map[string]any{
			"command":      failExec,
			"args":         failArgs,
			"working_dir":  workDir,
			"wait_seconds": 10,
		},
	})
	if recFail.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 for failed exec_run, got %d: %s", recFail.Code, recFail.Body.String())
	}
	failRes, _ := respFail["result"].(map[string]any)
	if failRes == nil || failRes["isError"] != true {
		t.Fatalf("expected isError=true on failed exec_run, got %+v", respFail)
	}
	failSC, _ := failRes["structuredContent"].(map[string]any)
	if failSC == nil {
		t.Fatalf("expected structuredContent preserved on failed exec_run, got %+v", failRes)
	}
	failJobID, _ := failSC["task_id"].(string)
	if failSC["status"] != "failed" || failSC["success"] != false || failJobID == "" ||
		failSC["exit_code"] != float64(7) || !strings.Contains(failSC["output"].(string), "mcp_fail_out") ||
		failSC["error"] == "" {
		t.Fatalf("unexpected failed exec_run structuredContent: %+v", failSC)
	}
	var matchedFailAudit *AuditEntry
	for _, entry := range svc.QueryAudit(AuditFilter{Tool: "exec_run"}) {
		if entry.TaskID == failJobID {
			e := entry
			matchedFailAudit = &e
			break
		}
	}
	if matchedFailAudit == nil || matchedFailAudit.Success || matchedFailAudit.ExitCode == nil ||
		*matchedFailAudit.ExitCode != 7 || matchedFailAudit.Error == "" {
		t.Fatalf("expected failed exec_run audit with exit=7, got %+v", matchedFailAudit)
	}
	auditAfterFail, err := os.ReadFile(svc.audit.FilePath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(auditAfterFail), "mcp_fail_out") {
		t.Fatalf("audit log unexpectedly persisted failed command output: %s", string(auditAfterFail))
	}

	// 再跑两次同步命令以验证淘汰 firstJobID 的结果和日志。
	for i := 0; i < 2; i++ {
		runSync(cmdExec, cmdArgs, "")
	}
	if len(svc.broadcaster.GetTaskHistory(firstJobID)) != 0 {
		t.Fatalf("expected evicted transient task %s history to be deleted", firstJobID)
	}
	commandStatus := func() map[string]any {
		t.Helper()
		rec, resp := callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", token, "tools/call", map[string]any{
			"name": "scheduler_status", "arguments": map[string]any{},
		})
		return requireToolStructuredContent(t, rec, resp, "scheduler_status")
	}
	findCommand := func(status map[string]any, id string) map[string]any {
		recent, _ := status["recent_command_results"].([]any)
		for _, item := range recent {
			result := item.(map[string]any)
			if result["task_id"] == id {
				return result
			}
		}
		return nil
	}
	if status := commandStatus(); len(status["recent_command_results"].([]any)) != 2 || findCommand(status, firstJobID) != nil {
		t.Fatalf("expected two retained results and first command evicted, got %+v", status)
	}

	// 两次异步提交和超时转后台均返回独立的 task_id。
	t.Setenv("AUTONEXUS_TEST_HELPER", "sleep")
	var commandIDs []string
	for _, async := range []bool{true, true, false} {
		recBg, respBg := callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", token, "tools/call", map[string]any{
			"name": "exec_run",
			"arguments": map[string]any{
				"command": sleepCmd, "args": sleepArgs, "working_dir": workDir, "wait_seconds": 1, "async": async,
			},
		})
		bgSC := requireToolStructuredContent(t, recBg, respBg, "exec_run(bg)")
		id, _ := bgSC["task_id"].(string)
		if bgSC["status"] != "running" || id == "" || slices.Contains(commandIDs, id) {
			t.Fatalf("expected unique running command, got %+v", bgSC)
		}
		commandIDs = append(commandIDs, id)
	}
	recStop, respStop := callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", token, "tools/call", map[string]any{
		"name": "scheduler_stop", "arguments": map[string]any{},
	})
	_ = requireToolStructuredContent(t, recStop, respStop, "scheduler_stop")
	cancelCommand := func(id string) {
		t.Helper()
		rec, resp := callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", token, "tools/call", map[string]any{
			"name": "exec_cancel", "arguments": map[string]any{"task_id": id},
		})
		out := requireToolStructuredContent(t, rec, resp, "exec_cancel")
		if out["status"] != "cancelling" || out["task_id"] != id {
			t.Fatalf("unexpected cancellation response: %+v", out)
		}
	}
	cancelCommand(commandIDs[0])
	for deadline := time.Now().Add(6 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		status := commandStatus()
		active := status["active_command_ids"].([]any)
		if !slices.Contains(active, any(commandIDs[1])) || !slices.Contains(active, any(commandIDs[2])) || status["state"] != string(engine.StateIdle) {
			t.Fatalf("stopping the scheduler or cancelling one command affected other commands: %+v", status)
		}
		if !slices.Contains(active, any(commandIDs[0])) {
			if final := findCommand(status, commandIDs[0]); final["status"] != "failed" || final["exit_code"] == nil {
				t.Fatalf("cancelled command is missing its final result: %+v", status)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("cancelled command still active")
		}
	}
	for _, id := range commandIDs[1:] {
		cancelCommand(id)
	}
	recAsyncFail, respAsyncFail := callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", token, "tools/call", map[string]any{
		"name":      "exec_run",
		"arguments": map[string]any{"command": failExec, "args": failArgs, "working_dir": workDir, "async": true},
	})
	asyncFailureID := requireToolStructuredContent(t, recAsyncFail, respAsyncFail, "exec_run(async failure)")["task_id"].(string)
	for deadline := time.Now().Add(6 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if final := findCommand(commandStatus(), asyncFailureID); final != nil {
			if final["status"] != "failed" || final["exit_code"] != float64(7) {
				t.Fatalf("wrong final result for asynchronous command: %+v", final)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("missing final result for asynchronous command")
		}
	}

	// 3. 收紧 L2 调度边界：未在 AllowedTaskIDs 内的任务拒绝触发和更新；授权任务仍禁改 args/working_dir/executable
	if _, err := cfgMgr.UpdateMCP(config.MCPUpdateInput{
		Enabled: true, PermissionLevel: "L2", Directories: dirs,
	}); err != nil {
		t.Fatal(err)
	}
	_, respUnauthRun := callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", token, "tools/call", map[string]any{
		"name":      "scheduler_run_task",
		"arguments": map[string]any{"task_id": "t1"},
	})
	if respUnauthRun["result"].(map[string]any)["isError"] != true {
		t.Fatalf("expected unapproved L2 scheduler_run_task to be denied, got %+v", respUnauthRun)
	}

	if _, err := cfgMgr.UpdateMCP(config.MCPUpdateInput{
		Enabled:         true,
		PermissionLevel: "L2",
		Directories:     cfgMgr.Get().MCP.Directories,
		AllowedTaskIDs:  []string{"t1"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, fieldArgs := range []map[string]any{
		{"task_id": "t1", "executable": "new.exe"},
		{"task_id": "t1", "args": []string{"--evil"}},
		{"task_id": "t1", "working_dir": workDir},
	} {
		_, respUpdL2 := callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", token, "tools/call", map[string]any{
			"name":      "scheduler_update_task",
			"arguments": fieldArgs,
		})
		if respUpdL2["result"].(map[string]any)["isError"] != true {
			t.Fatalf("expected L2 %v update to be denied, got %+v", fieldArgs, respUpdL2)
		}
	}

	// 切到 L3 后允许修改 executable / args / working_dir
	if _, err := cfgMgr.UpdateMCP(config.MCPUpdateInput{
		Enabled:         true,
		PermissionLevel: "L3",
		Directories:     cfgMgr.Get().MCP.Directories,
	}); err != nil {
		t.Fatal(err)
	}
	recUpdL3, respUpdL3 := callMCPRPC(t, h, "127.0.0.1:50000", "127.0.0.1:18080", token, "tools/call", map[string]any{
		"name":      "scheduler_update_task",
		"arguments": map[string]any{"task_id": "t1", "executable": "new.exe", "args": []string{"--ok"}, "working_dir": workDir},
	})
	_ = requireToolStructuredContent(t, recUpdL3, respUpdL3, "scheduler_update_task(L3)")
}
