//go:build windows

package desktop

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows/registry"
)

func TestNotifyIconDataSize(t *testing.T) {
	var nid NOTIFYICONDATA
	size := unsafe.Sizeof(nid)
	t.Logf("NOTIFYICONDATA size: %d", size)
	if size < 500 {
		t.Fatalf("NOTIFYICONDATA size unexpectedly small: %d", size)
	}
}

func TestShouldHideOnClose(t *testing.T) {
	for _, tc := range []struct {
		name              string
		trayRegistered    bool
		trayRecoveryReady bool
		isQuitting        bool
		want              bool
	}{
		{name: "registered tray with restart recovery keeps app in background", trayRegistered: true, trayRecoveryReady: true, want: true},
		{name: "missing tray leaves window reachable", trayRegistered: false, trayRecoveryReady: true, want: false},
		{name: "missing restart recovery leaves window reachable", trayRegistered: true, want: false},
		{name: "quitting closes normally", trayRegistered: true, trayRecoveryReady: true, isQuitting: true, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldHideOnClose(tc.trayRegistered, tc.trayRecoveryReady, tc.isQuitting); got != tc.want {
				t.Fatalf("shouldHideOnClose(%t, %t, %t) = %t, want %t", tc.trayRegistered, tc.trayRecoveryReady, tc.isQuitting, got, tc.want)
			}
		})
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
	for _, tc := range []struct {
		name       string
		registered bool
		results    []bool
		operations []uint32
		want       bool
	}{
		{"initial registration", false, []bool{true}, []uint32{NIM_ADD}, true},
		{"existing tray stays registered", true, []bool{true}, []uint32{NIM_MODIFY}, true},
		{"lost Explorer entry is recreated", true, []bool{false, true}, []uint32{NIM_MODIFY, NIM_ADD}, true},
		{"failed recreation remains unavailable", true, []bool{false, false}, []uint32{NIM_MODIFY, NIM_ADD}, false},
		{"initial registration failure", false, []bool{false}, []uint32{NIM_ADD}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := notifyTrayIcon
			t.Cleanup(func() { notifyTrayIcon = original })
			var calls []uint32
			notifyTrayIcon = func(operation uint32, data *NOTIFYICONDATA) (bool, error) {
				calls = append(calls, operation)
				if data.HWnd != 1 || data.HIcon != 1 || data.UID != 1 {
					t.Fatalf("unexpected tray identity: %+v", data)
				}
				if len(calls) > len(tc.results) {
					t.Fatal("unexpected extra tray operation")
				}
				return tc.results[len(calls)-1], nil
			}
			app := &App{hwnd: 1, hIcon: 1, trayRegistered: tc.registered}
			if got := app.ensureTrayIcon(); got != tc.want || app.trayRegistered != tc.want {
				t.Fatalf("registration result=%t stored=%t, want %t", got, app.trayRegistered, tc.want)
			}
			if !reflect.DeepEqual(calls, tc.operations) {
				t.Fatalf("operations=%v, want %v", calls, tc.operations)
			}
		})
	}
}

func TestBuildSessionTokenInitScript(t *testing.T) {
	if got := buildSessionTokenInitScript("http://127.0.0.1:18080", ""); got != "" {
		t.Fatalf("expected empty script for empty token, got %q", got)
	}
	if got := buildSessionTokenInitScript("javascript:alert(1)", "tok"); got != "" {
		t.Fatalf("expected empty script for non-http scheme, got %q", got)
	}
	script := buildSessionTokenInitScript("HTTP://127.0.0.1:18080/dashboard", "secret-tok")
	for _, want := range []string{"window===window.top", "window.location.origin", `"http://127.0.0.1:18080"`, `"secret-tok"`} {
		if !strings.Contains(script, want) {
			t.Fatalf("expected script %q to contain %s", script, want)
		}
	}
	defaultPortScript := buildSessionTokenInitScript("http://127.0.0.1:80/", "secret-tok")
	if !strings.Contains(defaultPortScript, `"http://127.0.0.1"`) {
		t.Fatalf("expected default port 80 to be stripped, got %q", defaultPortScript)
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
		{"run-requested\r\n{\"Port\":18081}", nil, 18081, true, false},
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

func TestWebViewEnvironmentPinsTrustedPaths(t *testing.T) {
	t.Setenv("WEBVIEW2_BROWSER_EXECUTABLE_FOLDER", "user-runtime")
	t.Setenv("WEBVIEW2_USER_DATA_FOLDER", "user-data")
	t.Setenv("WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS", "--user-option")
	t.Setenv("COREWEBVIEW2_MAX_INSTANCES", "1")
	t.Setenv("PATH", "user-search-path")

	restore, err := pinWebViewEnvironment("machine-runtime", "protected-data")
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if os.Getenv("WEBVIEW2_BROWSER_EXECUTABLE_FOLDER") != "machine-runtime" ||
		os.Getenv("WEBVIEW2_USER_DATA_FOLDER") != "protected-data" ||
		os.Getenv("WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS") != "" ||
		os.Getenv("COREWEBVIEW2_MAX_INSTANCES") != "" ||
		os.Getenv("PATH") != "user-search-path" {
		t.Fatal("expected only the trusted WebView2 startup paths during initialization")
	}
}

func TestWebViewRegistryOverrideUsesReplacementRoot(t *testing.T) {
	machine, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows`, registry.READ|registry.WOW64_64KEY)
	if err != nil {
		t.Fatal(err)
	}
	defer machine.Close()
	if err := overrideWebViewCurrentUser(machine); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := overrideWebViewCurrentUser(0); err != nil {
			t.Error(err)
		}
	}()
	mapped, err := registry.OpenKey(registry.CURRENT_USER, "CurrentVersion", registry.QUERY_VALUE)
	if err != nil {
		t.Fatal(err)
	}
	defer mapped.Close()
	if path, _, err := mapped.GetStringValue("ProgramFilesDir"); err != nil || path == "" {
		t.Fatalf("expected the machine value through the process-local registry mapping, got %q, %v", path, err)
	}
}
