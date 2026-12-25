# PuTTY Manager — agent guide

PuTTY Manager (`puttymgr.exe`) drives real PuTTY windows on the user's Windows
desktop. Every PuTTY window (modified build) registers itself with the manager,
whether the user opened it or you did. You can list sessions, type into them,
read their output/screen, open new ones (optionally on another virtual desktop
so the user's work is not disturbed) and save their output.

Three ways in, all equivalent:

| Interface | Use when |
|-----------|----------|
| **MCP** `POST http://127.0.0.1:8765/mcp` | your agent supports MCP (tools are self-describing) |
| **CLI** `puttymgr <cmd>` | you only have a shell; reads the token from config automatically |
| **HTTP** `http://127.0.0.1:8765/api/...` | anything else |

Is it running? `curl http://127.0.0.1:8765/api/health` (no token needed). If
not: `puttymgr start` (detached, tray icon; `stop`/`restart` likewise — PuTTY
windows survive and re-register with the same ids).

Auth: `Authorization: Bearer <token>` (or `?token=` for EventSource). Get the
token with `puttymgr token`. MCP setup: `puttymgr mcp-config`. Identify
yourself with an `X-Agent-Name: <your name>` header (MCP clients are named
from `initialize` automatically; the CLI sends "puttymgr CLI") — the user sees this name when asked for permission.

## Golden rules

0. **Windows the user opened are theirs.** Every session has
   `agent_control`. It is `true` for windows you (any agent) opened and
   `false` for windows the user opened. With `false`, your first request
   that reads or controls the session (screen, output, input, exec, wait,
   window, save, reconnect, close ...) makes PuTTY show the user a dialog
   naming you, where you come from and what you asked for. Your request
   **blocks until they answer**, for up to the `consent_timeout_seconds`
   setting (10 minutes by default). To choose the limit yourself, call
   `request_access` first (`timeout_ms`). If you cancel or disconnect
   the waiting request, or the limit passes, the dialog closes. Allow →
   `agent_control` becomes `true` and the request proceeds. Deny or no
   answer → HTTP 403 / MCP error saying so; a denial sticks for that
   session until the user flips its switch in the web UI. Don't retry in
   a loop — tell the user.
   Listing sessions and `GET /api/sessions/{id}` never ask. Only the user
   (web UI) can change `agent_control`.

1. **Don't disturb the user.** New windows go to **virtual desktop 2** by
   default (config `default_desktop`), whichever desktop the user is on — just
   omit `desktop`. Leave `activate` false (default). Nothing the API does
   switches the user's virtual desktop except `window action=focus`.
2. **Prefer `exec`** for shell commands: it types the command, waits for the
   prompt and returns only that command's output (+ exit code with
   `exit_code: true` on POSIX shells).
3. For interactive/full-screen programs (vi, top, menus, installers, password
   prompts) use `input` + `wait` (`target: "screen"`) + `screen`.
4. Output offsets: every input returns `since` (output byte offset before your
   input). `output` and `wait` default to "since my last input", so the normal
   pattern is: send → wait → read. Keep `next` from a read to continue later.
5. Session ids are `s1`, `s2`, ... You can give sessions a `name` and use it
   anywhere an id is accepted.
6. **A session dropped? Reconnect it, don't open a new one:** `reconnect`
   keeps the session id, output offsets and log (see below). Sessions whose
   window has exited leave the live list and go to the **archive**; find
   them with `search_archive` (date, host/IP, log text) and reconnect them by
   id — even after a manager restart. Passwords are not kept across manager
   restarts: pass `password` when reconnecting an archived session.
7. Check `state`: `connecting`, `auth` (PuTTY waits for login input —
   `pending_prompt` shows the prompt), `connected`, `hostkey` (a host-key dialog
   is open in the window; the API cannot answer it — open with
   `hostkey: "accept-new"`, the default, to avoid it), `error`, `closed`,
   `exited` (window gone; output still readable/saveable).
