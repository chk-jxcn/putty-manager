# PuTTY Manager

给 PuTTY 加了一个 Web 管理器：每个（用本源码编译的）PuTTY 窗口连接目标后都会自动在管理器登记，人可以在浏览器里看/操作，Agent 可以通过 HTTP API、MCP 或命令行驱动它们。

## 组成

| 部分 | 位置 | 作用 |
|------|------|------|
| 修改后的 PuTTY 0.85 | `windows/mgrlink.c`、`windows/window.c`、`terminal/terminal.c` 等（源码用 git 管理，见下文「源码与升级」） | 启动后通过本机回环 TCP 向管理器登记；上报输出、状态、标题；执行管理器下发的输入/截屏/窗口命令；把窗口放到指定虚拟桌面 |
| 管理器 `puttymgr.exe` | `puttymgr/`（Go，仅标准库，单文件，内嵌 Web UI） | HTTP API + Web UI + MCP 服务 + 命令行客户端；保存所有会话输出 |

## 目录与编译

```
<install>\
  src\     本源码（PuTTY + puttymgr\）
  build\   CMake 构建目录（首次编译自动生成）
  bin\     putty.exe、puttytel.exe、puttymgr.exe
  log\     会话日志（从 bin 运行的管理器默认 log_dir）
```

```bash
<install>\src\build.cmd            # 编译全部并安装到 bin（管理器在运行则自动重启）
<install>\src\build.cmd -NoPutty   # 只编译管理器
<install>\src\build.cmd -NoManager # 只编译 PuTTY
```

需要 VS2022（C++）、CMake、Go。正在运行的 PuTTY 窗口会锁住 `putty.exe`，脚本会把旧文件改名为 `putty.exe.old-<时间>` 再复制新文件，下次编译时清理。

## 运行

```bash
puttymgr.exe start        # 后台启动（无控制台窗口），任务栏右下角出现托盘图标
puttymgr.exe stop         # 退出管理器（PuTTY 窗口保持打开，下次启动自动重新登记）
puttymgr.exe restart
puttymgr.exe autostart on # 登录 Windows 时自动在后台启动（HKCU Run 键；off 关闭）
puttymgr.exe token        # 随时查看 token
puttymgr.exe mcp-config   # 打印给 Claude Code 等 Agent 用的 MCP 配置
puttymgr.exe serve        # 前台运行（调试用，输出打印在终端）
```

开机自动启动写入的命令是 `puttymgr.exe start --boot`：刚开机时系统很忙，管理器偶尔会在启动阶段异常退出，`--boot` 会在它头 2 分钟内出错退出时重新启动（最多 5 次，间隔 5/10/20/40 秒，记录在 `manager.log` 里以 `autostart:` 开头的行），正常运行 2 分钟、被 stop/restart 或已有管理器在运行时就结束，不会常驻。

在资源管理器里**双击 `puttymgr.exe`** 也可以：没在运行就后台启动，已在运行就直接打开 Web 管理器。

界面（Web UI、托盘菜单）只有英文。

**托盘图标**（PuTTY 图标）：左键单击打开 Web 管理器；右键菜单：
- Sessions（点击在 Web 管理器中打开该会话）、New PuTTY window...
- Copy API token、Copy MCP setup command
- Edit config.json、Open config folder / Open log folder
- Start with Windows（勾选切换）
- Quit manager

鼠标悬停显示在线会话数。后台运行时的日志写到配置文件夹里的 `manager.log`。

