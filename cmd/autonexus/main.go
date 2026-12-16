package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"autonexus/internal/config"
	"autonexus/internal/desktop"
	"autonexus/internal/engine"
	"autonexus/internal/executor"
	"autonexus/internal/mcpserver"
	"autonexus/internal/server"
)

func main() {
	if err := run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func run() error {
	if err := desktop.SecureDLLSearch(); err != nil {
		return fmt.Errorf("设置安全 DLL 搜索路径失败: %w", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cfgPath := flag.String("config", filepath.Join(filepath.Dir(exe), "config.json"), "配置文件存储路径")
	portFlag := flag.Int("port", 0, "自定义服务端口 (默认使用配置文件设置)")
	noElevate := flag.Bool("no-elevate", false, "禁止自动尝试请求 Windows 管理员特权")
	noUI := flag.Bool("no-ui", false, "无头后台运行模式 (不创建浏览器与托盘)")
	startInTray := flag.Bool("start-in-tray", false, "启动后收至系统托盘")
	logonAction := flag.String("logon-action", "", "内部登录任务操作")
	logonUser := flag.String("logon-user", "", "内部登录任务账号")
	flag.Parse()
	admin := IsAdmin()
	wantElevation := !*noElevate && !admin

	if *logonAction != "" {
		if err := desktop.ChangeLogon(*logonAction, *cfgPath, *portFlag, *logonUser); err != nil {
			desktop.ShowStartupError("AutoNexus 登录任务操作失败", err.Error())
			return err
		}
		return nil
	}

	// 手动重复打开先恢复窗口，不能先请求提权。
	if !*noUI && !*startInTray {
		if desktop.NotifyExistingConsole() {
			return nil
		}
	}
	// 兼容尚未使用命名互斥对象的旧实例，提权前先做只读端口探活。
	if wantElevation && probeConfiguredStartup(*cfgPath, *portFlag) != startupUnknown {
		if *startInTray && !*noUI {
			return nil
		}
		return startupNotice("AutoNexus 已在运行或正在启动。若没有托盘，请通过本机实际配置端口打开控制台（无需密码）。", *noUI)
	}
	releaseInstance, err := acquireInstance(*startInTray && admin)
	if err != nil {
		if !*noUI && !*startInTray {
			if desktop.NotifyExistingConsole() {
				return nil
			}
		}
		if *startInTray && !*noUI {
			return nil
		}
		return startupNotice("AutoNexus 无法取得单实例运行权："+err.Error(), *noUI)
	}
	// 只有默认手动启动才能复用已注册任务，显式参数保持原语义。
	if wantElevation {
		if flag.NFlag() == 0 {
			releaseInstance()
			port, attempted, err := desktop.StartRegisteredLogon()
			if port > 0 {
				if err != nil {
					fmt.Printf("登录任务返回异常，继续确认服务就绪: %v\n", err)
				}
				return restoreScheduledStartup(port)
			}
			if err != nil {
				if attempted {
					return startupNotice("登录任务已请求启动，结果未确认："+err.Error(), *noUI)
				}
				desktop.ShowStartupError("AutoNexus 登录任务查询失败", "无法查询适用的登录任务，将继续正常启动："+err.Error())
			}
			releaseInstance, err = acquireInstance(false)
			if err != nil {
				return startupNotice("AutoNexus 正在启动或已运行。", *noUI)
			}
		}
		releaseInstance()
		if err := RerunAsAdmin(); err != nil {
			fmt.Printf("自动提权启动失败，降级以当前权限继续运行: %v\n", err)
			releaseInstance, err = acquireInstance(false)
			if err != nil {
				return startupNotice("AutoNexus 正在启动或已运行。", *noUI)
			}
		} else {
			return nil
		}
	}
	defer func() {
		if releaseInstance != nil {
			releaseInstance()
		}
	}()

	explicitConfig := false
	flag.Visit(func(f *flag.Flag) { explicitConfig = explicitConfig || f.Name == "config" })
	if *cfgPath == "" {
		*cfgPath = "config.json"
	}
	*cfgPath, err = filepath.Abs(*cfgPath)
	if err != nil {
		return err
	}

	if !explicitConfig {
		legacy, err := filepath.Abs("config.json")
		if err != nil {
			return err
		}
		if !strings.EqualFold(legacy, *cfgPath) {
			if _, err := os.Stat(*cfgPath); errors.Is(err, os.ErrNotExist) {
				if _, err := os.Stat(legacy); err == nil {
					return startupNotice("发现旧工作目录配置："+legacy+"，请使用 -config 明确指定，避免新建空配置。", *noUI)
				}
			}
		}
	}
	// 1. 初始化配置
	cfgMgr, err := config.NewManager(*cfgPath)
	if err != nil {
		message := fmt.Sprintf("加载配置文件失败: %v", err)
		if noticeErr := startupNotice(message, *noUI); noticeErr != nil {
			return noticeErr
		}
		return nil
	}

	cfg := cfgMgr.Get()
	port := cfg.Port
	if *portFlag > 0 {
		port = *portFlag
	}

	// 2. Bind synchronously before constructing the engine/runner. A second
	// launch must not create scheduler state when this address is already owned.
	listenAddr := fmt.Sprintf("%s:%d", cfg.Host, port)
	listener, err := net.Listen("tcp", listenAddr)
	if err != nil {
		localURL := fmt.Sprintf("http://127.0.0.1:%d", port)
		switch probeAutoNexusService(&http.Client{Timeout: 800 * time.Millisecond}, localURL) {
		case startupInitializing:
			if *startInTray && !*noUI {
				return nil
			}
			return startupNotice("AutoNexus 正在启动，请稍候。", *noUI)
		case startupReady:
			if *startInTray && !*noUI {
				return nil
			}
			if !*noUI && desktop.NotifyExistingConsole() {
				return nil
			}
			message := fmt.Sprintf("AutoNexus 已在运行，控制台：%s。本机访问无需密码。", localURL)
			return startupNotice(message, *noUI)
		}
		message := fmt.Sprintf("AutoNexus 无法监听 %s。请检查端口是否被占用，以及主机地址是否有效。\n\n详细信息：%v", listenAddr, err)
		return startupNotice(message, *noUI)
	}
	defer listener.Close()
	port = listener.Addr().(*net.TCPAddr).Port

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	startup := &startupHandler{ready: make(chan struct{})}
	httpServer := &http.Server{
		Addr:              listenAddr,
		Handler:           startup,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	defer httpServer.Close()
	serveErrors := make(chan error, 1)
	go func() {
		if err := httpServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErrors <- err
		}
		close(serveErrors)
	}()

	// 先初始化后台业务，控制台是否打开不再决定服务是否就绪。
	var restartPort int
	broadcaster := executor.NewBroadcaster(1000)
	logDir := filepath.Join(filepath.Dir(cfgMgr.FilePath()), "logs")
	broadcaster.SetLogDir(logDir)
	eng := engine.NewEngine(cfgMgr, executor.NewRunner(broadcaster), broadcaster)
	srv := server.NewServer(cfgMgr, eng, broadcaster, port)
	srv.SetElevated(runtime.GOOS == "windows" && admin)
	srv.SetMCPService(mcpserver.NewService(cfgMgr, eng, broadcaster, mcpserver.NewAuditLogger(filepath.Join(logDir, "mcp-audit.jsonl")), port))
	if !*noUI {
		srv.SetLogonStartup(func(enabled *bool) (map[string]string, bool) {
			return desktop.UpdateLogon(*cfgPath, *portFlag, enabled, func(register func() error) error {
				// 仅在引擎空闲时注册并请求启动新实例，失败则保留旧实例。
				return eng.PrepareRestart(func() error {
					if err := register(); err != nil {
						return err
					}
					port, _, err := desktop.StartRegisteredLogon()
					if err != nil {
						return fmt.Errorf("登录任务已注册，但启动请求失败，保留原实例: %w", err)
					}
					if port == 0 {
						return errors.New("登录任务已注册，但未能启动，保留原实例")
					}
					restartPort = port
					return nil
				})
			})
		}, stop)
	}
	startup.setReady(srv.Handler())
	printBanner(port, &cfg)
	serverFailure := make(chan error, 1)
	go func() {
		select {
		case err, ok := <-serveErrors:
			if ok {
				serverFailure <- err
				stop()
			}
		case <-ctx.Done():
		}
	}()

	if !*noUI {
		baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
		dCfg := desktop.Config{
			Title:       config.ConsoleTitle(port),
			URL:         baseURL,
			StartInTray: *startInTray,
			OnLANURL: func() string {
				c := cfgMgr.Get()
				if !c.LANEnabled || (runtime.GOOS == "windows" && admin && c.AuthToken == "") {
					return ""
				}
				return getPrimaryLANURL(port)
			},
			OnStopQueue: func() { _ = eng.StopQueue() },
		}
		if err := desktop.Run(ctx, dCfg); err != nil {
			// 托盘失败不停止已就绪的调度和 MCP。
			go desktop.ShowStartupError("AutoNexus 托盘启动失败", fmt.Sprintf("后台仍在运行，请通过 %s 打开控制台（无需密码）。\n%v", baseURL, err))
			<-ctx.Done()
		} else {
			stop()
		}
	} else {
		<-ctx.Done()
	}
	var runErr error
	select {
	case err := <-serverFailure:
		runErr = fmt.Errorf("HTTP 服务异常退出: %w", err)
	default:
	}

	fmt.Println("\n正在关闭 AutoNexus 服务...")
	eng.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(ctx); err != nil {
		log.Printf("HTTP 服务停机超时: %v", err)
		if restartPort > 0 {
			// 停机超时时由进程退出释放互斥对象，避免剩余请求与新实例并行写入。
			releaseInstance = nil
			desktop.ShowStartupError("AutoNexus 重启未完成", "旧服务停机超时，请重新打开 AutoNexus 检查运行状态。")
			return err
		}
	}
	fmt.Println("AutoNexus 服务已安全退出。")
	if restartPort > 0 {
		// 引擎与 HTTP 请求排空后才释放单实例锁，允许新实例接管。
		releaseInstance()
		releaseInstance = nil
		return restoreScheduledStartup(restartPort)
	}
	return runErr
}

func getPrimaryLANURL(port int) string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	var fallbackIP string
	for _, addr := range addrs {
		if ipNet, ok := addr.(*net.IPNet); ok && !ipNet.IP.IsLoopback() {
			if ip4 := ipNet.IP.To4(); ip4 != nil {
				ipStr := ip4.String()
				if strings.HasPrefix(ipStr, "192.168.") || strings.HasPrefix(ipStr, "10.") {
					return fmt.Sprintf("http://%s:%d", ipStr, port)
				}
				if fallbackIP == "" {
					fallbackIP = ipStr
				}
			}
		}
	}
	if fallbackIP != "" {
		return fmt.Sprintf("http://%s:%d", fallbackIP, port)
	}
	return ""
}

func printBanner(port int, cfg *config.Config) {
	fmt.Println("==================================================")
	fmt.Println("      ⚡ AutoNexus 自动化任务批量调度总控服务      ")
	fmt.Println("==================================================")
	fmt.Printf(" 本地访问:    http://127.0.0.1:%d\n", port)

	if cfg.LANEnabled {
		// 扫描可用局域网 IPv4
		addrs, err := net.InterfaceAddrs()
		if err == nil {
			for _, addr := range addrs {
				if ipNet, ok := addr.(*net.IPNet); ok && !ipNet.IP.IsLoopback() {
					if ipNet.IP.To4() != nil {
						fmt.Printf(" 局域网访问:  http://%s:%d\n", ipNet.IP.String(), port)
					}
				}
			}
		}
		if cfg.AuthToken == "" {
			if runtime.GOOS == "windows" && IsAdmin() {
				fmt.Println(" 局域网控制台暂不可访问：管理员模式需要访问密码")
			} else {
				fmt.Println(" ⚠ 安全提醒:  局域网访问已开放且未设置访问密码，建议在网页「设置」中配置")
			}
		}
		fmt.Println(" 提示: 手机或平板处于同一 Wi-Fi 下直接浏览器打开即可")
	} else {
		fmt.Println(" 局域网访问:  已关闭 (仅本机可打开控制台)")
	}
	fmt.Println("--------------------------------------------------")
	if IsAdmin() {
		fmt.Println(" 运行权限:    [管理员权限] (子任务继承宿主权限)")
	} else {
		fmt.Println(" 运行权限:    [普通权限] (部分任务可能受权限限制)")
	}
	fmt.Println(" 控制: 支持 Edge App 与右下角托盘常驻，按 Ctrl+C 安全退出")
	fmt.Println("==================================================")
}
