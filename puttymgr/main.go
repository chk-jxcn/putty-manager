package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const version = "1.0.0"

func main() {
	args := os.Args[1:]
	// global option: --config DIR / --config=DIR
	for len(args) > 0 && strings.HasPrefix(args[0], "--config") {
		if v, ok := strings.CutPrefix(args[0], "--config="); ok {
			configDirFlag, args = v, args[1:]
		} else if args[0] == "--config" && len(args) > 1 {
			configDirFlag, args = args[1], args[2:]
		} else {
			break
		}
		if a, err := filepath.Abs(configDirFlag); err == nil {
			configDirFlag = a
		}
	}
	if len(args) == 0 && ownsConsole() {
		// Double-clicked in Explorer: run in the background with a tray
		// icon, or just open the web UI if a manager is already running.
		doubleClick()
		return
	}
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	if cmd == "serve" {
		serve(args)
		return
	}
	if err := runCLI(cmd, args); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func doubleClick() {
	if c, err := newClient(); err == nil && managerRunning(c.base) {
		if cfg, err := loadConfig(); err == nil {
			shellOpen(c.base+"/?token="+cfg.WebToken, "")
		}
		return
	}
	serve([]string{"--background", "--notify"})
}

func serve(args []string) {
	opts, _ := parseOpts(args, map[string]bool{"background": true, "notify": true, "no-tray": true, "wait-bind": true})
	background := opts["background"] == "true"
	if background {
		goBackground()
	}
	captureCrashes(background)
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	if v := opts["listen"]; v != "" {
		cfg.Listen = v
	}
	if v := opts["putty"]; v != "" {
		cfg.PuttyPath = v
	}
	if v := opts["token"]; v != "" {
		cfg.Token = v
	}
	host := cfg.Listen
	if strings.HasPrefix(host, "0.0.0.0:") || strings.HasPrefix(host, ":") {
		host = "127.0.0.1:" + host[strings.LastIndex(host, ":")+1:]
	}
	base := "http://" + host

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil && opts["wait-bind"] == "true" {
		// Restarting: the previous instance is still letting go.
		for i := 0; i < 50 && err != nil; i++ {
			time.Sleep(200 * time.Millisecond)
			ln, err = net.Listen("tcp", cfg.Listen)
		}
	}
	if err != nil {
		if managerRunning(base) {
			log.Printf("PuTTY Manager is already running at %s", base)
			if background {
				os.Exit(0)
			}
		}
		log.Fatal(err)
	}
	m := NewManager(cfg)
	if err := m.ListenLink(); err != nil && opts["wait-bind"] == "true" {
		for i := 0; i < 50 && err != nil; i++ {
			time.Sleep(200 * time.Millisecond)
			err = m.ListenLink()
		}
		if err != nil {
			log.Fatal(err)
		}
	} else if err != nil {
		log.Fatal(err)
	}
	go m.logJanitor()
	go m.logIndexer()
	go m.archiveJanitor()
	go m.reaper()
	api := &API{m: m}
	if opts["no-tray"] != "true" {
		startTray(m, base, opts["notify"] == "true")
	}

	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt)
	go func() {
		<-c
		exitManager(m, 0)
	}()

	log.Printf("PuTTY Manager %s started (pid %d)", version, os.Getpid())
	fmt.Printf("PuTTY Manager %s\n", version)
	fmt.Printf("  Web UI : %s  (open it from the tray icon, which signs you in)\n", base)
	fmt.Printf("  API    : %s/api  (Authorization: Bearer %s)\n", base, cfg.Token)
	fmt.Printf("  MCP    : %s/mcp\n", base)
	fmt.Printf("  Docs   : %s/api/docs\n", base)
	fmt.Printf("  PuTTY  : %s\n", orDefault(cfg.PuttyPath, "(not found - set putty_path in config.json)"))
	fmt.Printf("  Config : %s\n", configDir())
	srv := &http.Server{Handler: api.Routes()}
	log.Fatal(srv.Serve(ln))
}