- 配置文件夹：默认是 `puttymgr.exe` 所在文件夹的上一级下的 `config`（即 `<install>\config`），可用 `puttymgr --config <文件夹> ...` 另行指定。里面有 `config.json`（全部设置和 token）、`link.txt`、`archive\`、`manager.log`。日志默认在它旁边的 `log\`，下载在 `download\`。不使用任何环境变量。

## 文件传输（rz / sz，ZMODEM）

远程主机需要安装 lrzsz（`rz`/`sz`）。

- **在终端里直接用**（PuTTY 窗口或 Web 终端都行）：
  - `sz 文件…`：自动接收到下载目录（设置 `download_dir`，默认 `<install>\download`），同名文件不会被覆盖（自动编号），远程文件名会做安全处理。
  - `rz`：弹出 Windows 选择文件对话框，选好后自动发送；取消对话框即取消 rz。
  - 传输期间终端里显示一行进度，不会出现乱码；结束后显示结果并恢复提示符。传输中在 PuTTY 窗口按任意键即取消传输。托盘会提示传输结果。
- **Web**：工具栏 **Upload…**（选择本机文件，发到远程 shell 的当前目录）、**Download…**（输入远程路径，保存到下载目录，并给出下载链接）。
- **Agent**：MCP `upload_file` / `download_file`，HTTP `POST /api/sessions/{id}/upload|download`，命令行 `puttymgr upload <id> 文件… --dir 远程目录`、`puttymgr download <id> 远程文件… --to 本地目录`。会话需要在 shell 提示符下；用户自己的会话同样受 agent 权限开关约束。
- 速度（本机 WSL 测试）：下载约 36 MB/s，上传约 9 MB/s；校验全部一致（包括所有字节值、空文件、中文和空格文件名）。
- 可在设置里关闭 `zmodem_enabled`（终端里的 rz/sz 不再由管理器处理；Agent 的上传下载不受影响）。

## 归档（Archive）

- 窗口已关闭（exited）的会话不再出现在左侧列表，自动进入归档。点击顶部 **Archive** 按钮查看全部历史会话。
- 可按 **关键字**（ID、名称、主机、用户、标题）、**主机 / IP**、**时间范围**（精确到分钟）和 **日志内容** 搜索；日志搜索列出匹配的行（高亮）和写入时间，点击时间打开该时刻前 1 分钟到后 5 分钟的日志；设置了时间范围时，Log 按钮只打开该时间段。
- 每行可 **↻ Reconnect**（用原来的参数重新打开窗口，会话 ID 不变，旧日志会接在一起）、**Log**（在新标签页查看完整日志）、**Delete**（删除归档记录，可选同时删除日志文件），以及该会话的 agent 控制开关。
- 归档保存在配置文件夹的 `archive\`，管理器重启后仍在；默认永久保留（设置 `archive_keep_days`，单位天，0 = 永久）。日志文件不再自动删除（见下面的「月度归档」）。管理器没运行时关掉的窗口也会进归档（下次启动时补记）。
- 密码只在内存中：管理器重启后再从归档重连，需要在终端里输入密码（或 API 传 `password`）。
- Agent：`search_archive`、`read_archived_log`、`reconnect_session`（可用归档 ID）；命令行 `puttymgr archive [关键字] --host --from --to --text`。删除归档和修改归档开关只能由你在 Web 上操作。

## PuTTY 如何找到管理器

按顺序：
1. 命令行 `-mgr-url`（管理器自己启动的窗口会带上）；
2. PuTTY 设置 **Connection → PuTTY Manager → Manager URL**（随会话或 Default Settings 保存到注册表），格式 `pmgr://<token>@127.0.0.1:8766`。在 Web 的 Settings → Network & security → PuTTY Manager URL 或托盘菜单「Copy PuTTY Manager URL」复制；
3. `putty.exe` 所在文件夹上一级的 `config\link.txt`（`bin\putty.exe` 不用任何设置就能找到）。

URL 里的 token 是固定的（`config.json` 的 `link_token`），管理器重启后不变。

## 源码与升级

`<install>\src` 是 git 仓库：
- 分支 `upstream`：官方 PuTTY 源码（标签 `putty-0.81`、`putty-0.85`，直接来自官方发布包，已核对 SHA-512）。
- 分支 `main`：在官方源码上依次提交「原有的本地修改」（关闭的会话标题保留会话名；连接错误显示在标题而不弹窗；主机密钥对话框 Accept 在 Cancel 前）和「PuTTY Manager」，再合并 0.85。
- 查看全部定制：`git diff putty-0.85 main -- . ':!puttymgr'`。
- 以后升级：把新版发布包内容提交到 `upstream`（打标签），再 `git checkout main && git merge upstream`，解决冲突后用 `build.cmd` 编译。

## Agent 控制权限

