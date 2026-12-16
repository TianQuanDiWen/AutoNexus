# AutoNexus 贡献者与 Agent 接入指南

本文供贡献者与 Agent 了解当前架构、接口和维护约束。先阅读相关模块说明，再按任务范围查阅代码与测试；实现细节以当前代码为准。

- 架构、数据契约或维护约束变化时，同步更新相应说明，描述当前行为与限制。
- 公开文档使用客观、可验证的表述，不记录个人修改历程、对话经过、设备信息或本机故障记录。
- 本地修改记录、临时调查和一次性需求存放在 `.agent/local/`，该目录由 Git 忽略，不作为公共接入文档的一部分。
---

## 一、 项目概述

- **产品定位**：面向 Windows 的后台自动化任务批量调度服务，包含原生托盘与按需 Edge App 控制台；实际资源占用取决于界面、任务和运行环境。
- **调度目标**：深度适配并串行调度基于 **Go + MaaFramework**（如 `MaDOAXVV`）以及第三方 Python/CLI 自动化工具。
- **交付形态**：**静态单可执行文件交付（约 10MB）**，零外部运行环境依赖（无需 Node.js、Nginx、Python 等环境），前端现代深色响应式控制台通过 Go 原生 `//go:embed` 直接打包进单二进制中。
- **操作方式**：提供局域网 Web 控制台，手机、平板或局域网 PC 浏览器打开即可监看实时终端日志、拖拽调整队列、一键启动/急停、新增黑盒任务、直接浏览宿主机磁盘选取可执行程序。

---

## 二、 核心技术栈与架构分层

### 1. 技术选型
- **后端**：Go 1.22+（标准库优先、高并发管道流、Win32 深度系统调用）
- **通信**：Go 1.22+ 原生 `http.ServeMux` RESTful API + Gorilla WebSocket（实时日志推流）
- **前端**：原生 HTML5 + CSS3 + 原生 JavaScript（单文件免构建，体积极小，移动端自适应，零 npm 依赖）
- **进程管理**：Windows 内核级 `Job Object`（作业对象）绑定

### 2. 目录结构与模块分工

```text
AutoNexus/
├── cmd/autonexus/              # 主程序入口与运行环境引导
│   ├── main.go                 # 服务生命周期、信号监听（优雅停机）、HTTP 服务启动
│   ├── admin_windows.go        # Windows UAC 自动提权检测与 ComposeCommandLine 重启
│   └── admin_other.go          # 非 Windows 平台占位
├── internal/
│   ├── procjob/                # 【内核层】Win32 Job Object 封装
│   │   ├── job.go              # Job 接口定义与 StartInJob 启动注入
│   │   ├── job_windows.go      # Windows 原生 JobObject API 绑定（KILL_ON_JOB_CLOSE）
│   │   └── job_other.go        # 非 Windows 平台进程组杀死降级实现
│   ├── executor/               # 【执行层】单任务执行器与日志流分发
│   │   ├── executor.go         # 管道异步消费、Python 环境注入、超时检测和作业内进程清理
│   │   └── log.go              # Broadcaster 广播中心（原地 copy 环形历史缓冲、非阻塞 WebSocket 分发）
│   ├── engine/                 # 【调度层】串行状态机调度引擎
│   │   └── engine.go           # IDLE/PREPARE/RUNNING/COOLING/STOPPING 状态转移、队列轮转、智能冷却预检
│   ├── server/                 # 【服务层】HTTP API 与 WebSocket 服务
│   │   ├── server.go           # RESTful 路由、任务 CRUD、任务重排、宿主机文件浏览器 (/api/v1/fs/browse)
│   │   ├── ws.go               # WebSocket 连接保持、心跳 Ping/Pong、写超时防泄漏守护
│   │   └── web/index.html      # 嵌入式响应式 Web 控制台（//go:embed 打包）
│   └── config/                 # 【配置层】线程安全配置管理器
│       └── config.go           # RWMutex 读写锁保护、任务模型、自动生成与落盘保存
├── config.json                 # 本地运行时配置（已由 .gitignore 忽略，防止个人绝对路径入库）
├── go.mod / go.sum             # Go 依赖清单
└── README.md                   # 面向用户的项目说明文档
```