// startBackground launches "serve --background" as a detached process
// (no console window) and waits until it answers.
func startBackground(base string, notify bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	args := append(configArgs(), "serve", "--background")
	if notify {
		args = append(args, "--notify")
	}
	const detachedProcess = 0x00000008
	if _, err := startDetached(exe, args, detachedProcess); err != nil {
		return err
	}
	for i := 0; i < 50; i++ {
		time.Sleep(200 * time.Millisecond)
		if managerRunning(base) {
			return nil
		}
	}
	return fmt.Errorf("manager did not start; see %s", filepath.Join(configDir(), "manager.log"))
}

// Logon start (the Run key runs "start --boot"). Right after boot the
// manager has been seen dying in the Go runtime while Windows was still
// busy, so a manager that exits with an error in its first bootSettle is
// started again, bootTries times at most, with growing pauses. A clean
// exit (stopped, restarted, another manager already running) or a
// manager that has run for bootSettle ends this process.
const (
	bootTries  = 5
	bootSettle = 2 * time.Minute
	bootPause  = 5 * time.Second
)

func bootStart(base string) {
	goBackground() // no console window; log to manager.log
	exe, err := os.Executable()
	if err != nil {
		log.Printf("autostart: %v", err)
		return
	}
	const detachedProcess = 0x00000008
	pause := bootPause
	for try := 1; ; try++ {
		if managerRunning(base) {
			return
		}
		cmd, err := startDetached(exe, append(configArgs(), "serve", "--background"), detachedProcess)
		if err != nil {
			log.Printf("autostart: start manager: %v (attempt %d of %d)", err, try, bootTries)
		} else {
			done := make(chan struct{})
			go func() { cmd.Wait(); close(done) }()
			select {
			case <-done:
				code := cmd.ProcessState.ExitCode()
				if code == 0 {
					return
				}
				log.Printf("autostart: manager (pid %d) exited with code %d (attempt %d of %d)", cmd.Process.Pid, code, try, bootTries)
			case <-time.After(bootSettle):
				return
			}
		}
		if try == bootTries {
			log.Printf("autostart: giving up; start it with \"puttymgr start\"")
			return
		}
		time.Sleep(pause)
		pause *= 2
	}
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// parseOpts splits --key value / --flag options from positional args.
func parseOpts(args []string, boolFlags map[string]bool) (map[string]string, []string) {
	opts := map[string]string{}
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "--") || (strings.HasPrefix(a, "-") && len(a) > 1 && !isNumber(a)) {
			k := strings.TrimLeft(a, "-")
			if eq := strings.IndexByte(k, '='); eq >= 0 {
				opts[k[:eq]] = k[eq+1:]
				continue
			}
			if boolFlags[k] || i+1 >= len(args) {
				opts[k] = "true"
				continue
			}
			opts[k] = args[i+1]
			i++
			continue
		}
		pos = append(pos, a)
	}
	return opts, pos
}

func isNumber(s string) bool {
	_, err := strconv.Atoi(s)
	return err == nil
}

// ---------------------------------------------------------------------
// CLI client

type client struct {
	base  string
	token string
}

func newClient() (*client, error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, err
	}
	host := cfg.Listen
	if strings.HasPrefix(host, "0.0.0.0:") || strings.HasPrefix(host, ":") {
		host = "127.0.0.1:" + host[strings.LastIndex(host, ":")+1:]
	}
	base := "http://" + host
	tok := cfg.Token
	return &client{base: base, token: tok}, nil
}

func (c *client) do(method, path string, body any) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.base+path, rd)
	req.Header.Set("Authorization", "Bearer "+c.token)
	// Shown to the user when an agent asks to use one of their windows.
	req.Header.Set("X-Agent-Name", "puttymgr CLI")
	req.Header.Set("Content-Type", "application/json")
	hc := &http.Client{Timeout: 10 * time.Minute}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%v (is 'puttymgr serve' running?)", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &e) == nil && e.Error != "" {
			return nil, fmt.Errorf("%s", e.Error)
		}
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, data)
	}
	return data, nil
}

func printJSON(data []byte) {
	var v any
	if json.Unmarshal(data, &v) == nil {
		b, _ := json.MarshalIndent(v, "", "  ")
		fmt.Println(string(b))
	} else {
		fmt.Print(string(data))
	}
}