- 每个会话有一个 **agent control** 开关（Web 会话列表每行最前面）。Agent 打开的窗口默认打开；你自己打开的 PuTTY 默认关闭。
- 开关关闭时，Agent 第一次读取或操作这个会话（看屏幕、读输出、输入、exec、窗口操作、重连、关闭…），PuTTY 会弹出对话框，写明是哪个 Agent（MCP 客户端名称 / `X-Agent-Name`）、从哪里来（地址、MCP 还是 HTTP）、要做什么。默认按钮是 **No**，误按回车不会放行。Agent 的请求会一直等你回答，最长等 `consent_timeout_seconds`（默认 10 分钟，可在设置里改；Agent 也可以先调 `request_access` 自己指定 `timeout_ms`）。对话框文字下方有一条进度条，从满到空显示还剩多少时间，下面写着剩余的分秒。超时、或者 Agent 取消请求、断开连接，对话框就自动关闭（视为没有授权）。对话框出现在你当前所在的桌面，不会切换桌面。
- 选 Yes：开关自动打开，之后所有 Agent 都可以直接使用这个会话。选 No：这个 Agent 对这个会话的请求直接被拒绝，不再弹窗，直到你在 Web 上切换一次开关。
- 开关状态保存在 PuTTY 进程里，管理器重启后不会丢失。
- 只有你（Web UI）能改开关。Web UI 和托盘使用独立的 **web token**（`config.json` 的 `web_token`，从托盘打开 Web 会自动登录），Agent 用的是 API token，看不到 web token，也不能修改开关。用 API token 打开 Web 页面时，页面顶部会提示并锁住开关。
- 这是防止 Agent 误操作你自己窗口的确认机制，不是沙箱：以同一 Windows 用户运行的程序仍可读取 `config.json`。

## 命令审阅（Reviewer）

可以让一个或多个 Agent 担任**审阅者**，审查其它 Agent 输入的命令：

- 审阅者调用 `start_review`，指定要审阅的会话（会话 ID 列表，或 `*` 表示全部会话，包括之后新开的）。之后它循环调用 `next_review` 领取待审内容、`submit_review` 给出通过或拒绝。
- 有审阅者的会话里，其它 Agent 的所有输入（`send_input`、`exec_command`、上传下载、打开会话时的自定义登录步骤）都会先交给**全部**审阅者。**所有审阅者都通过**才发送到 PuTTY；任何一个拒绝就不发送，发送命令的 Agent 会收到每个审阅者的拒绝理由。
- 审阅者领取的内容包括：谁发的、要输入的每一条命令、这个会话自上次以来的输出、当前屏幕、这个会话最近的命令和结果。
- 发送命令的 Agent 的调用会一直阻塞到审阅结束，结果里带 `review` 字段；同一个会话一次只审一条，所以命令按顺序执行。要连续执行多条命令，可以用 `exec_command` 的 `commands` 一次提交，整批审阅一次后依次执行（失败就停）。
- 审阅者在 `review_timeout_seconds`（默认 5 分钟）内没回答，按拒绝处理；超过 `reviewer_idle_seconds`（默认 3 分钟）没有领取任务的审阅者会被自动移除。
- **审阅者只能看、只有否决权**：担任审阅者的连接（MCP 按会话区分，HTTP 按 `X-Agent-Name` 区分）是只读的。它可以查看会话（屏幕、输出、等待输出、保存输出、归档、命令日志、设置）并通过或拒绝，但不能输入、打开、关闭、重连、调整大小、改名，也不能改设置，这些请求一律返回 403 或 MCP 错误。`reviewer_id` 只有发起 `start_review` 的那个连接能用。要操作需要换一个连接，或者先调用 `stop_review`。
- **人工审阅**：审阅者判断不了风险，或者命令有风险但看起来合理时，可以调用 `request_human_review` 请你来审。PuTTY 会弹出对话框，显示要执行的命令和审阅者的问题，下面有一个输入框，可以写原因或者给以后这类审阅的规则。你点 **Approve** 或 **Reject**，结果和你写的内容都会发回给审阅者。由审阅者决定是否把你写的内容转告给发命令的 Agent，其他 Agent 在命令日志里也看不到这段内容。
  - 默认 `human_review_timeout_seconds`（5 分钟）内不回答，按驳回处理。对话框下方有进度条和剩余时间。
  - **你一点进输入框，倒计时就停止**，不再超时，直到你点通过或驳回。
  - 你驳回或者超时之后，审阅者只能驳回；你通过之后，审阅者仍然可以驳回。
  - 发命令的 Agent 断开连接时，对话框会自动关闭。
- 单独的 **Ctrl-C 不审阅**，保证随时能中断失控的命令。你自己在 PuTTY 或 Web 里输入的内容也不审阅。
- Web 会话列表里，有审阅者的会话显示 **reviewed** 标记，鼠标悬停可以看到审阅者名字。

