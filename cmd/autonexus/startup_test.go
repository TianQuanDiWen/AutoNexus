package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"autonexus/internal/config"
	"autonexus/internal/engine"
	"autonexus/internal/executor"
	"autonexus/internal/server"
)

func TestIsAutoNexusService(t *testing.T) {
	tests := []struct {
		name   string
		root   string
		status string
		want   bool
	}{
		{
			name:   "recognizes current status contract",
			root:   `<html><head><title>AutoNexus - 自动化任务批量调度</title></head></html>`,
			status: `{"state":"IDLE","tasks":[],"current_task_index":0,"total_tasks_count":0}`,
			want:   true,
		},
		{
			name:   "rejects unrelated title",
			root:   `<html><head><title>Other Service</title></head></html>`,
			status: `{"state":"IDLE","tasks":[],"current_task_index":0,"total_tasks_count":0}`,
		},
		{
			name:   "rejects status without AutoNexus fields",
			root:   `<html><head><title>AutoNexus</title></head></html>`,
			status: `{"state":"IDLE","tasks":[]}`,
		},
		{
			name:   "rejects unknown state",
			root:   `<html><head><title>AutoNexus</title></head></html>`,
			status: `{"state":"RUNNING_OTHER","tasks":[],"current_task_index":0,"total_tasks_count":0}`,
		},
		{
			name:   "rejects wrong counter type",
			root:   `<html><head><title>AutoNexus</title></head></html>`,
			status: `{"state":"IDLE","tasks":[],"current_task_index":"0","total_tasks_count":0}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
					t.Errorf("identity probe must not send user credentials")
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				if r.URL.Path == "/" {
					_, _ = w.Write([]byte(tt.root))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tt.status))
			}))
			defer server.Close()
			if got := isAutoNexusService(server.Client(), server.URL); got != tt.want {
				t.Fatalf("isAutoNexusService() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestIsAutoNexusServiceWhenAuthEnabled(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		wwwAuth    string
		want       bool
	}{
		{
			name:       "recognizes 401 with AutoNexus realm",
			statusCode: http.StatusUnauthorized,
			wwwAuth:    `Bearer realm="autonexus"`,
			want:       true,
		},
		{
			name:       "rejects 401 without AutoNexus realm",
			statusCode: http.StatusUnauthorized,
			wwwAuth:    `Bearer realm="other"`,
			want:       false,
		},
		{
			name:       "rejects 401 missing WWW-Authenticate",
			statusCode: http.StatusUnauthorized,
			wwwAuth:    "",
			want:       false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/" {
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					_, _ = w.Write([]byte(`<html><head><title>AutoNexus - 自动化任务批量调度</title></head></html>`))
					return
				}
				if tt.wwwAuth != "" {
					w.Header().Set("WWW-Authenticate", tt.wwwAuth)
				}
				w.WriteHeader(tt.statusCode)
			}))
			defer server.Close()
			if got := isAutoNexusService(server.Client(), server.URL); got != tt.want {
				t.Fatalf("isAutoNexusService() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestBindBeforeRuntimeDoesNotInitializeOnConflict(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()

	initialized := false
	listener, err := bindBeforeRuntime(occupied.Addr().String(), func(net.Listener) error {
		initialized = true
		return nil
	})
	if err == nil {
		if listener != nil {
			_ = listener.Close()
		}
		t.Fatal("expected binding to the occupied address to fail")
	}
	if initialized {
		t.Fatal("runtime initializer ran despite listener conflict")
	}
}

func TestBindBeforeRuntimeInitializesOnlyAfterListen(t *testing.T) {
	initialized := false
	listener, err := bindBeforeRuntime("127.0.0.1:0", func(net.Listener) error {
		initialized = true
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if !initialized {
		t.Fatal("runtime initializer did not run after successful bind")
	}
}

func TestIsAutoNexusServiceWhenRealServerAuthAndThrottled(t *testing.T) {
	cfgMgr, err := config.NewManager(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfgMgr.UpdateAuthToken("secret-pass-1"); err != nil {
		t.Fatal(err)
	}
	b := executor.NewBroadcaster(10)
	eng := engine.NewEngine(cfgMgr, executor.NewRunner(b), b)
	defer eng.Close()
	srv := server.NewServer(cfgMgr, eng, b)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 先触发多次错误密码导致服务端进入失败延时窗口，再确认无凭据探活仍可在 800ms 内识别 AutoNexus。
	for i := 0; i < 5; i++ {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/status", nil)
		req.Header.Set("Authorization", "Bearer wrong-pass")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}

	probeClient := &http.Client{Timeout: 800 * time.Millisecond}
	if !isAutoNexusService(probeClient, ts.URL) {
		t.Fatal("expected real authenticated AutoNexus server to be recognized within 800ms even after auth failures")
	}
}
