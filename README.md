# Mihomo Manager（终端 CLI）

`mm` 是使用 Go 编写的终端优先 Mihomo 管理器，提供脚本化 CLI 和 Bubble Tea TUI。

## 一键安装

安装器支持 Ubuntu/Debian 与 macOS 12 Monterey 及以上版本的 `amd64`、`arm64`，请以普通用户执行，不要对整个脚本使用 `sudo`。

```bash
curl -fsSL https://raw.githubusercontent.com/zhangjianyong66/mihomo-manager/master/scripts/bootstrap.sh | bash
```

安装器会：

- 检查系统依赖；Ubuntu/Debian 通过 `apt` 补齐，macOS 只使用已安装的 Homebrew 补齐缺失包；
- 复用 Go 1.22+，或安装隔离的官方 Go 1.26.4；
- 从源码构建独立的 `$HOME/.local/bin/mm`；
- 下载并校验官方 mihomo core，默认固定为 `v1.19.28`；
- 默认不下载 CN domain/IP `.mrs`，避免首次安装受网络影响；网络可用后执行 `mm ruleset install`；
- 在缺少配置时创建最小 `DIRECT` 配置；
- 通过 Linux systemd user 或 macOS launchd LaunchAgent 安装并启用 manager daemon，但保持 mihomo core 为停止状态；
- 仅对本次新建的配置自动执行 legacy 注册，已有配置只给出迁移提示；
- 为 Bash/Zsh 幂等配置 `$HOME/.local/bin`。

安装过程不会启动 mihomo，也不会修改系统代理。完成后重开终端并运行：

```bash
mm
```

### 审阅脚本后安装

直接执行远程脚本存在供应链风险。也可以先下载、审阅，再运行：

```bash
curl -fsSLo /tmp/mm-bootstrap.sh \
  https://raw.githubusercontent.com/zhangjianyong66/mihomo-manager/master/scripts/bootstrap.sh
less /tmp/mm-bootstrap.sh
bash /tmp/mm-bootstrap.sh
```

### 无交互安装

```bash
curl -fsSL https://raw.githubusercontent.com/zhangjianyong66/mihomo-manager/master/scripts/bootstrap.sh \
  | bash -s -- --yes
```

### 从本地仓库安装

```bash
make install
```

本地入口与远程入口复用同一个安装器。安装后的 `mm` 是独立文件，移动或删除源码仓库不会使其失效。

## 安装选项

```bash
./scripts/install.sh --help
```

- `--yes`：跳过 apt/Homebrew 安装确认。
- `--force-core`：强制重新安装目标 mihomo core。
- `--with-rulesets` 或 `MM_INSTALL_RULESETS=1`：安装时同时下载并校验 CN 规则集；失败会使安装失败。
- `MM_REF`：远程安装使用的源码分支、标签或提交，默认 `master`。
- `MIHOMO_VERSION`：指定 core 版本，默认 `v1.19.28`。
- `MM_GITHUB_BASE_URL`：覆盖 GitHub 下载基地址。
- `MM_GITHUB_API_BASE_URL`：覆盖 GitHub API 基地址。
- `MM_GO_DOWNLOAD_BASE_URL`：覆盖 Go 下载基地址。
- `MM_RULESET_BASE_URL`、`MM_RULESET_REF`：覆盖 CN 规则集来源；覆盖任一项时必须同时提供下面两个可信摘要。
- `MM_RULESET_DOMAIN_SHA256`、`MM_RULESET_IP_SHA256`：成对覆盖 domain/IP 规则集 SHA-256。
- `HTTP_PROXY`、`HTTPS_PROXY`、`ALL_PROXY`：标准下载代理变量。

安装器不会自动切换第三方镜像。覆盖下载源时，应自行确认来源可信。
默认安装完全跳过规则集网络请求。执行 `mm ruleset install` 可在网络可用后安装或修复；已有有效缓存会直接复用。显式使用 `--with-rulesets` 时，下载或校验失败会使安装直接失败；升级失败时只会保留摘要和格式仍与 install-state 一致的旧缓存。

## 卸载

默认卸载 `mm`、安装器专用 Go 工具链和安装器写入的 PATH 片段，保留 mihomo core 与用户配置：

```bash
make uninstall
```

可选清理：

