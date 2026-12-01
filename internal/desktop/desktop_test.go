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

func TestPortableLogonStartupCannotRegister(t *testing.T) {
	enabled := true
	if _, err := updateLogonStartup("config.json", 0, &enabled); !errors.Is(err, errProtectedDeployment) {
		t.Fatalf("expected the portable test executable to be refused before registration, got %v", err)
	}
}

func TestLogonStartupRequiresDeploymentPaths(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	exe := filepath.Join(root, "autonexus.exe")
	configPath := filepath.Join(root, "config.json")
	for _, file := range []string{exe, configPath} {
		if err := os.WriteFile(file, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if !matchesDeploymentPaths(root, exe, root, configPath) {
		t.Fatal("expected the installed executable, working directory and config to be accepted")
	}
	if matchesDeploymentPaths(root, filepath.Join(outside, "autonexus.exe"), root, configPath) ||
		matchesDeploymentPaths(root, exe, outside, configPath) ||
		matchesDeploymentPaths(root, exe, root, filepath.Join(outside, "config.json")) {
		t.Fatal("expected paths outside the registered deployment to be refused")
	}
}

func TestWebViewEnvironmentPinsTrustedPaths(t *testing.T) {
	t.Setenv("WEBVIEW2_BROWSER_EXECUTABLE_FOLDER", "user-runtime")
	t.Setenv("WEBVIEW2_USER_DATA_FOLDER", "user-data")
	t.Setenv("WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS", "--user-option")
	t.Setenv("COREWEBVIEW2_MAX_INSTANCES", "1")
	t.Setenv("PATH", "user-search-path")

	restore, err := pinWebViewEnvironment("machine-runtime", "protected-data", "system-search-path")
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	if os.Getenv("WEBVIEW2_BROWSER_EXECUTABLE_FOLDER") != "machine-runtime" ||
		os.Getenv("WEBVIEW2_USER_DATA_FOLDER") != "protected-data" ||
		os.Getenv("WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS") != "" ||
		os.Getenv("COREWEBVIEW2_MAX_INSTANCES") != "" ||
		os.Getenv("PATH") != "system-search-path" {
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