---

## 三、 核心业务模型与数据契约

### 1. 任务模型 (`config.TaskConfig`)

```go
type TaskConfig struct {
    ID                  string   `json:"id"`                    // 任务唯一标识符 (例如 task_1790013410952)
    Name                string   `json:"name"`                  // 任务友好展示名称
    Enabled             bool     `json:"enabled"`               // 是否参与队列轮转调度
    Executable          string   `json:"executable"`            // 执行程序路径 (如 D:\Path\agent.exe)
    Args                []string `json:"args"`                  // 启动命令行参数切片
    WorkingDir          string   `json:"working_dir"`           // 工作目录 (留空默认使用可执行文件同级目录)
    GameProcessNames    []string `json:"game_process_names,omitempty"` // 兼容旧配置
    TimeoutSeconds      int      `json:"timeout_seconds"`       // 最大运行时长限制 (秒，0 为不限)
    NoLogTimeoutSeconds int      `json:"no_log_timeout_seconds"`// 静默无日志卡死检测阈值 (秒，0 为禁用)
    CooldownSeconds     int      `json:"cooldown_seconds"`      // 任务结束后的冷却释放时间 (秒，允许显式配置 0)
}
```

### 2. 调度状态机状态 (`engine.State`)

- `IDLE`: 空闲待命。
- `PREPARE`: 准备就绪，即将进入执行。
- `RUNNING`: 某个子任务正在运行中。
- `COOLING`: 任务间系统冷却缓冲（等待 Windows 句柄和 GPU 显存彻底释放）。
- `STOPPING`: 收到急停（Emergency Stop）指令，正在终止子任务树并退出队列。

### 3. REST API 契约一览

| 方法 | 路径 | 作用 | 请求参数 / 说明 |
| :--- | :--- | :--- | :--- |
| `GET` | `/api/v1/status` | 获取引擎状态快照 | 返回包含当前状态、运行中任务、耗时、冷却倒计时、任务列表 |
| `POST`| `/api/v1/queue/start` | 启动整套任务队列 | 无参，将未禁用的任务按顺序串行执行 |
| `POST`| `/api/v1/queue/stop` | 紧急停止（急停） | 强杀当前子任务进程树，中止后续队列调度 |
| `POST`| `/api/v1/tasks` | 新增任务 | Body: `TaskConfig` JSON |
| `PUT` | `/api/v1/tasks/{id}` | 更新任务配置 | Body: `TaskConfig` JSON |
| `DELETE`| `/api/v1/tasks/{id}`| 删除指定任务 | 路径参数指定任务 ID |
| `POST`| `/api/v1/tasks/{id}/run` | 独立调试单项任务 | 不影响队列，执行单任务后直接返回待命状态 |
| `POST`| `/api/v1/tasks/{id}/toggle`| 启用/禁用任务 | Body (可选): `{"enabled": bool}`，留空则自动取反 |
| `POST`| `/api/v1/tasks/reorder` | 重排任务队列顺序 | Body: `{"task_ids": ["id2", "id1", ...]}` |
| `GET` | `/api/v1/fs/browse?path=` | 宿主机磁盘浏览器 | 传空返回盘符列表 (`C:`, `D:`)；传目录返回子文件夹与可执行文件 |
| `GET` | `/ws/logs` | 实时终端 WebSocket | 建立连接时推送 `type: "history"` 历史日志批处理，后续流式推送单条日志 |

---

## 四、 执行与维护约束

修改相关模块时应保留以下行为，并通过测试验证：

1. **Windows Job Object 进程树内核强绑定**：
   - 必须通过 `windows.SetInformationJobObject` 配置 `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`。
   - 父进程意外崩溃、退出或触发急停时，Windows 内核自动强杀游戏和 Agent 子孙进程，该机制仅覆盖已纳管进程；经外部服务启动或未纳管的进程需要单独处理。

2. **双重强杀超时兜底（防挂死死锁）**：
   - 在 `executor.Run` 的监控等待循环中，若触发急停、超时或假死，首先调用 `job.Terminate(1)`；
   - 若 3 秒后进程仍未退出，自动触发 `cmd.Process.Kill()` 兜底；
   - 若再过 2 秒仍因管道未释放挂死，强制放弃等待并跳出循环，该期限针对监控循环，不代表所有收尾操作均有相同期限。