```bash
./scripts/uninstall.sh --purge          # 删除可确认由安装器管理的 core
./scripts/uninstall.sh --purge-config   # 显式删除 ~/.config/mihomo
```

## 使用

```bash
mm
mm tui
mm daemon run
mm daemon status --output json
mm daemon restart --output json
mm daemon enable
mm migrate plan --output json
mm migrate status
mm core status --output json
mm config validate
mm config ports
mm config port set mixed-port 7890
mm group list
mm node test --group GLOBAL --output ndjson
mm node test --node node-a --group GLOBAL
mm node test-url https://example.org/
mm node test --node node-a --metric delay --url https://example.org/status
mm subscription show
mm route whitelist list
```

两个入口打开相同的交互式终端界面。非交互冒烟检查：

```bash
mm --help
mm tui --help
mm daemon --help
```

`mm daemon run` 是不依赖 systemd/launchd 的前台 manager daemon。daemon 会装配 mihomo adapter 和单实例 supervisor，但不会自动启动 mihomo；CLI 在 daemon 不可用时不会回退为直接写 SQLite、配置或控制 core。managed generation 默认写入 `${XDG_DATA_HOME:-~/.local/share}/mihomo-manager/generations`，core 日志与 runtime metadata 写入 `${XDG_STATE_HOME:-~/.local/state}/mihomo-manager/core`。可用 `XDG_DATA_HOME`、`XDG_STATE_HOME`、`XDG_RUNTIME_DIR`、`XDG_CONFIG_HOME` 隔离测试环境。

安装升级只有在受管 core 明确为 `stopped` 且 stop 前复核仍为 `stopped` 时才重启 daemon；其他状态不会停止现有 daemon，新二进制在后续 daemon 重启时生效。systemd user 或 launchd GUI 登录域不可用时只保留已安装的后台配置，并提示使用 `mm daemon run`，不会切换到系统级服务或创建临时后台进程。

安装新 `mm` 后如需立即加载新 daemon，可在 TUI“服务管理”中选择“重启全部”，或执行 `mm daemon restart`。该操作只接受摘要有效且处于就绪状态的 systemd user unit 或 launchd LaunchAgent：它会先停止并复核 Core，重启受管 daemon，等待新身份和协议握手成功，再按原状态恢复 Core。前台 daemon、后台服务管理器不可用或受管资产被修改时会在任何启停前拒绝；执行期间代理会短暂中断，Core 内存中的测速历史和实时连接不会保留。

通过安装器设置的 `CONFIG_DIR`、`MIHOMO_BIN` 和 `MIHOMO_API_PORT` 会写入受管 systemd service 或 launchd plist 环境，并在后续未显式覆盖的 `mm daemon enable` 中保留，确保 daemon 重启后继续使用同一 legacy 配置和 core 路径。

2.0 Alpha 的业务 CLI 默认作用于唯一活动 legacy 档案，也可用 `--profile <id>` 显式指定。查询命令使用 `--output table|json`；`node test`、`core logs --follow` 和 `route connections --follow` 使用 `--output text|ndjson`。订阅地址、节点 URI、UUID、密码和日志凭据默认脱敏，只有显式 `--show-secrets` 才显示完整值。

当前脚本化命令包括：

- `core status|start|stop|restart|reload|logs`
- `config validate|backup|restore|edit|ports`、`config port set <field> <port>`
- `group list|show|select`、`node list|select|test|test-url`
- legacy `subscription show|set|update`
- legacy `route whitelist list|add|edit|remove`、`route preset cn`、`route diagnose`、`route connections [--follow]`、`route connections close-all`

## 快捷键