**命令日志**：所有 Agent 输入的命令（不管是否审阅：谁、什么时候、什么命令、审阅结果、执行状态、退出码和输出末尾）、每次审阅和每个审阅者的决定、审阅者的开始和停止，都写在 `<log_dir>\commands\commands-YYYY-MM-DD.jsonl`。审阅者可以用 `command_history`（或 `GET /api/commands`）按会话、Agent、主机、时间、命令内容查询以前的执行情况。

## 设置

Web UI 右上角 **Settings**，或 Agent 通过 `GET/PATCH /api/settings`、MCP `get_settings` / `update_settings`、命令行 `puttymgr settings [key=value ...]` 修改，四种方式改的是同一份 `config.json`。设置项自带说明（类型、范围、单位、默认值、是否需重启），Web 表单就是按这些说明生成的。

| 分组 | 设置 |
|------|------|
| General | `putty_path`、`default_desktop`（默认 2，-1 = 当前桌面）、`hostkey_policy`、`keep_exited_seconds`、`remember_passwords`、`autostart` |
| Logs | `log_enabled`、`log_dir`、`log_rotate_mb`（默认 10）、`log_rotate_daily`（默认开）、`log_compress`（默认开，gzip）、`log_keep_files`、`log_session_max_mb`（默认 500）、`log_index_period`（全文索引按 `month` 或 `year` 分库，默认 month） |
| Agent | `output_buffer_mb`、`exec_prompt`、`exec_timeout_ms`、`exec_idle_ms`、`consent_timeout_seconds`、`review_timeout_seconds`、`reviewer_idle_seconds`、`human_review_timeout_seconds` |
| Network & security | `listen`、`link_port`（这两项需重启管理器，Web 里有「Restart manager now」按钮，或 `POST /api/restart`）、API token（Agent 用）、web token（你用，Agent 看不到） |

除 `listen`/`link_port` 外都立即生效。修改 `log_dir` 后，正在写的日志马上切到新目录。

**大小控制**：除了按大小/每天轮转和 gzip 压缩外，还有**单个会话上限** `log_session_max_mb`（默认 500 MB，按磁盘占用计算）：超过后删除该会话最旧的分段，但始终保留第一段（登录和开头的上下文），这样一个刷屏的会话不会把其它会话的历史挤掉；当前写入的文件最多到上限的一半就会轮转。

**时间索引**：每个日志分段旁边有一个很小的 `.idx` 文件（每 10 秒或每 64 KB 记录一次「时间 → 位置」）。因此可以只读取某个时间段的日志（`/log?from=2026-12-15 14:00&to=2026-12-15 14:10`），日志搜索的每条结果都带时间，按时间筛选也能精确到行（精度约 10 秒）。