3. **Python 管道无缓冲与 UTF-8 注入**：
   - 在 `executor.go` 中，启动子进程前必须显式注入：
     - `PYTHONUNBUFFERED=1`：强制 Python 禁用管道块缓冲，防止日志积压导致假死检测误杀；
     - `PYTHONIOENCODING=utf-8`：防止 Windows 控制台输出中文时遭遇 `UnicodeEncodeError`。

4. **路径引号清洗与 `Zone.Identifier` 移除时序**：
   - Windows 下用户通过“复制为路径”粘贴的文本往往带有外层双引号。
   - 必须在启动命令前通过 `strings.Trim(..., `"'`)` 提前洗净 `exePath` 和 `workingDir`；
   - 必须使用**清洗后**的 `exePath` 执行 `os.Remove(exePath + ":Zone.Identifier")`，否则非法字符会导致解除下载锁定失败而弹窗。

5. **命令行参数与反斜杠 Windows 规范兼容**：
   - 前端 `formatCommandLine` 遇到空字符串必须输出 `""`；遇到路径末尾反斜杠必须双写转义（`\\` -> `\\\\`），以符合 Windows `CommandLineToArgvW` 协议；
   - 前端 `parseCommandLine` 引入 `hasToken` 状态机以区分空字符串 Token，并启发式识别尾部反斜杠闭合。
   - 提权重新拉起使用官方标准库 `windows.ComposeCommandLine(args)`。

6. **进程残留清理**：
   - Windows 上每个任务有独立 Job Object。任务结束后关闭该 Job Object，清理纳管的残留进程。

7. **Broadcaster 环形缓冲内存优化**：
   - 日志历史记录填满 `maxHistory` 时，必须使用 `copy(b.history, b.history[1:])` 原地移位覆盖，**严禁**使用 `b.history = b.history[1:]`，防止切片容量衰退导致堆内存无限重新分配。

8. **WebSocket 写入超时守护**：
   - 在向 WebSocket 写入历史日志或推流单帧前，必须调用 `conn.SetWriteDeadline(time.Now().Add(5 * time.Second))`，防止手机锁屏或弱网时导致 Goroutine 和订阅者通道永久泄漏。

---

## 五、 常用开发与测试指令

### 前端工作台