const cliUsage = `puttymgr - PuTTY window manager for humans and agents

  puttymgr [--config DIR] <command> ...  config folder (default: <folder of puttymgr.exe>\..\config)
  puttymgr start [--open] [--boot]       start the manager in the background (tray icon);
                                         --boot (used at logon) starts it again if it dies early
  puttymgr stop | restart                stop / restart it (PuTTY windows stay open)
  puttymgr autostart [on|off]            start with Windows (HKCU Run key)
  puttymgr serve [--listen 127.0.0.1:8765] [--putty C:\path\putty.exe]
                 [--background] [--no-tray]   run in the foreground (default) or detached
  puttymgr token                         print API token and URLs
  puttymgr mcp-config                    print MCP setup for Claude Code etc.
  puttymgr list                          list sessions
  puttymgr open <host> [--user U] [--password P] [--port N] [--proto ssh|telnet|serial|raw]
                [--desktop N] [--name NAME] [--saved SESSION] [--activate]
                [--wait] [--wait-pattern REGEX] [--hostkey accept-new|prompt|accept-any]
  puttymgr exec <id> <command> [--timeout MS] [--prompt REGEX] [--exit-code]
  puttymgr line <id> <text>              type text + Enter
  puttymgr type <id> <text>              type text (no Enter)
  puttymgr keys <id> <key>...            e.g. keys s1 Ctrl-C Up Enter
  puttymgr screen <id> [--scrollback N]  show current screen text
  puttymgr output <id> [--since N|last_input] [--max N]
  puttymgr wait <id> <regex> [--timeout MS] [--screen]
  puttymgr window <id> info|show|focus|minimize|maximize|hide|desktop [N]
  puttymgr save <id> [path] [--raw]
  puttymgr close <id>
  puttymgr upload <id> <local file>... [--dir REMOTE_DIR] [--no-overwrite]   send files (remote rz)
  puttymgr download <id> <remote file>... [--to LOCAL_DIR]                  fetch files (remote sz)
  puttymgr list [--all]                  live sessions (--all: also exited ones still in memory)
  puttymgr archive [text] [--host IP] [--from YYYY-MM-DD] [--to YYYY-MM-DD] [--text LOGTEXT]
                                         search exited sessions; reconnect them by id
  puttymgr reconnect <id> [--force] [--password P]   reconnect under the same id (live or archived)
  puttymgr disconnect <id>               drop the connection, keep the window
  puttymgr settings                      show settings
  puttymgr settings key=value ...        change settings, e.g. log_dir=D:\logs log_rotate_mb=20
  puttymgr settings regenerate-token
  puttymgr desktops | saved
`

