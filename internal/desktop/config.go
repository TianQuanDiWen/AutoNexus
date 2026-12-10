package desktop

// Config 保存桌面窗口和系统托盘的配置。
type Config struct {
	Title        string
	URL          string
	OnLANURL     func() string // 返回空字符串时隐藏对应的托盘菜单项。
	Width        uint
	Height       uint
	Debug        bool
	Theme        string
	StartInTray  bool
	ConfigPath   string
	PortOverride int
	OnStopQueue  func()
	OnExit       func()
	OnRestart    func(func() error) error
	OnReady      func() string // 启动业务服务并返回本机会话令牌。
}
