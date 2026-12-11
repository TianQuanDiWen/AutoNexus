package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"autonexus/internal/config"
	"autonexus/internal/desktop"
)

const desktopWindowTitle = "AutoNexus 自动化总控平台"

type startupState uint8

const (
	startupUnknown startupState = iota
	startupInitializing
	startupReady
)

type startupHandler struct {
	ready   chan struct{}
	runtime http.Handler
}

func (h *startupHandler) setReady(runtime http.Handler) {
	h.runtime = runtime
	close(h.ready)
}

func (h *startupHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	select {
	case <-h.ready:
		h.runtime.ServeHTTP(w, r)
		return
	default:
	}

	w.Header().Set("Cache-Control", "no-store")
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if r.Method == http.MethodGet && net.ParseIP(host).IsLoopback() {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, "<!doctype html><title>AutoNexus</title>AutoNexus 正在启动，请稍后刷新。")
			return
		case "/api/v1/status":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"application":"AutoNexus","state":"INITIALIZING"}`)
			return
		}
	}
	w.Header().Set("Retry-After", "1")
	http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
}

// 读取端口但不初始化配置，避免重复打开时写入文件或先弹 UAC。
func probeConfiguredStartup(path string, port int) startupState {
	if port <= 0 {
		var err error
		port, err = config.ReadStartupPort(path)
		if err != nil {
			return startupUnknown
		}
	}
	return probeAutoNexusService(nil, fmt.Sprintf("http://127.0.0.1:%d", port))
}

// 等待任务计划后台就绪，再通知托盘打开控制台，不等待浏览器渲染。
func restoreScheduledStartup(port int) error {
	url := fmt.Sprintf("http://127.0.0.1:%d", port)
	ready := false
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		if !ready {
			ready = probeAutoNexusService(nil, url) == startupReady
		}
		if ready && desktop.NotifyExistingConsole() {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	if ready {
		return startupNotice("AutoNexus 后台已启动，但无法通知托盘打开控制台。请使用访问密码访问 "+url+"。", false)
	}
	return startupNotice("已请求 Windows 登录任务启动，但未确认后台服务就绪，请检查任务计划。", false)
}

func probeAutoNexusService(client *http.Client, baseURL string) startupState {
	if client == nil {
		client = &http.Client{Timeout: 800 * time.Millisecond}
	}
	if client.CheckRedirect == nil {
		copyClient := *client
		copyClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
		client = &copyClient
	}
	root, err := getStartupProbe(client, strings.TrimRight(baseURL, "/")+"/")
	if err != nil || !hasAutoNexusTitle(root) {
		return startupUnknown
	}
	return probeStatusEndpoint(client, strings.TrimRight(baseURL, "/")+"/api/v1/status")
}

func probeStatusEndpoint(client *http.Client, url string) startupState {
	request, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return startupUnknown
	}
	// 身份探测不发送 Cookie、认证令牌或用户提供的请求头。
	response, err := client.Do(request)
	if err != nil {
		return startupUnknown
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized &&
		strings.EqualFold(strings.TrimSpace(response.Header.Get("WWW-Authenticate")), `Bearer realm="autonexus"`) {
		return startupReady
	}
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusServiceUnavailable {
		return startupUnknown
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return startupUnknown
	}
	return parseAutoNexusStatus(response.StatusCode, body)
}

func getStartupProbe(client *http.Client, url string) ([]byte, error) {
	request, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	// 身份探测不发送 Cookie、认证令牌或用户提供的请求头。
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	return body, nil
}

func hasAutoNexusTitle(html []byte) bool {
	lower := strings.ToLower(string(html))
	start := strings.Index(lower, "<title>")
	if start < 0 {
		return false
	}
	start += len("<title>")
	end := strings.Index(lower[start:], "</title>")
	return end >= 0 && strings.Contains(lower[start:start+end], "autonexus")
}

func parseAutoNexusStatus(statusCode int, data []byte) startupState {
	var status map[string]json.RawMessage
	if err := json.Unmarshal(data, &status); err != nil {
		return startupUnknown
	}
	var state string
	if raw, ok := status["state"]; !ok || json.Unmarshal(raw, &state) != nil {
		return startupUnknown
	}
	if statusCode == http.StatusServiceUnavailable {
		var application string
		if state == "INITIALIZING" && json.Unmarshal(status["application"], &application) == nil && application == "AutoNexus" {
			return startupInitializing
		}
		return startupUnknown
	}
	switch state {
	case "IDLE", "PREPARE", "RUNNING", "WAITING_SCHEDULE", "COOLING", "STOPPING":
	default:
		return startupUnknown
	}
	var tasks []json.RawMessage
	if raw, ok := status["tasks"]; !ok || json.Unmarshal(raw, &tasks) != nil || tasks == nil {
		return startupUnknown
	}
	// 即使 IDLE 状态下没有 current_task_id，也可通过必有的计数字段识别 AutoNexus 状态响应。
	for _, key := range []string{"current_task_index", "total_tasks_count"} {
		raw, ok := status[key]
		var count int
		if !ok || json.Unmarshal(raw, &count) != nil || count < 0 {
			return startupUnknown
		}
	}
	if raw, ok := status["current_task_id"]; ok {
		var id string
		if json.Unmarshal(raw, &id) != nil {
			return startupUnknown
		}
	}
	return startupReady
}

func startupNotice(message string, noUI bool) error {
	if noUI {
		return fmt.Errorf("%s", message)
	}
	desktop.ShowStartupError("AutoNexus 启动提示", message)
	return nil
}