8. **Reviewed sessions.** A session whose `reviewers` list is not empty has
   reviewer agents. Everything you type there (input, exec, file
   transfers, custom login steps) is held until **every** reviewer
   approves; your call blocks meanwhile (up to `review_timeout_seconds`,
   default 5 minutes), then runs, and its result carries
   `review: {id, outcome, reviewers, decisions}`. A rejection (or a
   reviewer that does not answer in time) is HTTP 403 / MCP error with each
   reviewer's reason, and nothing was typed: fix the command or ask the
   user, don't resend it unchanged. Send one command at a time and wait for
   its answer; to run several, send them together as an exec batch
   (`commands: [...]`, one review). A bare Ctrl-C is never held back.

## Reviewing other agents' input

An agent can act as a reviewer:

1. `start_review {sessions: ["*"] | ["s3", ...], name?}` → `{id, ...}` (your
   `reviewer_id`). `*` covers all sessions, also ones opened later. Call it
   again with `reviewer_id` to change the sessions.
2. Loop: `next_review {reviewer_id, wait_ms?}` blocks up to `wait_ms`
   (default 30000, max 120000) and returns `{reviews: [...]}`. Each review
   has `id`, `session`, `agent` (who sent it), `kind` (input | exec | upload
   | download | login_steps), `commands` (exactly what would be typed; an
   exec batch lists every command line), `output` (session output since you
   last saw it, with `output_from`/`output_next` offsets for `read_output`),
   `screen` and `recent_commands` (the latest agent commands in that
   session with their results).
3. `submit_review {reviewer_id, review_id, approve, reason}`. A rejection
   needs a reason; the sending agent gets it. The input runs only when every
   reviewer approved.
   **Ask the user** only when you cannot tell whether the input is risky,
   or it is risky but reasonable for the task:
   `request_human_review {reviewer_id, review_id, question, timeout_ms?}`.
   PuTTY shows the user the commands and your question; they approve or
   reject and may write a note (a reason, or a rule for reviews like this).
   The call blocks until they answer (default limit
   `human_review_timeout_seconds` = 300; no answer = reject; the timer
   stops once the user starts writing a note) and returns
   `{decision: approve|reject|timeout|cancelled|error, note}`. Then submit
   your own decision: after reject or timeout you can only reject. The
   note is for you; quote it in your `reason` only if the agent should
   see it (other agents cannot read it in `command_history`), and keep the
   rules the user gives you.
4. `stop_review {reviewer_id}` when done (reviews still waiting for you are
   rejected).

**A reviewer only watches and vetoes.** While a connection holds the
reviewer role (MCP: the same MCP session; HTTP: the same `X-Agent-Name`) it
is read-only: it can list and read sessions (screen, output, wait, save
output, archive, command history, settings) and approve or reject, but it
cannot type into, open, close, reconnect, resize, rename or reconfigure
anything (HTTP 403 / MCP error). Only that connection can use its
`reviewer_id`. Use a different connection to act, or `stop_review` first.

Poll `next_review` at least every `reviewer_idle_seconds` (default 180) or
you are dropped. Keep your own notes of what ran; `command_history` reads
the command log (below) for anything older. The user's own typing (in
PuTTY or the web UI) is never reviewed.

**Command log.** Every command agents type into sessions (reviewed or not:
who, what, when, review, status, result with exit code and output tail),
every review and decision, and every reviewer start/stop is written to
`<log_dir>\commands\commands-YYYY-MM-DD.jsonl`. Search it with
`command_history` / `GET /api/commands`.

## Typical flows

```bash
# open on desktop 2, wait until logged in, run commands
puttymgr open 10.0.0.5 --user root --password 'pw' --name web1 --wait   # lands on desktop 2
puttymgr exec web1 "uname -a" --exit-code
puttymgr exec web1 "systemctl status nginx --no-pager"

# interactive
puttymgr line web1 "sudo -i"
puttymgr wait web1 "[Pp]assword" --timeout 5000
puttymgr line web1 "pw"
puttymgr keys web1 Ctrl-C
puttymgr screen web1

# telnet / serial console with automatic login
puttymgr open 10.0.0.9 --proto telnet --user admin --password admin --wait-pattern '[>#] ?$'
puttymgr open COM3 --proto serial --sercfg 115200,8,n,1,N
```

