package main

import (
	"io"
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

func TestProbeAutoNexusService(t *testing.T) {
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
			if got := probeAutoNexusService(server.Client(), server.URL); (got == startupReady) != tt.want {
				t.Fatalf("probe returned %v, want ready=%t", got, tt.want)
			}
		})
	}
}

func TestProbeAutoNexusServiceWhenAuthEnabled(t *testing.T) {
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
			if got := probeAutoNexusService(server.Client(), server.URL); (got == startupReady) != tt.want {
				t.Fatalf("probe returned %v, want ready=%t", got, tt.want)
			}
		})
	}
}

func TestProbeWhileRuntimeStarts(t *testing.T) {
	handler := &startupHandler{ready: make(chan struct{})}
	ts := httptest.NewServer(handler)
	defer ts.Close()
	if listener, err := net.Listen("tcp", ts.Listener.Addr().String()); err == nil {
		listener.Close()
		t.Fatal("expected the initializing instance to reserve the port")
	}
	status, err := ts.Client().Get(ts.URL + "/api/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	status.Body.Close()
	if status.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected initializing status to return 503, got %d", status.StatusCode)
	}
	if got := probeAutoNexusService(ts.Client(), ts.URL); got != startupInitializing {
		t.Fatalf("expected the occupied port to identify the initializing instance, got %v", got)
	}
	for _, path := range []string{"/mcp", "/api/v1/queue/start"} {
		res, err := ts.Client().Post(ts.URL+path, "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("expected %s to be unavailable before runtime starts, got %d", path, res.StatusCode)
		}
	}
	handler.setReady(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			_, _ = io.WriteString(w, "<title>AutoNexus</title>")
		} else {
			_, _ = io.WriteString(w, `{"state":"IDLE","tasks":[],"current_task_index":0,"total_tasks_count":0}`)
		}
	}))
	if got := probeAutoNexusService(ts.Client(), ts.URL); got != startupReady {
		t.Fatalf("expected the same listener to identify the ready instance, got %v", got)
	}
}

func TestProbeUnrelatedPortOwner(t *testing.T) {
	occupied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "<title>Other Service</title>")
	}))
	defer occupied.Close()

	listener, err := net.Listen("tcp", occupied.Listener.Addr().String())
	if err == nil {
		listener.Close()
		t.Fatal("expected binding to the occupied address to fail")
	}
	if got := probeAutoNexusService(occupied.Client(), occupied.URL); got != startupUnknown {
		t.Fatalf("expected unrelated listener to remain an unknown port owner, got %v", got)
	}
}

func TestProbeAutoNexusServiceWhenRealServerAuthAndThrottled(t *testing.T) {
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
	srv := server.NewServer(cfgMgr, eng, b, cfgMgr.Get().Port)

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
	if probeAutoNexusService(probeClient, ts.URL) != startupReady {
		t.Fatal("expected real authenticated AutoNexus server to be recognized within 800ms even after auth failures")
	}
}