- 前端仍使用原生 HTML/CSS/JavaScript，无 npm 构建依赖。`internal/server/web/index.html` 保留基础配置与文件浏览器；`redesign.css` 承载响应式工作台样式；`workspace.js` 承载任务筛选、排序、日志联动、请求反馈和侧边面板交互。
- 三个静态资源均由 Go `//go:embed` 打包，提供同源路由 `/assets/redesign.css`、`/assets/workspace.js`。修改资源后必须重新编译 exe 才能用于桌面端。
- 桌面端为任务队列与日志双栏，760px 以下切换任务/日志视图并固定底部启停按钮。配置为右侧面板，高级参数默认折叠。
- 布局约定：顶栏独立占用 52px，桌面端根页面不滚动，任务列表与日志正文各自滚动；两栏标题、筛选、日志工具栏及运行控制条保持可见。760px 以下只有顶栏下的 `main` 滚动，任务列表与日志正文解除内部滚动；日志跟随/暂停须依据当前实际滚动容器处理。
- 移除宣传标题和重复同步状态，连接状态统一由 `updateConnectionIndicator` 展示。待命控制条只展示待执行数量，运行后才展示任务/耗时/位置。已完成筛选、筛选数量、当前日志任务选中态、可展开错误摘要及固定定位菜单均在前端处理，不改变执行与调度语义。
- 日志支持任务、输出来源与文本筛选；向上滚动暂停跟随；全局和选中任务实时显示最多 1200 行。任务完整历史仍由原日志 API 提供，复制仅复制当前显示筛选结果。
- 所有调度启动操作均须检查 HTTP 错误，并依据服务可用性、调度状态与请求进行中状态禁用按钮。前端不得修改现有串行执行、刷新周期或强制运行语义。
- 编辑关闭时检查未保存修改，成功保存后直接关闭；MAA 预设切换同样检查未保存修改。保存 MAA 配置仅影响后续启动。
- 任务 PUT 使用整体更新语义，`working_dir: ""` 表示明确清空；MAA PI 与 MFAA 输入项优先更新既有 `values[inputKey]`，若只有 `value` 则更新该字段，并保留对象中的其他配置字段。
- 未保存修改和删除任务使用页面内异步确认面板，避免浏览器原生阻塞对话框。前端错误反馈、取消/确认和保存关闭回归可通过 `node --test internal/server/web/workspace.test.cjs` 运行；资源打包由 `TestEmbeddedWorkspaceAssets` 验证。
- 通用设置接口须在全部参数校验通过后调用 `Manager.UpdateSettings`，同一锁内更新局域网开关与主题并一次落盘，写入失败恢复内存值，禁止先保存局域网开关再校验主题。文件浏览器列表的文字、背景、边框和悬停色均使用主题变量，避免浅色模式下继承深色文字却保留固定深色背景。
- 访问密码（`auth_token`）使用标准库 `crypto/pbkdf2`（`pbkdf2-sha256` + 随机盐）哈希存储，读取旧版明文配置时自动迁移。本机回环始终免密（RemoteAddr 与 Host 均为回环），外部请求遵循局域网开关与密码策略，管理员模式开启 LAN 必须设置非空密码。外部密码不隔离本机进程；MCP 协议独立认证，MCP 管理及登录自启仅限本机。双开身份探测仍兼容旧版 `401` + `WWW-Authenticate: Bearer realm="autonexus"`。
- 每日自动调度到点若引擎正忙，按固定间隔持续重试（默认每 30 秒，最长 6 小时），直至引擎空闲补拉队列或超时放弃，避免整天日常任务被静默跳过。
- 标准 MCP Server（`internal/mcpserver`，基于官方 `github.com/modelcontextprotocol/go-sdk/mcp`）复用主 HTTP 端口挂载 `/mcp`（无状态 Streamable HTTP + JSON 响应），唯一 public_url 规则留空时仅实际监听端口的回环 HTTP，否则匹配精确 HTTPS 域名或通配子域。MCP 仅使用 OAuth 授权码 + PKCE S256 和轮换 Refresh Token；原 Token 哈希保留为授权密码，不再直接作为 Bearer。OAuth 身份绑定匹配后的实际域名及端口，HTTPS 反代须覆盖 X-Forwarded-Proto 并限制上游；回环才允许 HTTP。签名密钥和有界授权会话原子落盘，密码重置、撤销及地址变更清除授权，控制台 `/api/v1/mcp/*` 仅限本机回环。支持 `L0`–`L3` 持久化权限分级、基于 `os.Root` 与实际目标最长前缀的目录策略，以及 JSONL 审计日志（`logs/mcp-audit.jsonl`，10 MiB 轮转）。`L2` 触发及有限调参限于明确授权的已有任务。`L3` 才能修改任务参数、工作目录和程序，或通过 `exec_run` 以宿主权限执行命令。
- MAA/MXU 预设 ID 可能在重新编译或重建后变化。调度启动时优先使用仍有效的原 ID；失效后按原保存名称唯一匹配；仍无唯一名称匹配且仅有一个现存预设时可自动迁移；存在多个候选且无法唯一判定时停止并报错。迁移只原子更新 AutoNexus 任务的 MAA 绑定 ID/name 字段，并写日志。`maa.EnsureActiveProfile` 保持严格 ID 校验语义，恢复由新的解析入口承担。

在执行修改后，务必在项目根目录下通过终端进行闭环回归验证：

```powershell
# 1. 运行所有模块的单元测试（必须全部 PASS）
go test -count=1 -v ./...

# 2. 编译主程序二进制（验证无语法/编译错误）
go build -o autonexus.exe ./cmd/autonexus

# 3. 运行本地临时测试（默认端口 18080，可通过 -port 修改）
.\autonexus.exe -no-elevate -port 19090
```

---

架构与约束说明应随实现保持一致；修改过程与本地调查记录归档至 `.agent/local/`。

### 运行耗时与任务启动记录