## HTTP API reference

All bodies are JSON. Errors: `{"ok":false,"error":"..."}` with 4xx (409 = the
PuTTY window is gone).

### Sessions
- `GET /api/sessions[?all=1]` → `{sessions:[Session]}` — live sessions; `all=1` adds exited ones still in memory
- `GET /api/sessions/{id}` → `{session, window}` (window: desktop, visible, minimized, foreground, rect)
- `PATCH /api/sessions/{id}` `{name}` → rename; `{agent_control}` is user-only (403 for agents)
- `GET /api/whoami` → `{Role: "agent"|"user", Name, Via, Addr}` — how the manager sees you
- `DELETE /api/sessions/{id}[?force=1][&remove=1]` → close the window (no confirmation dialog); `force` kills the process; `remove` forgets it
- `POST /api/sessions` → open a new PuTTY window:

```json
{
  "host": "10.0.0.5", "port": 22, "protocol": "ssh",
  "username": "root", "password": "secret",
  "saved_session": "", "name": "web1",
  "desktop": 2, "activate": false, "hostkey": "accept-new",
  "serial_config": "115200,8,n,1,N", "extra_args": ["-i", "C:\\keys\\id.ppk"],
  "cols": 120, "rows": 40,
  "wait_connected": true, "wait_pattern": "[$#] $", "timeout_ms": 30000,
  "autologin": true, "login_prompt": "(?i)login:\\s*$", "password_prompt": "(?i)password:\\s*$",
  "login_steps": [{"expect": "[$#] $", "line": "sudo -i"}, {"expect": "(?i)password", "line": "secret"}]
}
```
  - `protocol`: ssh (default) | telnet | serial | raw | rlogin. For serial, `host` is the port (COM3).
  - SSH passwords are given to PuTTY through a short-lived private file (never on the command line). Omit `password` to let the user type it in the window.
  - For non-SSH protocols `username`/`password` answer the login/password prompts automatically.
  - `login_steps` run after connecting (any protocol): wait for `expect`, then send `line` (+Enter) / `text` / `keys`.
  - `desktop`: 1-based virtual desktop; omitted/0 = `default_desktop` from config (2); -1 = the user's current desktop. Missing desktops are created (Windows 10). The window appears there without switching the user's view or taking focus.
  - Response: `{session, command, autologin, waited, screen}` — `screen` is the screen text after waiting.

### Input
`POST /api/sessions/{id}/input` — any one of, or `seq` for an ordered list:
```json
{"line": "ls -la"}                      // type + Enter
{"text": "abc"}                         // type only
{"keys": ["Ctrl-C", "Up", "Enter"]}     // named keys
{"paste": "multi\nline"}                // paste (bracketed paste aware)
{"raw": "\u001b[A"}                     // bytes as-is
{"seq": [{"text":"vi x"}, {"key":"Enter"}, {"sleep_ms":300}, {"keys":["i"]}]}
```
Key names: `Enter Tab Esc Backspace Space Up Down Left Right Home End Insert
Delete PageUp PageDown F1..F20`, single characters, modifiers `Ctrl- Alt- Shift-`
(`Ctrl-C`, `Alt-x`, `Shift-Tab`, `^D`), telnet/SSH specials `Break EOF AYT IP
Ping Rekey`. Arrow/function keys follow the terminal's current mode. Response:
`{ok, since}`.

### Reading
- `GET /api/sessions/{id}/screen[?scrollback=N][&attrs=1][&format=text]` → `{text, screen:{lines, cx, cy, cols, rows, alt_screen, title, ...}}`
- `GET /api/sessions/{id}/output?since=<offset|last_input|-N>[&format=text|ansi|raw][&max_bytes=N]` → `{text, since, next}` (text has escape codes removed; CR/backspace overwrites applied)
- `GET /api/sessions/{id}/log[?format=raw][&from=&to=]` → saved output as a download; `from`/`to` (YYYY-MM-DD HH:MM or RFC3339) return only what was written in that range (precision ~10 s)
- `POST /api/sessions/{id}/save` `{path?, format?: "text"|"raw", since?, append?}` → `{path, bytes}`

