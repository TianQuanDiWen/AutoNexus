//go:build windows

package desktop

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"
)

func TestNotifyIconDataSize(t *testing.T) {
	var nid NOTIFYICONDATA
	size := unsafe.Sizeof(nid)
	t.Logf("NOTIFYICONDATA size: %d", size)
	if size < 500 {
		t.Fatalf("NOTIFYICONDATA size unexpectedly small: %d", size)
	}
}

func TestClipboardCopy(t *testing.T) {
	if os.Getenv("AUTONEXUS_TEST_CLIPBOARD") != "1" {
		t.Skip("manual integration test: set AUTONEXUS_TEST_CLIPBOARD=1 to overwrite the clipboard")
	}
	err := SetClipboardText("http://192.168.1.100:18080")
	if err != nil {
		t.Fatalf("SetClipboardText failed: %v", err)
	}
}

func TestTrayRegistrationRecovery(t *testing.T) {
	original := notifyTrayIcon
	t.Cleanup(func() { notifyTrayIcon = original })
	calls := 0
	notifyTrayIcon = func(operation uint32, data *NOTIFYICONDATA) (bool, error) {
		calls++
		if operation != NIM_ADD || data.HWnd != 1 || data.HIcon != 1 || data.UID != 1 {
			t.Fatalf("unexpected tray registration")
		}
		return calls != 1, nil
	}
	app := &App{hwnd: 1, hIcon: 1, ownsIcon: true, taskbarCreated: 0xc001}
	if app.addTrayIcon() || calls != 1 || app.hIcon != 1 || !app.ownsIcon {
		t.Fatal("registration failure must retain the loaded icon")
	}
	if !app.addTrayIcon() || !app.addTrayIcon() || calls != 2 {
		t.Fatal("successful registration must be idempotent")
	}
	app.handleWndProc(1, app.taskbarCreated, 0, 0)
	if !app.trayRegistered || calls != 3 {
		t.Fatal("Explorer restart must recreate tray")
	}
}

func TestLogonPathRiskDoesNotModifyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := logonPathRisk(path); err == nil {
		t.Fatal("普通用户可写目录应提示风险")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "{}" {
		t.Fatal("风险检测不得修改配置")
	}
}

func TestLogonRunResult(t *testing.T) {
	failure := errors.New("timeout")
	cfg := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfg, []byte(`{"port":18082}`), 0600); err != nil {
		t.Fatal(err)
	}
	missingPort, _ := json.Marshal(map[string]string{"Config": cfg})
	binding := func(port int) string {
		raw, _ := json.Marshal(logonBinding{Config: cfg, Port: port})
		return "run-requested\n" + string(raw)
	}
	for _, tc := range []struct {
		output    string
		err       error
		port      int
		attempted bool
		wantErr   bool
	}{
		{"off", nil, 0, false, false},
		{"access denied", failure, 0, false, true},
		{"run-requested", failure, 0, true, true},
		{"warning\r\nrun-requested\r\nerror", failure, 0, true, true},
		{binding(18081), nil, 18081, true, false},
		{binding(18081), failure, 18081, true, true},
		{binding(0), nil, 18082, true, false},
		{binding(0), failure, 18082, true, true},
		{binding(65536), nil, 0, true, true},
		{"run-requested\n" + string(missingPort), nil, 0, true, true},
		{"run-requested\n{\"Port\":18081}", failure, 0, true, true},
		{"run-requested\ninvalid", nil, 0, true, true},
	} {
		port, attempted, err := logonRunResult(tc.output, tc.err)
		if port != tc.port || attempted != tc.attempted || (err != nil) != tc.wantErr {
			t.Fatalf("%q: port=%d attempted=%t err=%v", tc.output, port, attempted, err)
		}
	}
}

func TestLogonTaskKeepsWorkingDirectory(t *testing.T) {
	root := `D:\My Tools\AutoNexus`
	cfg := filepath.Join(root, "config.json")
	cwd := `D:\Tasks`
	doc := buildLogonTaskXML(filepath.Join(root, "AutoNexus.exe"), cfg, cwd, 18081, "S-1-5-21-1")
	for _, want := range []string{filepath.Join(root, "AutoNexus.exe"), cwd, cfg, "18081", "HighestAvailable", "InteractiveToken"} {
		if !strings.Contains(doc, want) {
			t.Fatalf("missing %s in task XML", want)
		}
	}
}
