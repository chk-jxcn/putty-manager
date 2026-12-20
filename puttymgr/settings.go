package main

// Runtime-editable settings shared by the web UI, the HTTP API, MCP and
// the CLI. The definitions are self-describing so the web form and
// agents need no hard-coded knowledge of the keys.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

type SettingDef struct {
	Key      string   `json:"key"`
	Group    string   `json:"group"`
	Type     string   `json:"type"` // string | int | bool | enum | path | dir | regex | secret
	Label    string   `json:"label"`
	Help     string   `json:"help,omitempty"`
	Enum     []string `json:"enum,omitempty"`
	EnumText []string `json:"enum_text,omitempty"`
	Min      *int     `json:"min,omitempty"`
	Max      *int     `json:"max,omitempty"`
	Unit     string   `json:"unit,omitempty"`
	Restart  bool     `json:"restart,omitempty"`  // takes effect after a manager restart
	ReadOnly bool     `json:"readonly,omitempty"` // change through a dedicated action
	Default  any      `json:"default"`
}

func ip(n int) *int { return &n }

func settingDefs() []SettingDef {
	d := defaultConfig()
	return []SettingDef{
		// General
		{Key: "putty_path", Group: "General", Type: "path", Label: "PuTTY executable", Default: guessPuttyPath(),
			Help: "putty.exe used for new sessions (must be this project's build to register)."},
		{Key: "default_desktop", Group: "General", Type: "int", Label: "Default virtual desktop", Default: d.DefaultDesktop, Min: ip(-1), Max: ip(20),
			Help: "Desktop for new windows when none is given; -1 = the desktop the user is on. Never switches the user's desktop."},
		{Key: "hostkey_policy", Group: "General", Type: "enum", Label: "Host key policy", Default: d.HostKeyPolicy,
			Enum: []string{"accept-new", "prompt", "accept-any"}, EnumText: []string{"Trust on first use", "Ask in a dialog", "Accept any (insecure)"},
			Help: "What SSH sessions opened by the manager do with unknown or changed host keys."},
		{Key: "keep_exited_seconds", Group: "General", Type: "int", Label: "Keep exited sessions in memory", Default: d.KeepExitedSeconds, Min: ip(0), Max: ip(30 * 86400), Unit: "s",
			Help: "How long the session API can still read an exited session's in-memory output. It is in the archive either way."},
		{Key: "archive_keep_days", Group: "General", Type: "int", Label: "Keep archived sessions", Default: d.ArchiveKeepDays, Min: ip(0), Max: ip(36500), Unit: "days",
			Help: "Exited sessions stay in the archive (searchable, reconnectable) this long; 0 = forever. Log files follow the log retention settings."},
		{Key: "remember_passwords", Group: "General", Type: "bool", Label: "Remember passwords for reconnect", Default: d.RememberPasswords,
			Help: "Passwords given when opening a session are kept in the manager's memory only (never on disk) and used to log in again on reconnect."},
		{Key: "autostart", Group: "General", Type: "bool", Label: "Start with Windows", Default: false,
			Help: "Start the manager in the background at logon (current user's Run registry key)."},

		// File transfer
		{Key: "zmodem_enabled", Group: "File transfer", Type: "bool", Label: "Handle rz / sz in the terminal", Default: d.ZmodemEnabled,
			Help: "When a remote command starts a ZMODEM transfer (sz file: download; rz: upload, a file chooser opens), the manager runs it. Needs lrzsz on the remote host."},
		{Key: "download_dir", Group: "File transfer", Type: "dir", Label: "Download folder", Default: d.DownloadDir,
			Help: "Where files sent with sz are saved (agents may choose another folder per request). Existing files are never overwritten."},

		// Logs
		{Key: "log_enabled", Group: "Logs", Type: "bool", Label: "Save session output", Default: d.LogEnabled,
			Help: "Write all output of every session to log files."},
		{Key: "log_dir", Group: "Logs", Type: "dir", Label: "Log directory", Default: d.LogDir,
			Help: "Logs being written switch to the new directory immediately; existing files stay where they are."},
		{Key: "log_rotate_mb", Group: "Logs", Type: "int", Label: "Rotate at size", Default: d.LogRotateMB, Min: ip(0), Max: ip(10240), Unit: "MB",
			Help: "Start a new file when the current one reaches this size; 0 = no size limit."},
		{Key: "log_rotate_daily", Group: "Logs", Type: "bool", Label: "Rotate daily", Default: d.LogRotateDaily,
			Help: "Start a new file at midnight (one file per day)."},
		{Key: "log_compress", Group: "Logs", Type: "bool", Label: "Compress logs (gzip)", Default: d.LogCompress,
			Help: "Rotated files and logs of finished sessions become .log.gz. Downloads and saves decompress automatically."},
		{Key: "log_keep_files", Group: "Logs", Type: "int", Label: "Rotated files kept per session", Default: d.LogKeepFiles, Min: ip(0), Max: ip(100000),
			Help: "Older files of the session are deleted beyond this; 0 = unlimited."},
		{Key: "log_session_max_mb", Group: "Logs", Type: "int", Label: "Log limit per session", Default: d.LogSessionMaxMB, Min: ip(0), Max: ip(1 << 20), Unit: "MB",
			Help: "Disk space one session's logs may use. Beyond it the oldest parts are deleted, except the first (login and context), so one noisy session cannot push out the others; 0 = unlimited."},
		{Key: "log_max_age_days", Group: "Logs", Type: "int", Label: "Delete logs older than", Default: d.LogMaxAgeDays, Min: ip(0), Max: ip(36500), Unit: "days",
			Help: "0 = keep forever."},
		{Key: "log_max_total_mb", Group: "Logs", Type: "int", Label: "Total log size limit", Default: d.LogMaxTotalMB, Min: ip(0), Max: ip(1 << 20), Unit: "MB",
			Help: "When the log directory grows beyond this, the oldest files are deleted; 0 = unlimited."},

		// Agent
		{Key: "output_buffer_mb", Group: "Agent", Type: "int", Label: "In-memory output buffer", Default: d.OutputBufferMB, Min: ip(1), Max: ip(512), Unit: "MB",
			Help: "Output kept in memory per session for output / wait / exec (older output is still in the log)."},
		{Key: "exec_prompt", Group: "Agent", Type: "regex", Label: "exec prompt regex", Default: d.ExecPrompt,
			Help: "exec considers a command finished when the output matches this (the shell prompt)."},
		{Key: "exec_timeout_ms", Group: "Agent", Type: "int", Label: "exec timeout", Default: d.ExecTimeoutMS, Min: ip(1000), Max: ip(3600000), Unit: "ms"},
		{Key: "exec_idle_ms", Group: "Agent", Type: "int", Label: "exec idle time", Default: d.ExecIdleMS, Min: ip(200), Max: ip(600000), Unit: "ms",
			Help: "If no prompt appears, exec returns after output has been quiet this long (reason=idle)."},
		{Key: "review_timeout_seconds", Group: "Agent", Type: "int", Label: "Review timeout", Default: d.ReviewTimeoutSeconds, Min: ip(10), Max: ip(3600), Unit: "s",
			Help: "How long reviewer agents have to approve an agent's input. A reviewer that has not answered by then counts as a rejection."},
		{Key: "human_review_timeout_seconds", Group: "Agent", Type: "int", Label: "Human review timeout", Default: d.HumanReviewTimeoutSeconds, Min: ip(10), Max: ip(3600), Unit: "s",
			Help: "How long you have to answer when a reviewer asks for your review. No answer rejects the input. Writing a note in the dialog stops the timer."},
		{Key: "reviewer_idle_seconds", Group: "Agent", Type: "int", Label: "Reviewer idle limit", Default: d.ReviewerIdleSeconds, Min: ip(30), Max: ip(3600), Unit: "s",
			Help: "A reviewer that has not asked for work (next_review) for this long, and has nothing to decide, is dropped."},
		{Key: "consent_timeout_seconds", Group: "Agent", Type: "int", Label: "Access request timeout", Default: d.ConsentTimeoutSeconds, Min: ip(10), Max: ip(3600), Unit: "s",
			Help: "How long an agent's request waits for you to answer PuTTY's access dialog (windows you opened). The dialog closes when the time is up or the agent disconnects. An agent can pass its own limit to request_access."},

		// Network & security
		{Key: "listen", Group: "Network & security", Type: "string", Label: "Web/API listen address", Default: d.Listen, Restart: true,
			Help: "Local only by default. 0.0.0.0 exposes the API to the network - be careful."},
		{Key: "link_port", Group: "Network & security", Type: "int", Label: "PuTTY link port", Default: d.LinkPort, Min: ip(1024), Max: ip(65535), Restart: true,
			Help: "Local port PuTTY windows use to register with the manager."},
		{Key: "token", Group: "Network & security", Type: "secret", Label: "API token (agents)", ReadOnly: true, Default: "",
			Help: "Used by agents (HTTP, MCP, CLI). Regenerate to change it; the old token stops working immediately."},
		{Key: "putty_url", Group: "Network & security", Type: "secret", Label: "PuTTY Manager URL", ReadOnly: true, Default: "",
			Help: "For PuTTY windows started from another folder: paste into PuTTY > Connection > PuTTY Manager URL (saved with the session or Default Settings). putty.exe in the manager's bin folder finds it without this."},
		{Key: "web_token", Group: "Network & security", Type: "secret", Label: "Web token (you)", ReadOnly: true, Default: "",
			Help: "Signs in the web UI and tray as the user, who can change agent control. Never shown to agents."},
	}
}