func runCLI(cmd string, args []string) error {
	if cmd == "help" || cmd == "-h" || cmd == "--help" {
		fmt.Print(cliUsage)
		return nil
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	bools := map[string]bool{"no-overwrite": true, "all": true, "force": true, "open": true, "activate": true, "wait": true, "exit-code": true, "screen": true, "raw": true, "json": true, "boot": true}
	opts, pos := parseOpts(args, bools)
	need := func(n int, usage string) error {
		if len(pos) < n {
			return fmt.Errorf("usage: puttymgr %s", usage)
		}
		return nil
	}
	sid := func() string { return url.PathEscape(pos[0]) }

	switch cmd {
	case "start":
		if opts["boot"] == "true" {
			bootStart(c.base)
			return nil
		}
		if managerRunning(c.base) {
			fmt.Printf("already running: %s\n", c.base)
		} else {
			if err := startBackground(c.base, true); err != nil {
				return err
			}
			fmt.Printf("started in the background (tray icon): %s\n", c.base)
		}
		if opts["open"] == "true" {
			if cfg, err := loadConfig(); err == nil {
				shellOpen(c.base+"/?token="+cfg.WebToken, "")
			}
		}
		return nil
	case "stop":
		if !managerRunning(c.base) {
			fmt.Println("not running")
			return nil
		}
		if _, err := c.do("POST", "/api/shutdown", nil); err != nil {
			return err
		}
		for i := 0; i < 25 && managerRunning(c.base); i++ {
			time.Sleep(200 * time.Millisecond)
		}
		fmt.Println("stopped (PuTTY windows stay open and re-register on next start)")
		return nil
	case "restart":
		if managerRunning(c.base) {
			c.do("POST", "/api/shutdown", nil)
			for i := 0; i < 25 && managerRunning(c.base); i++ {
				time.Sleep(200 * time.Millisecond)
			}
		}
		if err := startBackground(c.base, false); err != nil {
			return err
		}
		fmt.Printf("restarted: %s\n", c.base)
		return nil
	case "autostart":
		if len(pos) > 0 {
			if err := setAutostart(pos[0] == "on"); err != nil {
				return err
			}
		}
		if autostartEnabled() {
			fmt.Println("autostart: on  (" + autostartCommand() + ")")
		} else {
			fmt.Println("autostart: off")
		}
		return nil
	case "upload":
		if err := need(2, "upload <id> <local file>... [--dir REMOTE_DIR] [--no-overwrite]"); err != nil {
			return err
		}
		// local paths are relative to where the CLI runs, not the manager
		var local []string
		for _, p := range pos[1:] {
			if a, err := filepath.Abs(p); err == nil {
				p = a
			}
			local = append(local, p)
		}
		body := map[string]any{"local_paths": local, "overwrite": opts["no-overwrite"] != "true"}
		if v := opts["dir"]; v != "" {
			body["remote_dir"] = v
		}
		return printTransfer(c.do("POST", "/api/sessions/"+sid()+"/upload", body))
	case "download":
		if err := need(2, "download <id> <remote file>... [--to LOCAL_DIR]"); err != nil {
			return err
		}
		body := map[string]any{"remote_paths": pos[1:]}
		if v := opts["to"]; v != "" {
			if a, err := filepath.Abs(v); err == nil {
				v = a
			}
			body["local_dir"] = v
		}
		return printTransfer(c.do("POST", "/api/sessions/"+sid()+"/download", body))
	case "archive":
		qv := url.Values{}
		if len(pos) > 0 {
			qv.Set("q", strings.Join(pos, " "))
		}
		for _, k := range []string{"host", "from", "to", "text", "limit"} {
			if v := opts[k]; v != "" {
				qv.Set(k, v)
			}
		}
		data, err := c.do("GET", "/api/archive?"+qv.Encode(), nil)
		if err != nil {
			return err
		}
		if opts["json"] == "true" {
			printJSON(data)
			return nil
		}
		var r ArchiveResult
		json.Unmarshal(data, &r)
		fmt.Printf("%d of %d archived sessions match\n", r.Matched, r.Total)
		fmt.Printf("%-5s %-10s %-7s %-30s %-16s %-16s %s\n", "ID", "NAME", "PROTO", "TARGET", "STARTED", "ENDED", "LOG")
		for _, v := range r.Sessions {
			target := v.Host
			if v.User != "" {
				target = v.User + "@" + target
			}
			if v.Port > 0 {
				target += ":" + strconv.Itoa(v.Port)
			}
			ended := "-"
			if v.ExitedAt != nil {
				ended = v.ExitedAt.Local().Format("2006-01-02 15:04")
			}
			fmt.Printf("%-5s %-10s %-7s %-30s %-16s %-16s %d KB\n", v.ID, trunc(v.Name, 10), v.Proto, trunc(target, 30),
				v.CreatedAt.Local().Format("2006-01-02 15:04"), ended, v.LogBytes/1024)
			for _, mt := range v.Matches {
				when := ""
				if mt.Time != nil {
					when = mt.Time.Local().Format("01-02 15:04:05") + " "
				}
				fmt.Printf("        | %s%s\n", when, mt.Line)
			}
		}
		if r.Scanned > 0 {
			fmt.Printf("(searched %d KB of logs in %d ms)\n", r.Scanned/1024, r.Elapsed)
		}
		if r.Partial {
			fmt.Println("(log search stopped early; narrow the filters)")
		}
		return nil
	case "reconnect":
		if err := need(1, "reconnect <id> [--force] [--password P] [--timeout MS] [--desktop N]"); err != nil {
			return err
		}
		body := map[string]any{"force": opts["force"] == "true"}
		if v := opts["password"]; v != "" {
			body["password"] = v
		}
		if v := opts["timeout"]; v != "" {
			n, _ := strconv.Atoi(v)
			body["timeout_ms"] = n
		}
		if v := opts["desktop"]; v != "" {
			n, _ := strconv.Atoi(v)
			body["desktop"] = n
		}
		data, err := c.do("POST", "/api/sessions/"+sid()+"/reconnect", body)
		if err != nil {
			return err
		}
		if opts["json"] == "true" {
			printJSON(data)
			return nil
		}
		var r ReconnectResult
		json.Unmarshal(data, &r)
		fmt.Printf("%s: %s (%s) state=%s\n", r.Session.ID, r.Method, orDefault(r.Waited, "-"), r.Session.State)
		if r.Screen != "" {
			fmt.Println(strings.TrimRight(r.Screen, "\n "))
		}
		return nil
	case "disconnect":
		if err := need(1, "disconnect <id>"); err != nil {
			return err
		}
		_, err := c.do("POST", "/api/sessions/"+sid()+"/disconnect", nil)
		if err == nil {
			fmt.Println("disconnected (window kept; use reconnect)")
		}
		return err
	case "settings", "config":
		if len(pos) > 0 && pos[0] == "regenerate-token" {
			data, err := c.do("POST", "/api/settings/regenerate-token", nil)
			if err != nil {
				return err
			}
			printJSON(data)
			return nil
		}
		if len(pos) > 0 {
			patch := map[string]any{}
			for _, kv := range pos {
				k, v, ok := strings.Cut(kv, "=")
				if !ok {
					return fmt.Errorf("expected key=value, got %q", kv)
				}
				patch[k] = v // the server converts strings to the right type
			}
			data, err := c.do("PATCH", "/api/settings", patch)
			if err != nil {
				return err
			}
			var r SettingsResult
			json.Unmarshal(data, &r)
			fmt.Printf("changed: %s\n", orDefault(strings.Join(r.Changed, ", "), "(nothing)"))
			if len(r.RestartRequired) > 0 {
				fmt.Printf("restart required for: %s  (puttymgr restart)\n", strings.Join(r.RestartRequired, ", "))
			}
			return nil
		}
		data, err := c.do("GET", "/api/settings", nil)
		if err != nil {
			return err
		}
		if opts["json"] == "true" {
			printJSON(data)
			return nil
		}
		var r SettingsResult
		json.Unmarshal(data, &r)
		group := ""
		for _, d := range r.Defs {
			if d.Group != group {
				group = d.Group
				fmt.Printf("[%s]\n", group)
			}
			v := fmt.Sprint(r.Settings[d.Key])
			if d.Key == "token" {
				v = "(hidden; puttymgr token)"
			} else if d.Type == "secret" {
				v = "(never shown to agents; open the web UI from the tray icon)"
			}
			extra := ""
			if d.Unit != "" {
				extra = " " + d.Unit
			}
			if d.Restart {
				extra += "  (restart)"
			}
			fmt.Printf("  %-20s = %s%s    # %s\n", d.Key, v, extra, d.Label)
		}
		fmt.Printf("config file: %s\n", r.ConfigFile)
		return nil
	case "token":
		fmt.Println(c.token)
		fmt.Println("(API token for agents. The web UI uses its own token; open it from the tray icon.)")
		return nil
	case "mcp-config":
		fmt.Printf("Claude Code:\n  claude mcp add --transport http puttymgr %s/mcp --header \"Authorization: Bearer %s\"\n\n", c.base, c.token)
		cfgJSON := map[string]any{"mcpServers": map[string]any{"puttymgr": map[string]any{
			"type": "http", "url": c.base + "/mcp",
			"headers": map[string]string{"Authorization": "Bearer " + c.token},
		}}}
		b, _ := json.MarshalIndent(cfgJSON, "", "  ")
		fmt.Printf("JSON (.mcp.json):\n%s\n", b)
		return nil
	case "list", "ls":
		path := "/api/sessions"
		if opts["all"] == "true" {
			path += "?all=1"
		}
		data, err := c.do("GET", path, nil)
		if err != nil {
			return err
		}
		if opts["json"] != "" {
			printJSON(data)
			return nil
		}
		var r struct{ Sessions []SessionView }
		json.Unmarshal(data, &r)
		fmt.Printf("%-5s %-10s %-11s %-7s %-32s %-3s %s\n", "ID", "NAME", "STATE", "PROTO", "TARGET", "DT", "TITLE")
		for _, s := range r.Sessions {
			target := s.Host
			if s.User != "" {
				target = s.User + "@" + target
			}
			if s.Port > 0 {
				target += ":" + strconv.Itoa(s.Port)
			}
			fmt.Printf("%-5s %-10s %-11s %-7s %-32s %-3d %s\n", s.ID, trunc(s.Name, 10), s.State, s.Proto, trunc(target, 32), s.Desktop, s.Title)
		}
		return nil
	case "open":
		if err := need(0, "open <host> ..."); err != nil {
			return err
		}
		req := map[string]any{}
		if len(pos) > 0 {
			req["host"] = pos[0]
		}
		for k, f := range map[string]string{"user": "username", "password": "password", "proto": "protocol",
			"name": "name", "saved": "saved_session", "wait-pattern": "wait_pattern", "hostkey": "hostkey",
			"sercfg": "serial_config"} {
			if v := opts[k]; v != "" {
				req[f] = v
			}
		}
		for k, f := range map[string]string{"port": "port", "desktop": "desktop", "timeout": "timeout_ms", "cols": "cols", "rows": "rows"} {
			if v := opts[k]; v != "" {
				n, _ := strconv.Atoi(v)
				req[f] = n
			}
		}
		if opts["activate"] != "" {
			req["activate"] = true
		}
		if opts["wait"] != "" {
			req["wait_connected"] = true
		}
		data, err := c.do("POST", "/api/sessions", req)
		if err != nil {
			return err
		}
		printJSON(data)
		return nil
	case "exec":
		if err := need(2, "exec <id> <command>"); err != nil {
			return err
		}
		body := map[string]any{"command": strings.Join(pos[1:], " ")}
		if v := opts["timeout"]; v != "" {
			n, _ := strconv.Atoi(v)
			body["timeout_ms"] = n
		}
		if v := opts["prompt"]; v != "" {
			body["prompt"] = v
		}
		if opts["exit-code"] != "" {
			body["exit_code"] = true
		}
		data, err := c.do("POST", "/api/sessions/"+sid()+"/exec", body)
		if err != nil {
			return err
		}
		if opts["json"] != "" {
			printJSON(data)
			return nil
		}
		var r ExecResult
		json.Unmarshal(data, &r)
		fmt.Println(r.Output)
		if r.ExitCode != nil {
			fmt.Fprintf(os.Stderr, "[exit %d, %s]\n", *r.ExitCode, r.Reason)
			if *r.ExitCode != 0 {
				os.Exit(*r.ExitCode)
			}
		} else if r.Reason != "prompt" {
			fmt.Fprintf(os.Stderr, "[returned: %s]\n", r.Reason)
		}
		return nil
	case "line", "type":
		if err := need(2, cmd+" <id> <text>"); err != nil {
			return err
		}
		text := strings.Join(pos[1:], " ")
		body := map[string]any{"text": text}
		if cmd == "line" {
			body = map[string]any{"line": text}
		}
		data, err := c.do("POST", "/api/sessions/"+sid()+"/input", body)
		if err != nil {
			return err
		}
		printJSON(data)
		return nil
	case "keys":
		if err := need(2, "keys <id> <key>..."); err != nil {
			return err
		}
		data, err := c.do("POST", "/api/sessions/"+sid()+"/input", map[string]any{"keys": pos[1:]})
		if err != nil {
			return err
		}
		printJSON(data)
		return nil
	case "screen":
		if err := need(1, "screen <id>"); err != nil {
			return err
		}
		q := "?format=text"
		if v := opts["scrollback"]; v != "" {
			q += "&scrollback=" + url.QueryEscape(v)
		}
		data, err := c.do("GET", "/api/sessions/"+sid()+"/screen"+q, nil)
		if err != nil {
			return err
		}
		fmt.Print(string(data))
		return nil
	case "output":
		if err := need(1, "output <id>"); err != nil {
			return err
		}
		q := "?since=" + url.QueryEscape(orDefault(opts["since"], "0"))
		if v := opts["max"]; v != "" {
			q += "&max_bytes=" + url.QueryEscape(v)
		}
		data, err := c.do("GET", "/api/sessions/"+sid()+"/output"+q, nil)
		if err != nil {
			return err
		}
		if opts["json"] != "" {
			printJSON(data)
			return nil
		}
		var r struct {
			Text string `json:"text"`
			Next int64  `json:"next"`
		}
		json.Unmarshal(data, &r)
		fmt.Println(r.Text)
		fmt.Fprintf(os.Stderr, "[next offset: %d]\n", r.Next)
		return nil
	case "wait":
		if err := need(2, "wait <id> <regex>"); err != nil {
			return err
		}
		body := map[string]any{"pattern": pos[1]}
		if v := opts["timeout"]; v != "" {
			n, _ := strconv.Atoi(v)
			body["timeout_ms"] = n
		}
		if opts["screen"] != "" {
			body["target"] = "screen"
		}
		data, err := c.do("POST", "/api/sessions/"+sid()+"/wait", body)
		if err != nil {
			return err
		}
		printJSON(data)
		return nil
	case "window", "win":
		if err := need(2, "window <id> <action> [desktop]"); err != nil {
			return err
		}
		body := map[string]any{"action": pos[1]}
		if len(pos) > 2 {
			n, _ := strconv.Atoi(pos[2])
			body["desktop"] = n
		}
		data, err := c.do("POST", "/api/sessions/"+sid()+"/window", body)
		if err != nil {
			return err
		}
		printJSON(data)
		return nil
	case "save":
		if err := need(1, "save <id> [path]"); err != nil {
			return err
		}
		body := map[string]any{}
		if len(pos) > 1 {
			body["path"] = pos[1]
		}
		if opts["raw"] != "" {
			body["format"] = "raw"
		}
		data, err := c.do("POST", "/api/sessions/"+sid()+"/save", body)
		if err != nil {
			return err
		}
		printJSON(data)
		return nil
	case "close":
		if err := need(1, "close <id>"); err != nil {
			return err
		}
		data, err := c.do("DELETE", "/api/sessions/"+sid(), nil)
		if err != nil {
			return err
		}
		printJSON(data)
		return nil
	case "desktops":
		data, err := c.do("GET", "/api/desktops", nil)
		if err != nil {
			return err
		}
		printJSON(data)
		return nil
	case "saved":
		data, err := c.do("GET", "/api/saved-sessions", nil)
		if err != nil {
			return err
		}
		printJSON(data)
		return nil
	}
	fmt.Print(cliUsage)
	return fmt.Errorf("unknown command %q", cmd)
}

func trunc(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// restartManager starts a fresh detached manager (which waits for the
// ports) and exits this one. PuTTY windows re-register automatically.
func restartManager(m *Manager) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	const detachedProcess = 0x00000008
	if _, err := startDetached(exe, append(configArgs(), "serve", "--background", "--wait-bind"), detachedProcess); err != nil {
		return err
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		exitManager(m, 0)
	}()
	return nil
}

func printTransfer(data []byte, err error) error {
	if err != nil {
		return err
	}
	var r TransferResult
	json.Unmarshal(data, &r)
	verb := map[string]string{"upload": "sent", "download": "received"}[r.Kind]
	fmt.Printf("%s %d file(s), %s in %.1fs\n", verb, len(r.Files), fmtBytes(r.Bytes), float64(r.ElapsedMS)/1000)
	for _, f := range r.Files {
		where := f.Path
		if where == "" {
			where = f.Name
		}
		fmt.Printf("  %s  (%s)\n", where, fmtBytes(f.Bytes))
	}
	return nil
}