- `/api/v1/status` 同时提供 `elapsed_seconds`（当前单项任务耗时）与 `total_elapsed_seconds`（本次队列或单项启动以来的总耗时）。总耗时从服务端接受启动时开始，覆盖刷新等待、任务间冷却和停止收尾；任务结束后冻结并保留，刷新页面仍可读取。
- 任务状态中的 `last_start_time` 常驻显示在任务摘要，紧凑格式为 `MM-DD HH:mm:ss`，悬停可查看完整时间；未有执行记录时显示“未运行”。

### 应用图标资源

- 网页 favicon 与品牌使用 `internal/server/web/app-icon.svg`，由 Go embed 提供同源路由 `/assets/app-icon.svg`。窗口、任务栏与托盘使用 exe 中的图标资源 ID 1，加载失败回退系统默认图标。
- 托盘仅在 `Shell_NotifyIconW(NIM_ADD)` 成功后才允许点叉隐藏；注册失败时保持窗口可达。收到 `TaskbarCreated` 后重建托盘项，并仅对该广播消息放行 UIPI，重建失败则恢复窗口。
- 正式构建仅输出仓库根目录的 `autonexus.exe`；目标文件被占用时停止并报告，不改用备用输出名称。
- 启动时先同步绑定 HTTP 监听地址，成功后才创建调度引擎；端口冲突时用不带凭据的短时本机检查确认 AutoNexus 页面与状态接口。仅有唯一同标题旧窗口时尝试恢复，否则提示本机 URL；HTTP Serve 后续异常通过界面/CLI 可见错误处理，避免 goroutine 中 `log.Fatalf`。
- 点叉前通过 `NIM_MODIFY` 检查托盘项仍存在，必要时重加；注册/恢复通知设置失败时保持窗口可见，不走普通关闭路径，不中断队列。托盘注册回归测试使用模拟 Shell 调用，不修改实际通知区域。剪贴板集成测试默认跳过，仅显式设置 `AUTONEXUS_TEST_CLIPBOARD=1` 时运行（会覆盖系统剪贴板）。
- `tools/generate_app_icon.go` 用 Go 标准库在内存中生成 16/24/32/48/64/128/256 七档图像，仅输出合成的 `app-icon.ico`，不保存独立 PNG 中间文件；`tools/generate_windows_resources.ps1` 使用固定版本 `github.com/akavel/rsrc@v0.10.2` 生成 `cmd/autonexus/rsrc_windows_{amd64,arm64,386}.syso`。仅重新生成资源时需要该工具；已生成的 syso 随普通 `go build` 自动嵌入，不新增运行依赖。

### MAA 文件锁与 MFAA 预设恢复

- MAA 配置文件锁键由绝对、清理后的路径构成；已有文件会解析符号链接。仅 Windows 锁键忽略大小写，其他平台保留文件系统大小写语义，避免路径别名下并发读改写丢失更新。
- MFAA 绑定恢复按 `multi_config.json` 中的预设 ID 读取各预设 JSON；显示名称取 JSON 的 `name`，为空时回退文件 ID，与配置视图一致。保存名称只在唯一匹配时恢复；重复名称明确报错，候选文件读取或解析失败也会报错。

### 日志架构与维护约束

- 实时日志最多保留 1200 行，按对象身份复用已有 DOM 行，新增日志每 200ms 合并刷新；筛选和任务切换即时刷新。
- 文件日志使用每会话 512 条有界队列、64KiB 缓冲和 250ms 刷新间隔。磁盘 I/O 不持有广播锁；队列满时舍弃部分文件副本并告警，内存与实时推送独立继续处理。
- 会话排空最多等待 2 秒；超时后停止消费队列，在后台关闭底层文件；调用方不等待关闭操作。底层设备可能延迟响应关闭，不能据返回时间断言设备 I/O 已完全终止。
- 每次运行写入独立的 `taskID.session-UTC纳秒时间-随机值.log`，避免旧写入污染新会话。历史恢复按文件名中的创建时间选择最新会话，兼容旧 `taskID.log`；不能按修改时间选择。每任务保留最近 5 次会话；仍在写入或关闭中的旧文件暂时保留，关闭完成后再次清理。清理在后台执行。
- 相关回归测试应覆盖 DOM 复用、慢磁盘隔离、阻塞写入超时，以及旧文件延迟写入后的新会话恢复。
