# Herdrex

<img src="web/assets/herdrex.svg" width="64" height="64" alt="Herdrex logo">

Bridge of herdr/hc/tmux and Rex. [English](README.md)

Herdrex 把一个 Herdr server、herdr-core(`hc`)守护进程或 tmux server 当作 Rex host 提供出去。Rex.app 和 `rex` 命令行像连普通 host 一样连它:Herdr 的 workspace 显示为 session, tab 显示为 window, pane 显示为 block;tmux 的 session、window、pane 分别对应 session、window、block。打字、粘贴、鼠标和滚轮都送到 pane, pane 的画面从后端传回来。

https://github.com/user-attachments/assets/cd593644-6c46-46bb-bd8b-d7b2c5e89e24

![Rex.app 中显示的 Herdr workspace](imgs/herdrex-in-rex.png)

## 依赖

- [Rex](https://www.superlogical.com/rex/docs):[下载](https://www.superlogical.com/rex/download), [macOS 版 Rex.app](https://blob.superlogical.com/download/rex-app/preview/latest.dmg);Linux 只有 server,见 [Linux 安装](https://www.superlogical.com/rex/docs/linux/installation)。
- [herdr](https://herdr.dev/)
- [hc: herdr-core](https://herdr.dev/core/)
- [tmux](https://github.com/tmux/tmux/wiki) 3.2 及以上,用于 `herdrex tmux`
- 用 `herdrex BACKEND --remote` 时,本机要有 `ssh`,另一台机器上要有对应的后端(Herdr、`hc`,或 3.2 及以上的 tmux)。
- macOS、Linux 或 Windows。Windows 原生二进制（GitHub Release 提供 `amd64`/`arm64` `.zip` 包）支持 `--remote ssh://...` 远端桥接与 Rex 插件管理；若要在 Windows 本机直接运行 Herdr、`hc` 或 tmux，请装在 [WSL](https://learn.microsoft.com/windows/wsl/) 里。

## 安装

```sh
# 先添加 tap(github.com/elonnzhang/homebrew-tap),再安装
brew tap elonnzhang/tap
brew install elonnzhang/tap/herdrex
# 升级到最新版本
brew update && brew upgrade elonnzhang/tap/herdrex
# 或
go install github.com/elonnzhang/herdrex/cmd/herdrex@latest
# 或下载 Release 里的二进制（macOS/Linux 用 install.sh；Windows 直接在 GitHub Releases 下载 .zip）
curl -fsSL https://raw.githubusercontent.com/elonnzhang/Herdrex/main/install.sh | sh
```

`install.sh` 按你的系统从最新的 [GitHub Release](https://github.com/elonnzhang/Herdrex/releases) 下载压缩包,用 `checksums.txt` 校验后,装到 PATH 上已有的 `herdrex` 旁边,没有就装到 `/usr/local/bin` 或 `~/.local/bin`。Homebrew 装的不动,提示改用 `brew upgrade`。再运行一次就是更新。`checksums.txt` 没有签名,和压缩包来自同一个 Release,只能发现下载损坏,发现不了 Release 被整个替换。`HERDREX_VERSION=v0.1.0` 指定版本,`HERDREX_INSTALL_DIR` 指定目录。推送 `v*` 标签后,GitHub Actions(`.github/workflows/release.yml`)会自动构建六个平台（macOS、Linux、Windows 的 `amd64` 和 `arm64`）的压缩包并发布。`scripts/release.sh vX.Y.Z` 打标签并推送、等发布工作流跑完、核对压缩包,再更新 `elonnzhang/homebrew-tap` 里的 Homebrew formula(`scripts/bump-tap.sh`)。

`herdrex update`(或 `herdrex upgrade`)按安装渠道升级:Homebrew 安装执行 `brew update` 和 `brew upgrade`,二进制在 `$GOBIN` 或 `$GOPATH/bin` 时执行 `go install ...@latest`,`install.sh` 装的则运行最新 release 标签下的 `install.sh`(不用 `main` 上的)。二进制在其他位置(例如自己编译的)时用 `--channel brew|go|script` 指定;`--dry-run` 只打印命令不执行。升级完成后会自动调用新二进制的 `herdrex restart` 重启正在运行的后台 `--daemon` 桥接（`--restart=false` 可跳过；前台桥接以及 `--new`/`--start` 启动了后端 server 的桥接保持运行不动）。如果通过 `brew upgrade`、`go install` 或本地编译升级，直接运行 `herdrex restart`（或 `herdrex restart PID`）即可将已有后台 daemon 原地切到新版本。

## 用法

所有命令都是同一个形状:`herdrex BACKEND [--remote ssh://[USER@]HOST[:PORT][/SOCKET]] [OPTIONS]`。第一个参数选后端:`herdr`、`hc` 或 `tmux`(单独的 `herdrex` 就是 `herdrex herdr`);带 `--remote` 时控制那台机器上的后端并在本机提供,不带时用本机的。

| 命令 | 作用 |
|---|---|
| `herdrex` | 提供本机正在运行的 Herdr,等同于 `herdrex herdr` |
| `herdrex hc` | 提供 `herdr-core`（`hc`）及其挂载的远端机器为 Rex host |
| `herdrex tmux` | 提供一个 tmux server:你所在的那个,或 `-S`/`-L` 指定的;`herdrex tmux test` 在临时的 tmux 上试用 |
| `herdrex BACKEND --remote ssh://HOST` | 连到另一台机器上的该后端,在本机提供;`herdrex --remote ssh://HOST` 等同于 `herdrex herdr --remote ssh://HOST` |
| `herdrex --listen unix:///PATH` | 在 Unix socket 上提供本机的 Herdr,另一台机器上的 rex 以 `ssh://USER@HOST/PATH` 连它 |
| `herdrex test` | 新起一个临时的 Herdr 提供出去,用来试 Rex,不动你自己的 Herdr |

### 提供 `herdr-core`（`hc`）

```sh
herdrex hc --add-host              # 单端口聚合本机及非临时远端 hc 机器（默认 127.0.0.1:7389，host 名 "hc"）
herdrex hc --ts --add-host=hc      # 叠加 Tailscale 地址（手机端扫一次码即可管理所有机器）
herdrex hc --multi-host --add-host # 本机走主端口，每台非临时远端机器派生独立固定端口/Unix Socket 并注册独立 Host
herdrex hc --connect               # 改由 `hc connect` 标准输入输出接入
herdrex hc --hc-session dev --daemon # 指定命名 hc session（默认取 $HC_SESSION，否则 "default"）
herdrex hc --hc-socket /tmp/hc.sock --daemon # 指定 Unix socket 并在后台运行
herdrex hc --new                   # 在 /tmp 下新起独立 hc，Ctrl+C 停掉并清理
herdrex hc test                    # 新起独立 hc 并以 "hc-in-Rex" 加入 Rex hosts，Ctrl+C 自动撤销
```

`herdrex hc` 直接基于 `hc` 原生事实自动推导四级拓扑，无需手工维护布局：
- **Machine**：默认单端口聚合，远端会话以 `@machine/<session>` 命名空间展示；传入 `--multi-host` 则为每台非 `temporary` 远端机器分配独立 Host（端口持久化在 `$XDG_STATE_HOME/herdrex/hc-ports.json`，或同目录 `<name>-<machine>.sock`）。
- **Session**：优先读取 `rex.session` 标签，其次兼容保留 `herdr.space` 标签，再退化到根终端不可变的启动目录 `cwd`（本地自动识别 Git 仓库名，否则取目录名），避免 shell 中 `cd` 导致会话漂移。
- **Window**：优先 `rex.window` / `herdr.tab` 标签，否则每个根终端对应一个 Window；父终端退出后因 `--outlive-parent` 存活的孤儿子终端会自动提升为独立 Window。
- **Block**：所有后代子终端压平挂载到根终端 Window 内按 Master-Stack BSP 自动分屏（孙子节点自动保留 `a > b` 路径标题），用户拖拽比例与浮动层保存在增量覆盖层并尽力持久化到 `hc` `doc.set("herdrex")`；在 Rex 中手动拆分（`Cmd+D`）使用 `no_parent: true` + `no_notify: true`，既不向父终端注入 `<hc>` 通知，也不会在关闭左窗格时连坐杀掉右窗格。

### 提供 tmux server

```sh
herdrex tmux --add-host                        # 你所在的 tmux($TMUX),否则 tmux 的默认 server,监听 127.0.0.1:7390
herdrex tmux --tmux-name work --add-host=work  # tmux -L work
herdrex tmux --tmux-socket /tmp/t.sock         # tmux -S /tmp/t.sock
herdrex tmux --new --add-host=x                # 在 /tmp 下起一个自己的 tmux;Ctrl+C 停掉并删掉它的文件
herdrex tmux test                              # 同上,Rex host 名为 "tmux-in-Rex";Ctrl+C 全部撤销
```

tmux 的 session 对应 Rex 的 session,window 对应 window,pane 对应 block。herdrex 给每个 session 挂一个 control mode 客户端(`tmux -C`),tmux 命令经它执行,pane 的输出也从它读,所以 tmux 客户端和 Rex 可以同时操作同一个 pane。tmux 没有浮动层:Rex 的每个浮动层是单独一个 window 里的 pane,在 tmux 客户端里看到的是一个 window。

同一个 tmux 窗口同时开在 Rex 和 tmux 客户端里时:tmux 客户端的终端有焦点、5 分钟内用过、而且用得不比 Rex 早,窗口用 tmux 客户端的尺寸;否则用 Rex 的。所以切到 Rex.app 窗口就换成 Rex 的尺寸,切回来又换回去,两边都不用按键。读焦点要 tmux 3.3 及以上并开着 `focus-events`;终端不报告焦点时一直算有焦点,窗口跟随最后使用的一端。

### 提供本机的 Herdr

`herdrex test` 在 `/tmp/herdr/herdr-for-rex.sock` 新起一个 Herdr,在 127.0.0.1:7388 以 Rex host `herdr-in-Rex` 提供;Ctrl+C 后删除它加的 host,停掉这个 server,删掉它的 socket、config 和 state。

```sh
herdrex --add-host        # 在 127.0.0.1:7388 提供默认的 Herdr,并以 "herdr" 加入 Rex hosts
rex -S herdr ls           # rex 命令行现在把 Herdr 的 workspace 列成 session
```

`--add-host` 调用 `rex hosts add`,会写入你的 Rex home 并同步到你的所有设备;`--add-host=NAME` 换一个名字,已有同名 host 时替换它的 endpoint。Rex.app 不读这些 host:要在 Rex.app 的 设置 > Remote Host 里按 herdrex 启动时打印的名字和地址添加,或者直接扫它为每个地址打印的二维码。

不给 `--herdr-socket` 时,桥接按 `herdr` 的顺序找 socket:`HERDR_SOCKET_PATH`,然后 `HERDR_SESSION`,最后是默认 session(没设 `XDG_CONFIG_HOME` 时在 `~/.config/herdr/herdr.sock`)。

```sh
herdrex                                    # 默认 socket 上的 Herdr,在 127.0.0.1:7388
herdrex --herdr-socket /tmp/x.sock --port 7392 # 指定 socket
herdrex --start --herdr-socket /tmp/x.sock # 在那里新起一个 Herdr server,Ctrl+C 时停掉
herdrex --new                              # 在 /tmp/herdrex-XXXX/herdr.sock 新起一个 Herdr server,Ctrl+C 时停掉并删除
herdrex --daemon                           # 在后台运行,直到 kill PID
```

不加 `--start` 时,桥接使用 socket 上已经在运行的 Herdr。加 `--start` 时,在这个 socket 新起一个 Herdr server,config 和 state 放在 socket 旁边(`x.sock` 对应 `x.d`),退出时停掉;socket 上已有 server 在运行,或会和你自己的 Herdr 共用 config 时拒绝。`--new` 在 `/tmp/herdrex-XXXX/herdr.sock` 起一个,退出时连同它的文件一起删掉。

没指定 `--port` 和 `--listen` 时,每个后端有自己的默认端口:Herdr 7388、hc 7389、tmux 7390,带 `--remote` 时是 17388、17389、17390。默认端口被占用时,从 7395 到 7400(带 `--remote` 时 17395 到 17400)取第一个空闲的;显式指定 `--port` 时按指定的来。启动时还会打印后端在哪里运行,以及用它自己的客户端直接连上去的命令,例如 `HERDR_SOCKET_PATH=… herdr`、`tmux -S … attach`,远端的则是 `ssh -t HOST …`。

herdrex 在前台运行,直到 Ctrl+C（stderr 为终端时会上报 OSC 7501 程序状态，`app=herdrex`：启动与监听中为 `working`，Ctrl+C/SIGTERM 退出为 `idle`，启动失败或断连异常为 `error`，正常结束为 `clear`）。加 `--daemon` 改在后台运行,在自己的会话里,关掉终端也不退出:桥接开始服务后才返回,失败时打印原因;日志写到 `<用户缓存目录>/herdrex/herdrex-PORT.log`(`--log FILE` 指定别的文件)。用它打印的 pid `kill PID` 停止,效果与 Ctrl+C 相同。

### 提供另一台机器上的 Herdr

```sh
herdrex --remote ssh://HOST                  # HOST 是 SSH config 里的别名
herdrex --remote ssh://user@host:2222        # 或者任意用户、主机和 SSH 端口
herdrex --remote ssh://HOST --ssh-option ProxyJump=jump  # SSH config 里没设的选项
herdrex --remote ssh://HOST --lan            # 同时在本机局域网地址上提供
herdrex --remote ssh://HOST/tmp/x.sock         # 远端这个 socket 上已在运行的 Herdr
herdrex --remote ssh://HOST/tmp/x.sock --start # 在那里新起一个 Herdr server,Ctrl+C 时停掉
herdrex --remote ssh://HOST --new              # 在远端 /tmp/herdrex-XXXX/herdr.sock 新起一个,Ctrl+C 时停掉并删除
```

`--remote` 的 URL 写法与 `rex -S` 相同:`ssh://[USER@]HOST[:PORT][/SOCKET]`,IPv6 地址写在方括号里。PORT 是 SSH 端口。SOCKET 即 URL 的路径,是远端后端的 socket,等同于在那台机器上的 `--herdr-socket`、`--tmux-socket` 或 `--hc-socket`。连接的其他设置都来自你的 SSH config;config 里没有的,用 `--ssh-option KEY=VALUE` 补上(可重复),效果与 `ssh -o` 相同。

`herdrex --remote` 读出远端正在运行的 Herdr 的 socket,把 Herdr 的两个 socket 拿到本机,再在这里提供为 Rex host:那台机器上的 pane 在 Rex.app 里和本地的一样。不用 `--start` 或 `--new` 时,远端 Herdr 必须已在运行;这两个参数在远端起的 server 会在 Ctrl+C 时停掉并删除它的文件。Ctrl+C 关掉桥接和 SSH 连接。

它按 SSH 服务端允许的方式,依次尝试:

1. 经 SSH control master 做 Unix socket 转发(`ssh -L`)。
2. 用一个 SSH 会话承载所有连接,远端跑一小段 Perl 脚本做转发。
3. Herdr 自带的 `remote-api-bridge` 和 `remote-client-bridge`,每个连接一个 SSH 会话,与 `herdr --remote` 相同。

SSH 配置里给这台主机设了 `ControlPath` 时,herdrex 共用那条 master 连接,退出时不关它;否则自己开一条私有连接,退出时关掉。带 `--remote` 时,桥接参数与不带时相同(`--port`、`--ts`、`--tailnet-allow-identified`、`--tailscaled-socket`、`--lan`、`--allow`、`--allow-for`、`--notify`、`--add-host`、`--daemon`);`--ip` 和 `--listen` 不能一起用,因为它总在 127.0.0.1 上提供。连接本身就是要维持的隧道,所以 `--ssh-option` 不接受会让连接分离、空转或执行别的命令的选项:`ForkAfterAuthentication`、`SessionType`、`StdinNull`、`RemoteCommand` 和 `RequestTTY`。

粘贴进 pane 的文件(Rex 的文件上传)经同一条 SSH 连接写到远端的临时目录,所以输入 pane 的路径在 pane 里程序所在的机器上存在。

### 经 SSH 提供另一台机器上的 `hc` 或 tmux

```sh
herdrex tmux --remote ssh://HOST                  # 远端默认的 tmux server
herdrex tmux --remote ssh://HOST --tmux-name work # 远端的 tmux -L work
herdrex tmux --remote ssh://HOST/tmp/tmux.sock    # 远端的 tmux -S /tmp/tmux.sock
herdrex tmux --remote ssh://HOST --new            # 在远端新起一个临时 tmux,Ctrl+C 时停掉
herdrex hc --remote ssh://HOST                    # 远端的 herdr-core,经 hc connect 接入
herdrex hc --remote ssh://HOST --hc-session dev
```

SSH 选项和桥接选项与 `herdrex --remote` 相同。`herdrex tmux --remote` 把每条 tmux 命令和每个已 attach 会话的 control mode 客户端都跑在同一条共享的 SSH 连接上;`herdrex hc --remote` 在远端运行 `hc connect`。上传和下载都落在远端的文件上。`herdrex hc --remote` 不能和 `--new`、`--connect`、`--multi-host` 一起用。新终端的目录在远端不存在时(例如另一台机器上的 Rex 客户端发来的目录),改在 `hc` 的默认目录启动。

### 或者把 herdrex 跑在那台机器上

```sh
# 在那台机器上,和它的 Herdr 放在一起
herdrex --listen unix:///home/you/.cache/herdrex/rex.sock --daemon
# 在本机
rex hosts add box ssh://you@box/home/you/.cache/herdrex/rex.sock
rex -S box ls
```

`--listen unix:///PATH` 只在这个 Unix socket 上提供,权限 0600,只有那台机器上你这个用户能连;不能再和 `--ip`、`--port`、`--ts`、`--lan`、`--allow`、`--allow-for`、`--tailnet-allow-identified`、`--tailscaled-socket` 一起用。对 `ssh://USER@HOST/PATH` 这样的 host,rex 和 Rex.app 用 `ssh -L` 转发 PATH 上的 socket,不在那台机器上运行任何命令,所以 herdrex 必须已经在那里提供(`--daemon` 在退出登录后也继续运行)。能 `ssh` 到那台机器的设备都能用这个 host,本机什么都不用运行。

SSH 服务端必须允许 Unix socket 转发(OpenSSH 默认允许)。经过不允许转发的跳板(有些公司的跳板机就是这样)时,rex 报 "no Rex server is running at PATH";这时用 `herdrex --remote`,它会退回到用一个 SSH 会话承载所有连接。

## 谁能连进来

桥接没有自己的账号和密码,所以默认只监听回环地址,只有本机能连。

- `--listen unix:///PATH` 改在 Unix socket 上提供,权限 0600:只有你这个用户和 root 能连,在本机或经 `ssh -L`。
- `--ts` 另外监听本机的 Tailscale IPv4 地址(100.64.0.0/10),日志按 MagicDNS 域名显示每一个。Tailscale 连接通过宿主机 `tailscaled` 的 LocalAPI(`/localapi/v0/status` 与 `whois`,默认自动找常用 Unix socket,macOS 上还包括 Tailscale.app 的 `ipnport` LocalAPI,也可用 `--tailscaled-socket /PATH` 指定)识别身份:默认只允许这台机器自己的 Tailscale 用户连入(`server.status` 里 `admission: "tailscale_owner"`)。一台机器可以同时跑多个 tailscaled(例如 Homebrew 装的与 Tailscale.app,各在自己的 tailnet 里):连接按它到达的本机 Tailscale 地址找到所属实例,再和该实例自己的用户比较。`--tailnet-allow-identified` 放开给任何 Tailscale 能识别的调用方(`admission: "tailscale_identified"`)。被 tag 标记的主机没有 owner,未登录 Tailscale 的主机也没有 Tailscale 用户,默认 owner-only 会拒绝启动并需要这个参数。放行的调用方在 `server.whoami` 里得到 `tailscale` principal。只有在找不到任何 tailscaled socket(没装,或 socket 不在自动探测的路径上)、且两个 tailnet 参数都没给时,才打印警告并回退为允许任意 tailnet 设备;找到了 socket 却答不上来则拒绝启动。`--tailscaled-socket` 和 `--tailnet-allow-identified` 需要 Tailscale 地址,所以要配合 `--ts`。这只对连到 Tailscale 地址的连接成立:100.64.0.0/10 也是运营商和云上 VPC 的 CGNAT 网段,这个网段里的地址连到局域网地址时,和其他局域网设备一样要 `--allow`。`--ts` 按网段认地址,不是 Tailscale 的网卡有 100.64.0.0/10 的地址时也会被监听,这是已知的限制。
- `--lan` 另外监听本机的局域网地址:不带值时用 `en0` 的局域网 IP,`192`、`172`、`10`、`ipv6`、具体 IP 或 CIDR 选择别的;要多个就重复写 `--lan`。`en0` 没有局域网 IP 时显式指定,例如 `--lan 192` 或 `--lan 192.168.1.5`。
- 局域网地址会被监听,但没给 `--allow` 时局域网设备都连不上;`--allow` 给出允许连入的局域网网段或地址(CIDR 或单个地址,逗号分隔或重复),名单外的局域网连接一律回 403。`--allow all` 放开所有地址。`--allow-for 2h` 让 `--allow` 只在启动后的这段时间里有效(如 `30m`、`2h`),到点后局域网连接回 403,靠 `--allow` 连进来的连接也被关掉,回环和 Tailscale 不受影响;要和 `--allow` 一起用。所以只写 `--lan` 不会放开任何外部访问。

浏览器的握手(带 `Origin`)要用 IP 地址或 `localhost` 作 `Host`,否则回 403,所以把自己域名解析到本机的网页连不进来。`rex` 和 Rex.app 不带 `Origin`,Unix socket 上的连接不检查。

在前台终端运行时,herdrex 为它提供的每个地址打印地址和二维码,包括回环地址;终端够宽时几个二维码并排显示。

```sh
# 只有本机
herdrex --add-host

# tailnet 设备,默认只允许本机 Tailscale 用户,加 --tailnet-allow-identified 放开
herdrex --ts --add-host=studio

# tailnet 设备和一个局域网网段,监听 1234 端口
herdrex --ts --lan --port 1234 --allow 192.168.1.0/24 --add-host

# 本机 192.* 和 10.* 的地址,只有本机能用
herdrex --lan 192 --lan 10 --port 1234

# 本机 192.* 和 10.* 的地址, 允许所有
herdrex --lan 192 --lan 10 --port 1234 --allow all
```

## Rex 插件

```sh
# 一行安装发布二进制并注册 Rex 插件
curl -fsSL https://raw.githubusercontent.com/elonnzhang/Herdrex/main/install.sh | sh && PATH="$HOME/.local/bin:$PATH" herdrex rex install

# 或在已安装 herdrex 后运行:
herdrex rex install                  # 把 herdrex 动作加进 Rex 命令面板
herdrex rex install --key alt+cmd+h  # 同时为 Running Bridges 绑定快捷键
herdrex rex uninstall
```

`herdrex rex install` 把插件（`plugin/init.lua`）写到 Rex server 读取的 `init.lua` 旁边的 `plugins/herdrex/init.lua`，在 `init.lua` 里用 `-- >>> herdrex >>>` 和 `-- <<< herdrex <<<` 包裹一段加载代码，并执行 `rex config reload`。再次运行会覆盖这两处；`uninstall` 会一并移除。命令面板的 `herdrex` 分类下会多出八个动作（标题默认使用简短前缀 `hix:`，并支持通过 `hix`、`hx`、`hrx`、`herdrex` 快捷搜索）:

| 动作 | 作用 |
|---|---|
| hix: Serve Herdr in Rex… | 为本机的 Herdr 或新起的 Herdr 启动桥接（`herdrex --daemon`，用后端的默认端口，被占用时取备用端口），或为 `herdr-core` 启动桥接（`herdrex hc --daemon` 或 `--new`），或在后台启动经 SSH 的桥接（`herdrex --remote ssh://HOST`，日志写到 `~/Library/Logs/herdrex/`），随后提示打开 Rex.app 的 Add Remote Host 对话框 |
| hix: Running Bridges | 列出本机正在运行的桥接；选中一个后可打开对应的 Herdr 或 `hc` TUI、执行 `hc` 终端快捷操作（`hc ls` / `hc ls --all` / `hc rm` / `hc prune`）、添加为 host 或停止它 |
| hix: Stop a Bridge… | 停止一个或全部桥接；由桥接启动的 Herdr 或 `hc` 会随之停止 |
| hix: Open Herdr TUI in a Floating Pane | 在浮动 pane 里运行 Herdr 或 `hc` 的 TUI，本机 `herdrex tmux` 桥接则运行 `tmux attach`（`tmux` 程序由 `opts.tmux` 指定），连到该桥接的服务端；没有桥接时连本机的 Herdr。经 SSH 的桥接只支持 Herdr（经转发的 socket），SSH 上的 `hc` 和 `tmux` 桥接会被拒绝 |
| hix: hc ls | 列出运行中 `herdrex hc` 桥接上的活跃终端 |
| hix: hc ls --all | 列出运行中 `herdrex hc` 桥接上的全部终端（含已退出） |
| hix: hc rm… | 删除运行中 `herdrex hc` 桥接上的已退出终端 |
| hix: hc prune | 清理运行中 `herdrex hc` 桥接上的所有已退出终端 |

如果直接在 `init.lua` 中通过 `require("plugins.herdrex").setup(opts)` 加载 `plugins/herdrex/init.lua`，无参调用 `setup()` 即可工作。可选字段：`bin`（默认 `"herdrex"`）、`herdr`（默认 `"herdr"`）、`hc`（默认 `"hc"`）、`prefix`（默认 `"hix"`）、`path`（默认 `PATH`，前置 `~/.local/bin`、`~/go/bin`、`~/.cargo/bin`、`/opt/homebrew/bin`、`/usr/local/bin` 与 Rex.app server 目录）以及 `key`（默认不绑定快捷键；传入后绑定到 `herdrex_list`）。

无论当前焦点在哪个 session，Rex.app 都在本机执行这些动作，因此启动和列出的都是本机的桥接。浮动 TUI 只能在本机的 session 中打开:在其他 host 的 session 里 pane 会跑在远端，而在 herdrex host 的 session 里它本身就是一个 Herdr pane，Herdr 不允许嵌套运行。

这些动作调用的命令也可以单独使用:`herdrex ls [--json]` 列出本机正在运行的桥接，包含运行模式是前台还是后台 daemon（JSON 中为 `"daemon": true|false`，表格中为 `MODE` 列；每个桥接记录在 `$XDG_STATE_HOME/herdrex/bridges` 下），`herdrex restart [PID... | --all]` 用当前二进制重启后台 `--daemon` 桥接，`herdrex stop PID... | --all` 像 Ctrl+C 一样停止它们，`herdrex rex hc ls [--all] | focus TERMINAL | rm TERMINAL... | prune` 则用来查看、聚焦跳转或清理运行中 `herdrex hc` 桥接上的终端（未启动 `herdrex hc` 时直接报错提示）。

## 新建终端的 Rex 环境变量

通过桥接新建的终端（viewer 除外）会带上 `REX_SERVER`、`REX_SESSION`、`REX_BLOCK`，终端里直接运行 `rex` 命令就能连到桥接，不用再加 `-S`。新建时在 `env` 里显式设置的变量优先，`TERM_PROGRAM` 保留各后端自己的值。block 的 ID 是预分配的，经桥接新建的会话也有预分配的 ID，都与 Rex 返回的 ID 一致，并持久化在后端里（Herdr metadata token、hc 终端标签、tmux 用户选项），桥接重启后不变。

## 通知

pane 里的 agent 需要处理(blocked)或完成(done)时,桥接给 Rex.app 发 `desktop_notification`,由 Rex.app 弹系统通知。`--notify=false` 关闭。

## 限制

- **Herdr 后端（`herdrex`、`herdrex --remote`）**：Herdr 没有浮动层，浮动 pane 仅保存在桥接内存里，重启后回到平铺；新建 pane 支持 `cwd`、`env`、`path_prepend`、`theme` 与 `initial_input`，忽略自定义 `command` / `shell` 选项；没有 detached block 和 Lua 脚本，对应 Rex 方法会失败。
- **`herdr-core` 后端（`herdrex hc`）**：分屏比例、焦点、缩放与浮动层保存在覆盖层并尽力持久化到 `hc` 核心文档（`doc.set("herdrex")`）；新建终端支持命令、环境变量、工作目录、主题、初始输入以及真实退出码；远端终端文件上传经 `terminal.put` 写入（单文件上限 8 MiB）。同样不支持 detached block、关闭撤销（`undo_close`）、Lua 脚本或 `split:` 锚点。
- **tmux 后端（`herdrex tmux`）**：浮动层在 tmux 里是单独的 window，重启后仍在，tmux 客户端也看得到；新建 pane 支持命令、环境变量和工作目录。tmux 没有 detached block 和 `split:` 锚点，block 不能离开 window 存在。

## 开发

用 `sh scripts/check.sh` 构建,运行 `go vet` 和离线测试。报告 bug 和提交 PR 的流程见 [CONTRIBUTING.md](CONTRIBUTING.md)(英文)。

## 文档

- [使用说明](docs/USAGE.md)介绍本地与远端用法、监听方式和常见问题。
- [能力差异矩阵](docs/capacity.md)逐条对比 Rex、Herdr、hc、tmux 在 Rex 1.0.1 的 102 个 API、1.1 新增能力、启动参数、事件与数据面上的支持情况及演进路线。
- [Herdr 方法表](docs/ref/herdr-methods.md)和 [Rex 方法表](docs/ref/rex-methods.md)列出 API 字段。
- [架构](docs/ARCHITECTURE.md)说明 backend 层:每个 Rex 调用一个 Go 方法、共用的 Common,以及 Herdr、hc、tmux 三个后端。
- [Rex 中文文档](https://rex-docs-zh.vercel.app/)是 Rex 官方文档的中文版。

## 许可证

[MIT](LICENSE)
