# PuTTY Manager

PuTTY 0.85 with a local manager that lets **people and AI agents** see and drive every PuTTY window on a Windows desktop.

Each PuTTY window registers with `puttymgr.exe`. The manager offers a **web UI**, an **HTTP API**, an **MCP server** and a **CLI**. With them you can list sessions, read the screen and the full output, type keys and commands, open new connections on another virtual desktop without switching your view, reconnect dropped sessions, search old sessions, and transfer files with `rz` / `sz`.

> Built on the official PuTTY source: branch [`upstream`](../../tree/upstream) holds the unmodified 0.81 and 0.85 releases, and every change is a commit on `main` on top of them.

---

## Features

**Sessions**
- Every PuTTY window shows up automatically, with state (connecting, waiting for login, connected, disconnected…), host, user, title and virtual desktop.
- You can read the screen exactly as PuTTY shows it (with colours) or the plain-text output since any point. Old output stays in the logs.
- You can send text, lines, named keys (`Ctrl-C`, `Up`, `F5`…) or pastes.
- `exec` runs a shell command, waits for the prompt and returns just that command's output, optionally with its exit code.
- `wait` waits for a regex or for output to go quiet.

**Windows and desktops**
- Open a connection (SSH, telnet, serial, raw, rlogin or a saved session) with optional automatic login.
- New windows go to virtual desktop 2 by default. They never take focus or switch your desktop, unless you ask.
- Move, minimise, show or resize windows from the API or the web UI.

**Reconnect and archive**
- Reconnect a dropped session under the same session id: in place if the window is still open, or by reopening it with the original parameters.
- Finished sessions move to an archive. Search it by date, host/IP or log content, and reconnect from there.

**Logs**
- Every session is logged, rotated by size and by day, and gzip-compressed.
- Logs have a per-session size limit; finished logs of past months are merged into one zip per month and kept.
- A full-text index (SQLite FTS5, one database per month or year) makes log searches fast; without it, searches scan the logs and give the same results.
- A time index lets you read "the log between 14:00 and 14:10", and search results come with timestamps.

**File transfer (ZMODEM)**
- `sz file` in a terminal downloads to a local folder, and `rz` opens a file chooser.
- The web UI has Upload / Download buttons.
- Agents use MCP `upload_file` / `download_file` (the remote host needs `lrzsz`).

**Agents are kept in check**
- Windows an agent opens are agent-controlled.
- For windows **you** opened, PuTTY asks you in a dialog before an agent may read or control them. The dialog names the agent and says what it wants to do.
- A switch per session in the web UI changes this at any time.
- The web UI uses its own token, which agents never see.
- Reviewer agents: other agents' commands in a session run only after every reviewer approves; a rejection returns the reasons. Every agent command and review decision goes to a searchable command log.

**Everything else**
- A tray icon, start with Windows, and a settings page.
- English UI.
- No environment variables and no fixed paths.

---

## Quick start

1. Download `putty-manager-<version>-windows-x64.zip` from [Releases](../../releases) and unzip it anywhere:
   ```
   putty-manager/
     bin/putty.exe      PuTTY 0.85 with the manager link
     bin/puttytel.exe
     bin/puttymgr.exe   the manager
   ```
2. Start the manager:
   ```bat
   bin\puttymgr.exe start
   ```
   A tray icon appears. Double-clicking `puttymgr.exe` does the same.
3. Click the tray icon to open the web UI.
4. Open PuTTY from `bin\putty.exe`. The window appears in the web UI as soon as it connects.

On first run a `config` folder is created next to `bin`. It holds `config.json` with **randomly generated tokens**: one for agents, one for the web UI, and one for PuTTY windows. Nothing secret ships in the release.

### PuTTY outside the `bin` folder