func settingDefMap() map[string]SettingDef {
	out := map[string]SettingDef{}
	for _, d := range settingDefs() {
		out[d.Key] = d
	}
	return out
}

// currentSettings returns every setting as key → value.
func (m *Manager) currentSettings() map[string]any {
	var mp map[string]any
	json.Unmarshal(marshalConfig(m.conf()), &mp)
	delete(mp, "web_token")  // never returned; the web UI shows its own copy
	delete(mp, "link_token") // only inside putty_url, for the user
	mp["autostart"] = autostartEnabled()
	return mp
}

type SettingsResult struct {
	Settings        map[string]any `json:"settings"`
	Defs            []SettingDef   `json:"defs"`
	ConfigFile      string         `json:"config_file"`
	Changed         []string       `json:"changed,omitempty"`
	RestartRequired []string       `json:"restart_required,omitempty"`
}

func (m *Manager) settingsResult() *SettingsResult {
	return &SettingsResult{Settings: m.currentSettings(), Defs: settingDefs(), ConfigFile: configPath(),
		RestartRequired: m.pendingRestart()}
}

// pendingRestart lists restart-only settings whose saved value differs
// from what the running manager uses.
func (m *Manager) pendingRestart() []string {
	var out []string
	cur := m.conf()
	if cur.Listen != m.started.Listen {
		out = append(out, "listen")
	}
	if cur.LinkPort != m.started.LinkPort {
		out = append(out, "link_port")
	}
	return out
}