- `↑/↓`：移动选择。
- `Enter`：确认或进入。
- `Esc`：返回。
- 节点列表中 `t`：空闲时测试光标所在节点；单测进行中把光标节点加入串行队列；批量测速中切换为该节点单测。
- 节点列表中 `a`：立即测试当前代理组全部可测速节点；已有单测队列或批量测速会被取消并重新开始批测。
- 节点列表中按 `u` 直接编辑延迟测试 URL。按 `Enter` 保存为当前档案的默认地址，后续单测、批测及重新打开列表时都会使用；按 `Esc` 放弃编辑。
- 节点列表默认仅测延迟。按 `Tab` 在「仅延迟 → 仅下载 → 延迟和下载」间循环，再按 `t` 单测或 `a` 批测。CLI 对应参数为 `--metric delay|download|both`，默认 `delay`。
- 节点测速中 `Esc`：取消测速并停留在列表；空闲时再次按下才返回。
- 在“实时连接”或“节点列表”按 `Ctrl+X`，再按 `Enter` 断开当前 mihomo Core 的全部活动连接，按 `Esc` 取消。此操作也会断开筛选隐藏的连接。应用可以立即重连。
- “重启全部”确认页中 `Enter`：开始组合重启；执行后 `Esc`、`q`、`Ctrl+C` 不会中途取消。
- `q`：在主菜单退出。

## 功能

- 服务管理：状态、启动、停止、只重启 Core、组合重启 daemon 与 Core、重载、配置测试、日志。
- “实时连接”每秒显示 Core 总网速和各连接的下载（↓）、上传（↑）速度，并保留目标、网络、命中规则、代理链、最终节点和累计流量。累计上传和下载各自按 1024 自动换算，例如 `↑ 512 B ↓ 1.50 GB`。实时网速按数值自动换算为 B/s、KB/s、MB/s 或 GB/s。过滤只影响列表，页顶总速包含经过 Core 的全部流量，包括两次刷新之间已结束的短连接。等待采样或数据不可用时显示 `—`，确认空闲后显示 `0 B/s`。离开页面即停止采样。
- 节点管理：进入列表时展示最近的延迟（ms）和下载速度（MB/s）。延迟默认探测 `http://www.gstatic.com/generate_204`，可用 `mm node test-url [URL]` 查看或保存当前档案的默认地址，用 `mm node test --url <URL>` 临时覆盖。同一批次共用一个延迟目标。
- 下载测速使用隔离的 mihomo 实例，通过待测节点从 Cloudflare 下载固定样本并计算平均速度。单测为 10 MB，批测为每节点 1 MB，批内串行下载。两项结果独立显示。
- 订阅管理：保存、查看和更新订阅。
- 白名单：添加、删除和查看直连域名。
- 配置管理：查看和逐项修改监听端口、备份、恢复、编辑及应用分流规则。

## 注意事项

- `migrate plan|apply|status|rollback` 负责注册活动 legacy 档案；所有迁移和 A6 业务写入均经 daemon，`rollback` 必须显式指定恢复点，旧 YAML 不会自动转换。
- 新建配置默认使用 `mixed-port: 7890`。daemon 每次启动或重启 core 前检查 `mixed-port`、`port`、`socks-port`、`redir-port`、`tproxy-port` 和 `external-controller` 的 TCP/UDP 监听冲突；冲突会一次列出并以 `PORT_CONFLICT`/退出码 `4` 阻止启动，不会自动换端口或停止其他代理进程。
- 五类代理端口可通过 `mm config port set <field> 0` 禁用，`external-controller` 必须为 `1-65535` 且只修改端口、保留 loopback 主机。core running 时修改会受控重启，失败时恢复旧配置和旧 core；core stopped 时只保存到下次启动。
- `mode status` 同时展示 mihomo listener、系统代理和当前 CLI 环境代理的只读匹配结果；Linux GNOME 使用 `gsettings`，macOS 系统代理目前明确返回不支持且不会执行 `gsettings` 或 `networksetup`。诊断不会占用端口或控制其他代理进程，代理 URL 的凭据、path 和 query 不进入输出。
- 活动连接只保留在 daemon/TUI 有界内存中，不写 SQLite 或持久日志；快照和 follow 均要求 mihomo core 已运行。
- 2.0 的领域模型、SQLite schema/迁移和事务仓储底座已接入 daemon；legacy profile 仅由迁移创建，无法确认归属的文件不会猜测为 managed。
- 2.0 的 mihomo adapter 已支持原生验证、loopback controller 就绪检查、精确进程停止和失败恢复；A6 已接入 legacy core/config/node/subscription/route/log 命令，多档案、多订阅和完整 managed 配置仍属于 Beta。
- YAML 写回后字段顺序和注释可能变化。
- 节点批量测速使用低并发但不受列表分页或 120 节点上限截断；历史来自 mihomo 运行时，不写 SQLite，core 重启后可能显示“未测速”。