`bin\putty.exe` finds the manager by itself. For a `putty.exe` somewhere else:
1. Copy the URL from the web UI (*Settings → PuTTY Manager URL*) or from the tray menu.
2. Paste it into PuTTY's *Connection → PuTTY Manager* page.
3. Save the session, or Default Settings. The URL is stored in the registry like any other PuTTY setting.

---

## For agents

The full API reference is in [`puttymgr/AGENTS.md`](puttymgr/AGENTS.md), and the manager also serves it at `/api/docs`.

**MCP** (for example Claude Code):
```bat
bin\puttymgr.exe mcp-config
```
This prints a ready-to-run `claude mcp add …` command with the agent token. The tools include:
- `list_sessions`, `open_session`
- `exec_command`, `send_input`, `read_screen`, `read_output`, `wait_for`
- `reconnect_session`, `search_archive`
- `upload_file`, `download_file`
- `get_settings`, `update_settings`, …

**CLI** (reads the token from the config):
```bat
puttymgr open 10.0.0.5 --user root --password secret --name web1 --wait
puttymgr exec web1 "uname -a" --exit-code
puttymgr keys web1 Ctrl-C
puttymgr screen web1
puttymgr upload web1 C:\tmp\app.tar.gz --dir /opt
puttymgr download web1 /var/log/syslog --to C:\tmp
puttymgr archive --host 10.0.0.5 --text "error"
```

**HTTP**: `http://127.0.0.1:8765/api/...` with `Authorization: Bearer <token>`.

---

## Configuration

- **Config folder:** `<folder of puttymgr.exe>\..\config`, or `puttymgr --config <folder> <command>`.
- **Logs and downloads:** default to `log\` and `download\` next to the config folder.
- **Settings:** all of them can be changed in the web UI, through `PATCH /api/settings`, MCP `update_settings`, or `puttymgr settings key=value`. They cover the log folder and rotation, archive retention, default desktop, host-key policy, exec defaults and more.
- **Network:** the manager listens on `127.0.0.1` only: port 8765 for the web, API and MCP, and port 8766 for PuTTY windows.

---

## Building

Requirements: Visual Studio 2022 (C++), CMake and Go.

```bat
build.cmd              :: PuTTY + manager, installed into ..\bin
build.cmd -NoPutty     :: manager only
build.cmd -NoManager   :: PuTTY only
```

The CMake build directory is `..\build`. A running PuTTY window keeps `putty.exe` locked, so the script moves the old file aside instead of failing.

### Source layout

| Path | What |
|------|------|
| `windows/mgrlink.c`, `windows/mgrlink.h` | The PuTTY side of the link: registration, commands, virtual desktops, consent dialog, ZMODEM capture mode |
| `terminal/terminal.c`, `windows/window.c`, `windows/putty.c`, `conf.h`, `config.c` | Small hooks into PuTTY and the *Connection → PuTTY Manager* setting |
| `puttymgr/` | The manager (Go, standard library only): API, web UI (`web/index.html`), MCP, CLI, tray, logs, archive, ZMODEM |

### Updating PuTTY

1. Commit the new official release tarball to the `upstream` branch and tag it.
2. Merge it into `main`:
   ```bat
   git checkout main
   git merge upstream
   ```

To see every change made to PuTTY:
```bat
git diff putty-0.85 main -- . ":!puttymgr"
```

---

## Security notes

- Only processes on the same machine can reach the manager, and every API call needs a token.
- The consent dialog and the agent-control switch protect *your* windows from agents acting by mistake. They are not a sandbox: a program running as your Windows user can read `config\config.json`.
- SSH passwords given to `open_session` are handed to PuTTY through a short-lived private file, never on the command line. If *remember passwords* is on, they are kept in the manager's memory only (for reconnecting), never on disk.

---

## Licence

PuTTY is copyright Simon Tatham and contributors and is distributed under the MIT licence; see [`LICENCE`](LICENCE). The PuTTY Manager additions are released under the same licence.

This is not an official PuTTY release. Please don't report problems with it to the PuTTY team.