// UpdateSettings validates and applies a partial update, saves it and
// performs side effects (log reconfiguration, autostart ...).
func (m *Manager) UpdateSettings(patch map[string]any) (*SettingsResult, error) {
	defs := settingDefMap()
	m.cfgMu.Lock()
	defer m.cfgMu.Unlock()

	old := m.conf()
	var mp map[string]any
	json.Unmarshal(marshalConfig(old), &mp)

	var changed []string
	var autostart *bool
	keys := make([]string, 0, len(patch))
	for k := range patch {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := patch[k]
		def, ok := defs[k]
		if !ok {
			return nil, fmt.Errorf("unknown setting %q", k)
		}
		if def.ReadOnly {
			return nil, fmt.Errorf("%s cannot be set directly", k)
		}
		v, err := coerceSetting(def, v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
		if k == "autostart" {
			b := v.(bool)
			autostart = &b
			if b != autostartEnabled() {
				changed = append(changed, k)
			}
			continue
		}
		if fmt.Sprint(mp[k]) != fmt.Sprint(v) {
			changed = append(changed, k)
		}
		mp[k] = v
	}
	b, _ := json.Marshal(mp)
	nc := &Config{}
	if err := json.Unmarshal(b, nc); err != nil {
		return nil, err
	}
	if err := validateConfig(nc); err != nil {
		return nil, err
	}
	if autostart != nil && *autostart != autostartEnabled() {
		if err := setAutostart(*autostart); err != nil {
			return nil, fmt.Errorf("autostart: %w", err)
		}
	}
	if err := saveConfig(nc); err != nil {
		return nil, err
	}
	m.cfgPtr.Store(nc)
	m.applyConfig(old, nc)
	if len(changed) > 0 {
		m.logf("settings changed: %s", strings.Join(changed, ", "))
	}
	res := m.settingsResult()
	res.Changed = changed
	return res, nil
}

func coerceSetting(def SettingDef, v any) (any, error) {
	switch def.Type {
	case "bool":
		switch x := v.(type) {
		case bool:
			return x, nil
		case string:
			switch strings.ToLower(x) {
			case "true", "1", "on", "yes":
				return true, nil
			case "false", "0", "off", "no":
				return false, nil
			}
		case float64:
			return x != 0, nil
		}
		return nil, errors.New("expected true/false")
	case "int":
		var n int
		switch x := v.(type) {
		case float64:
			n = int(x)
		case int:
			n = x
		case string:
			if _, err := fmt.Sscan(strings.TrimSpace(x), &n); err != nil {
				return nil, errors.New("expected an integer")
			}
		default:
			return nil, errors.New("expected an integer")
		}
		if def.Min != nil && n < *def.Min {
			return nil, fmt.Errorf("must be >= %d", *def.Min)
		}
		if def.Max != nil && n > *def.Max {
			return nil, fmt.Errorf("must be <= %d", *def.Max)
		}
		return n, nil
	default:
		s, ok := v.(string)
		if !ok {
			return nil, errors.New("expected a string")
		}
		s = strings.TrimSpace(s)
		if def.Type == "enum" {
			for _, e := range def.Enum {
				if s == e {
					return s, nil
				}
			}
			return nil, fmt.Errorf("must be one of %s", strings.Join(def.Enum, ", "))
		}
		return s, nil
	}
}

func validateConfig(c *Config) error {
	if c.PuttyPath != "" {
		st, err := os.Stat(c.PuttyPath)
		if err != nil || st.IsDir() {
			return fmt.Errorf("putty_path: file not found: %s", c.PuttyPath)
		}
	}
	if c.DefaultDesktop == 0 {
		return errors.New("default_desktop: use -1 (current desktop) or 1..20")
	}
	if c.LogDir == "" {
		c.LogDir = defaultLogDir()
	}
	if !filepath.IsAbs(c.LogDir) {
		return errors.New("log_dir: must be an absolute path")
	}
	if err := os.MkdirAll(c.LogDir, 0o700); err != nil {
		return fmt.Errorf("log_dir: %w", err)
	}
	if c.DownloadDir == "" {
		c.DownloadDir = defaultDownloadDir()
	}
	if !filepath.IsAbs(c.DownloadDir) {
		return errors.New("download_dir: must be an absolute path")
	}
	if _, err := regexp.Compile(c.ExecPrompt); err != nil {
		return fmt.Errorf("exec_prompt: %w", err)
	}
	if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	return nil
}

// applyConfig performs side effects of a settings change.
func (m *Manager) applyConfig(old, nc *Config) {
	logChanged := old.LogDir != nc.LogDir || old.LogEnabled != nc.LogEnabled
	if logChanged {
		for _, s := range m.allSessions() {
			s.mu.Lock()
			if s.log.f != nil {
				s.logRotateLocked()
			}
			s.mu.Unlock()
		}
	}
	if old.LogMaxAgeDays != nc.LogMaxAgeDays || old.LogMaxTotalMB != nc.LogMaxTotalMB || old.LogKeepFiles != nc.LogKeepFiles || old.LogSessionMaxMB != nc.LogSessionMaxMB {
		go m.logCleanup()
	}
	if tray != nil {
		tray.refreshAsync()
	}
}

// RegenerateToken replaces the API token; the old one stops working at once.
func (m *Manager) RegenerateToken() (string, error) {
	m.cfgMu.Lock()
	defer m.cfgMu.Unlock()
	nc := *m.conf()
	nc.Token = randHex(16)
	if err := saveConfig(&nc); err != nil {
		return "", err
	}
	m.cfgPtr.Store(&nc)
	m.logf("API token regenerated")
	return nc.Token, nil
}

// ---------------------------------------------------------------------
// HTTP handlers

func (a *API) getSettings(w http.ResponseWriter, r *http.Request) {
	res := a.m.settingsResult()
	if callerOf(r).IsUser() {
		res.Settings["putty_url"] = a.m.LinkURL()
	}
	writeJSON(w, 200, res)
}

func (a *API) patchSettings(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := readJSON(r, &body); err != nil {
		writeErr(w, 400, err)
		return
	}
	// Accept both {"key": value} and {"settings": {...}}.
	if inner, ok := body["settings"].(map[string]any); ok && len(body) == 1 {
		body = inner
	}
	res, err := a.m.UpdateSettings(body)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, res)
}

func (a *API) regenerateWebToken(w http.ResponseWriter, r *http.Request) {
	if !callerOf(r).IsUser() {
		writeErr(w, 403, errors.New("only the user can regenerate the web token"))
		return
	}
	m := a.m
	m.cfgMu.Lock()
	nc := *m.conf()
	nc.WebToken = randHex(16)
	err := saveConfig(&nc)
	if err == nil {
		m.cfgPtr.Store(&nc)
	}
	m.cfgMu.Unlock()
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	m.logf("web token regenerated")
	writeJSON(w, 200, map[string]any{"ok": true, "token": nc.WebToken})
}

func (a *API) regenerateToken(w http.ResponseWriter, r *http.Request) {
	tok, err := a.m.RegenerateToken()
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "token": tok})
}