**全文索引**：结束的日志分段（轮转后，或会话结束时）会在后台写入 SQLite 全文索引（FTS5，trigram），放在 `<log_dir>\index\logs-YYYY-MM.db`（设置 `log_index_period` 为 year 时是 `logs-YYYY.db`）。数据库里只有日志内容（去掉转义码的行、所属会话、时间），没有别的数据。
- 按子串匹配，不区分大小写，3 个字符以上走索引（IP 片段、单词的一部分、中文都能搜到）；1~2 个字符的搜索和还没进索引的分段（例如正在写的当天日志）照旧直接扫描文件，所以结果和不用索引时完全一样。
- 索引只是加速：数据库不存在、损坏或打不开时管理器照常启动，搜索改为扫描文件；删掉 `index\` 文件夹后会在后台自动重建。
- 过去月份的数据库会合并索引段、压缩体积；数据库永久保留。

**日志搜索**（没有索引的部分）：先在原始字节里粗筛，只清理命中行的转义码，并用多核并行解压；实测约 250 MB 原始日志 0.3 秒搜完。

**月度归档**：日志不再按天数或总大小删除。上个月及更早结束的日志分段（连同 `.idx`）每小时检查一次，合并进 `<log_dir>\archive\logs-YYYY-MM.zip`，然后删除散落的文件。查看、下载、搜索、重连后接着写都直接读 zip 里的内容，不需要解压。zip 永久保留；在 Web 上删除归档并选择同时删除日志时，会从 zip 和索引里一起删掉。

**日志文件**：`<时间>_<会话ID>_<主机>.log` 是正在写的文件；轮转后变成 `.001.log.gz`、`.002.log.gz`…，会话结束（窗口关闭）时当前文件也会压缩。`GET /api/sessions/{id}/log` 和「Save output」会把所有分段解压后按顺序拼起来；`GET /api/sessions/{id}` 的 `log_files` 列出全部文件。管理器启动时会压缩上次遗留的未压缩日志（只处理符合命名规则的文件，`saved\` 目录不动）。

## 重新连接

断开的会话可以在**同一个会话 ID** 下重连，Agent 不用新建连接（Web 的「↻ Reconnect」、`POST /api/sessions/{id}/reconnect`、MCP `reconnect_session`、`puttymgr reconnect <id>`）：

- 窗口还在（状态 closed / error）：PuTTY 在原窗口里重启会话（相当于菜单里的 Restart Session），通过 `-pwfile` 传入的 SSH 密码会自动复用。
- 窗口已关闭（状态 exited）：按原来的参数重新打开窗口（放回原来的桌面），并绑定到原来的会话 ID，输出偏移和日志接着之前的。
- 登录提示用记住的（仅在内存中）或请求里给的用户名/密码自动应答；telnet 等终端登录会重新执行自动登录步骤。
- 仍在连接中的会话需要 `force: true`（用于卡住的会话：先断开再连）。`POST /api/sessions/{id}/disconnect` 只断开连接、保留窗口。
- 管理器启动的窗口如果连不上（比如主机名无法解析），不会在你的桌面弹错误框，错误原因直接由 API 返回。
- 管理器只监听 `127.0.0.1`；所有 API 都要 `Authorization: Bearer <token>`。
- 只有用本源码编译出的 `Release\putty.exe` 才会登记；你现在已经打开的旧 PuTTY 窗口不会出现。管理器后启动也没关系，PuTTY 每 3 秒会重试连接，管理器重启后会自动重连并保持原来的会话 ID。

## 功能对照

1. **保存输出**：所有输出实时写入 `logs\`；`GET /output?since=` 按偏移读取纯文本（去掉转义序列、处理回车覆盖）；`POST /save` 另存到指定文件；Web UI「保存输出」直接下载。
2. **输入键/字符串**：`POST /input` 支持 `text`、`line`（自动回车）、`keys`（`Ctrl-C`、`Up`、`F5`、`Shift-Tab`…，按终端当前模式生成正确序列）、`paste`、`seq`。Web UI 里点击终端即可直接用键盘（支持中文输入法）。
3. **抓取当前终端显示**：`GET /screen` 返回 PuTTY 实际屏幕内容（文本 + 光标，可带颜色和回滚行）；Web UI 实时彩色显示。
4. **新建连接**：`POST /api/sessions`，真实窗口出现在桌面上；SSH 密码通过一次性私有文件交给 PuTTY（不出现在命令行），telnet/串口自动应答 login/password 提示；不给密码则由用户在窗口里输入。首次连接默认自动信任主机密钥（避免弹窗卡住 Agent），密钥变化仍会弹窗。
5. **列出会话**：`GET /api/sessions`，含状态（connecting / auth / connected / hostkey / error / closed / exited）、所在桌面、PID、标题等。
6. **指定虚拟桌面**：新建时 `desktop: 2`；已有窗口可 `POST /window {"action":"desktop","desktop":3}` 移动。窗口在后台放到目标桌面，**不会切换你当前的桌面，也不抢焦点**；只有显式的 `focus`（Web UI「显示窗口」）才会切过去。Windows 10 上目标桌面不存在会自动创建。

给 Agent 的额外便利：`exec`（输入命令→等提示符→只返回该命令输出，可带退出码）、`wait`（等正则出现或输出静默，可匹配屏幕）、会话可起名字代替 ID、`/api/docs` 自带完整说明（即 `AGENTS.md`）。

## 已知限制

- SSH 已在真实服务器上验证了登记、等待登录提示和原窗口重连；带密码的 SSH 登录（`-pwfile`）及登录后的 exec 尚未在真实服务器上测试。telnet 路径（自动登录、exec、重连、日志轮转）用模拟服务端完整测试过。
- PuTTY 弹出模态对话框（如主机密钥确认）期间，该窗口不响应管理器命令（API 会超时并提示）。
- 自动创建虚拟桌面依赖未公开接口，只支持 Windows 10；Windows 11 上请先手动建好桌面（放置/移动窗口本身两者都支持）。
- 调试：在配置文件夹里建一个空文件 `link-debug`，之后启动的 PuTTY 会把连接过程写到配置文件夹的 `tmp\link-<pid>.log`；PuTTY 的 Event Log（标题栏右键）也会记录连接状态。`-mgr-off` 可禁止某个 PuTTY 登记。Web 页面顶部会提示没有连上管理器的 PuTTY 窗口。