All output is also logged continuously (setting `log_dir`, default `<install>\log\`), rotated by size/day and gzip-compressed; finished parts of past months are merged into `log\archive\logs-YYYY-MM.zip`, and finished parts are indexed for full-text search (`log\index\`). Nothing is deleted by age. `log` / `save` join all parts transparently, wherever they are. `GET /api/sessions/{id}` lists them in `log_files`.

### Reconnect
- `POST /api/sessions/{id}/reconnect` `{force?, password?, wait?=true, timeout_ms?=30000, desktop?}`
  → `{session, method: restart|relaunch, waited, login, screen, since}`
  - window still open (state `closed`/`error`): restarts in place; window gone (`exited`): reopens it with the original parameters, bound to the same id.
  - login prompts are answered with the remembered (memory only) or given username/password; `waited` is `connected`, `waiting for login input: ...`, etc.
  - still connected → 409 unless `force: true` (drops the connection first; use for hung sessions).
- `POST /api/sessions/{id}/disconnect` → drop the connection, keep the window.

### Archive (exited sessions)
- `GET /api/archive?q=&host=&from=YYYY-MM-DD&to=YYYY-MM-DD&text=&limit=&offset=` → `{sessions:[{id, name, proto, host, port, user, title, created_at, exited_at, agent_control, log_files, log_bytes, reconnectable, matches:[{line}], match_count}], total, matched, offset, partial}` (page with `offset`/`limit`)
  - `q`: id/name/host/user/title/protocol; `host`: host or IP substring; `from`/`to`: session active in that range; `text`: searches the logs (matching lines returned). Newest first.
  - Logs of the user's sessions without agent access are not searched for agents (`skipped_no_access`).
- `GET /api/archive/{id}/log[?format=raw][&from=&to=]` → log, optionally only a time range (same access rule)
  - Every match carries `time` (when it was written). With `text`, `from`/`to` also restrict which log lines count. Searching is fast (hundreds of MB per second, all cores); `scanned_bytes`/`elapsed_ms` report the work.
- `POST /api/sessions/{id}/reconnect` works with archived ids (reopens the window, same id, old logs attached)
- `PATCH /api/archive/{id}` `{agent_control, name}` and `DELETE /api/archive/{id}[?logs=1]` are user-only.
- Entries are kept `archive_keep_days` (default 0 = forever).

### Settings
- `GET /api/settings` → `{settings, defs, config_file, restart_required}` — `defs` describes every key (type, min/max, unit, default, help, restart).
- `PATCH /api/settings` `{"log_dir": "D:\\logs", "log_rotate_mb": 20}` → validated, saved, applied immediately except `listen`/`link_port` (listed in `restart_required`; then `POST /api/restart`).
- Keys: `putty_path, default_desktop, hostkey_policy, keep_exited_seconds, remember_passwords, autostart, log_enabled, log_dir, log_rotate_mb, log_rotate_daily, log_compress, log_keep_files, log_session_max_mb, log_index_period, output_buffer_mb, exec_prompt, exec_timeout_ms, exec_idle_ms, consent_timeout_seconds, review_timeout_seconds, reviewer_idle_seconds, human_review_timeout_seconds, listen, link_port`.
- `POST /api/settings/regenerate-token` → `{token}` (old token stops working at once). `GET /api/logs/stats`.
- CLI: `puttymgr settings`, `puttymgr settings key=value ...`.

### File transfer (ZMODEM; the remote host needs lrzsz: `rz`/`sz`)
- `POST /api/sessions/{id}/upload` `{local_paths:[...], remote_dir?, overwrite?=true, timeout_ms?}` → `{files:[{name, path, bytes}], bytes, elapsed_ms}`
  - runs `rz` in the remote shell (in `remote_dir` via a subshell, so the shell's cwd is unchanged). Use absolute local paths.
- `POST /api/sessions/{id}/download` `{remote_paths:[...], local_dir?, timeout_ms?}` → same shape; `path` = where each file was saved (default folder: setting `download_dir`; existing files get a numbered name, never overwritten; remote names are sanitised).
- The session must be at a shell prompt. While a transfer runs, input to the session is refused. Errors include the shell's output (e.g. `rz: command not found`).
- MCP: `upload_file`, `download_file`. CLI: `puttymgr upload <id> <files>... [--dir D]`, `puttymgr download <id> <remote>... [--to D]`.
- `GET /api/downloads/{name}` serves a file from the download folder.
- When a user types `sz`/`rz` in a terminal, the manager runs the transfer itself (setting `zmodem_enabled`): sz → download folder; rz → a file chooser opens. A key pressed in the PuTTY window cancels a transfer.

### Waiting / running
- `POST /api/sessions/{id}/wait` `{pattern, literal?, since?, timeout_ms?=30000, idle_ms?, target?: "output"|"screen"}`
  → `{matched, reason: pattern|idle|timeout|closed, match, groups, output, next}`
- `POST /api/sessions/{id}/exec` `{command, prompt?, timeout_ms?, idle_ms?, exit_code?}` (defaults from settings `exec_prompt` = `[$#>%][ \\t]*$`, `exec_timeout_ms` = 60000, `exec_idle_ms` = 10000)
  → `{output, prompt, reason: prompt|marker|idle|timeout|closed, exit_code, since, next}`.
  Batch: `{commands: [...], exit_code?, continue_on_error?}` → `{results: [...], completed, stopped?}`;
  reviewed as one, run in order, stops at a non-zero exit code (with `exit_code`), timeout or closed session.
  `reason: idle` means no prompt came back but output went quiet (maybe the
  program is waiting for input — look at `screen`).

### Window & desktops
- `POST /api/sessions/{id}/window` `{action: info|show|focus|minimize|maximize|hide|desktop, desktop?}`
- `POST /api/sessions/{id}/request_access` `{timeout_ms?}` → asks the user (rule 0) and blocks until they answer, `timeout_ms` passes (default `consent_timeout_seconds`, max 1 hour) or you disconnect, which closes the dialog. 200 when allowed (at once if already allowed), 403 otherwise.
  (`focus` is the only action that may switch the user's desktop; `desktop` restores a minimized window after moving it, without activating it)
- `POST /api/sessions/{id}/resize` `{cols, rows}`
- `GET /api/desktops` → `{desktops:[{index, id, name, current}]}`
- `GET /api/saved-sessions` → PuTTY saved sessions

### Review and command log
- `POST /api/reviewers` `{sessions, name?, reviewer_id?}` → `{reviewer}` (start or change)
- `GET /api/reviewers` → `{reviewers: [{id, name, agent, sessions, last_seen, pending_reviews}]}`
- `DELETE /api/reviewers/{rid}` → stop reviewing
- `GET /api/reviewers/{rid}/next?wait_ms=30000` → `{reviews: [...]}`
- `POST /api/reviews/{review_id}` `{reviewer_id, approve, reason}`
- `POST /api/reviews/{review_id}/human` `{reviewer_id, question, timeout_ms?}` → `{human_review: {decision, note, ...}}` (blocks)
- `GET /api/commands?session=&agent=&host=&type=command|review|decision|reviewer&review_id=&text=&from=&to=&limit=50` → `{records}` (newest first)

### Streams (used by the web UI)
- `GET /api/events` (SSE): `sessions`, `desktops`, `output`
- `GET /api/sessions/{id}/stream` (SSE): `screen` snapshots with colours
- `GET /api/ws` (WebSocket, used by the web UI): the same events over one connection as `{"e": event, "d": data}`; send `{"watch": "<session id>"}` to get that session's `screen` events

## MCP tools
`list_sessions, open_session, send_input, exec_command, read_screen,
read_output, wait_for, request_access, window, save_output, upload_file, download_file, close_session, reconnect_session,
disconnect_session, search_archive, read_archived_log, get_settings,
update_settings, list_desktops,
list_saved_sessions, start_review, next_review, submit_review, stop_review,
list_reviewers, command_history, request_human_review` — same semantics as above.
