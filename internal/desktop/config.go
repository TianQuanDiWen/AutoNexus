package desktop

// Config 保存原生托盘配置。
type Config struct {
	Title       string
	URL         string
	StartInTray bool
	ConsoleURL  func() string
	OnLANURL    func() string
	OnStopQueue func()
}
