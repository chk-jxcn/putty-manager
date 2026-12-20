package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Config is persisted in <config folder>\config.json. Every field
// can be changed at runtime through /api/settings (see settings.go).
type Config struct {
	Token     string `json:"token"`      // API token for agents (Bearer)
	WebToken  string `json:"web_token"`  // token of the web UI / tray (the user)
	LinkToken string `json:"link_token"` // PuTTY windows present it when they register (part of the PuTTY Manager URL)
	Listen    string `json:"listen"`     // HTTP API / web UI address (restart to apply)
	LinkPort  int    `json:"link_port"`  // loopback port PuTTY windows connect to (restart to apply)
	PuttyPath string `json:"putty_path"` // putty.exe used for new sessions

	// Default host key policy for sessions launched by the manager:
	// "prompt", "accept-new" (trust on first use) or "accept-any".
	HostKeyPolicy string `json:"hostkey_policy"`
	// How long sessions whose PuTTY has exited stay listed (seconds).
	KeepExitedSeconds int `json:"keep_exited_seconds"`
	// Archived (exited) sessions are kept this many days; 0 = forever.
	ArchiveKeepDays int `json:"archive_keep_days"`
	// Virtual desktop (1-based) for windows opened through the manager
	// when the request does not say; -1 = the user's current desktop.
	DefaultDesktop int `json:"default_desktop"`
	// Keep passwords given to open_session in memory (never on disk) so
	// reconnect can log in again without asking.
	RememberPasswords bool `json:"remember_passwords"`
	// Output kept in memory per session for output/wait/exec (MB).
	OutputBufferMB int `json:"output_buffer_mb"`

	// Defaults for exec.
	ExecPrompt    string `json:"exec_prompt"`
	ExecTimeoutMS int    `json:"exec_timeout_ms"`
	ExecIdleMS    int    `json:"exec_idle_ms"`

	// How long an agent request waits for the user to answer the access
	// dialog of a window the user opened (seconds).
	ConsentTimeoutSeconds int `json:"consent_timeout_seconds"`

	// Command review (review.go): how long reviewers have to decide, and
	// after how long without polling a reviewer is dropped (seconds).
	ReviewTimeoutSeconds int `json:"review_timeout_seconds"`
	ReviewerIdleSeconds  int `json:"reviewer_idle_seconds"`
	// How long the user has to answer a human review (seconds); no
	// answer rejects. Stops once the user starts writing a note.
	HumanReviewTimeoutSeconds int `json:"human_review_timeout_seconds"`

	// File transfers (ZMODEM rz/sz).
	ZmodemEnabled bool   `json:"zmodem_enabled"` // handle rz/sz typed in the terminal
	DownloadDir   string `json:"download_dir"`   // where received files go

	// Session output logs.
	LogEnabled      bool   `json:"log_enabled"`
	LogDir          string `json:"log_dir"`
	LogRotateMB     int    `json:"log_rotate_mb"`      // rotate when the file reaches this size; 0 = no size limit
	LogRotateDaily  bool   `json:"log_rotate_daily"`   // also rotate at midnight
	LogCompress     bool   `json:"log_compress"`       // gzip rotated / finished log files
	LogKeepFiles    int    `json:"log_keep_files"`     // rotated files kept per session; 0 = unlimited
	LogSessionMaxMB int    `json:"log_session_max_mb"` // per-session log limit on disk; 0 = unlimited
	LogMaxAgeDays   int    `json:"log_max_age_days"`   // delete log files older than this; 0 = never
	LogMaxTotalMB   int    `json:"log_max_total_mb"`   // delete oldest files above this total; 0 = unlimited
}

func defaultConfig() *Config {
	return &Config{
		Listen:                    "127.0.0.1:8765",
		LinkPort:                  8766,
		HostKeyPolicy:             "accept-new",
		KeepExitedSeconds:         3600,
		ArchiveKeepDays:           180,
		DefaultDesktop:            2,
		RememberPasswords:         true,
		OutputBufferMB:            8,
		ExecPrompt:                `[$#>%][ \t]*$`,
		ExecTimeoutMS:             60000,
		ExecIdleMS:                10000,
		ConsentTimeoutSeconds:     600,
		ReviewTimeoutSeconds:      300,
		ReviewerIdleSeconds:       180,
		HumanReviewTimeoutSeconds: 300,
		ZmodemEnabled:             true,
		DownloadDir:               defaultDownloadDir(),
		LogEnabled:                true,
		LogDir:                    defaultLogDir(),
		LogRotateMB:               10,
		LogRotateDaily:            true,
		LogCompress:               true,
		LogKeepFiles:              0,
		LogSessionMaxMB:           500,
		LogMaxAgeDays:             30,
		LogMaxTotalMB:             2048,
	}
}

// defaultLogDir is <install>\log, next to the config folder.
func defaultLogDir() string { return filepath.Join(installDir(), "log") }

// configDirFlag is set by --config; without it the config folder is
// <folder of puttymgr.exe>\..\config (e.g. <install>\bin -> <install>\config).
var configDirFlag string

func configDir() string {
	if configDirFlag != "" {
		return configDirFlag
	}
	exe, err := os.Executable()
	if err != nil {
		return "config"
	}
	return filepath.Join(filepath.Dir(filepath.Dir(exe)), "config")
}

// installDir is the folder holding the config folder; log and download
// default to siblings of it.
func installDir() string { return filepath.Dir(configDir()) }

// configArgs passes an explicit --config on to processes we start.
func configArgs() []string {
	if configDirFlag == "" {
		return nil
	}
	return []string{"--config", configDirFlag}
}

func configPath() string { return filepath.Join(configDir(), "config.json") }

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func loadConfig() (*Config, error) {
	dir := configDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := configPath()
	// Defaults first: fields missing from the file keep them.
	cfg := defaultConfig()
	data, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if cfg.Token == "" {
		cfg.Token = randHex(16)
	}
	if cfg.WebToken == "" || cfg.WebToken == cfg.Token {
		cfg.WebToken = randHex(16)
	}
	if cfg.LinkToken == "" {
		cfg.LinkToken = randHex(16)
	}
	if cfg.LogDir == "" {
		cfg.LogDir = defaultLogDir()
	}
	if cfg.DownloadDir == "" {
		cfg.DownloadDir = defaultDownloadDir()
	}
	if cfg.PuttyPath == "" {
		cfg.PuttyPath = guessPuttyPath()
	}
	// Write back so the file always lists every setting.
	if out := marshalConfig(cfg); !bytes.Equal(bytes.TrimSpace(out), bytes.TrimSpace(data)) {
		if err := saveConfig(cfg); err != nil {
			return nil, err
		}
	}
	return cfg, nil
}

func marshalConfig(cfg *Config) []byte {
	data, _ := json.MarshalIndent(cfg, "", "  ")
	return data
}

func saveConfig(cfg *Config) error {
	tmp := configPath() + ".tmp"
	if err := os.WriteFile(tmp, marshalConfig(cfg), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, configPath())
}

func guessPuttyPath() string {
	exe, _ := os.Executable()
	exeDir := filepath.Dir(exe)
	candidates := []string{
		filepath.Join(exeDir, "putty.exe"),
		filepath.Join(exeDir, "..", "Release", "putty.exe"),
		filepath.Join(exeDir, "..", "Debug", "putty.exe"),
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			abs, _ := filepath.Abs(c)
			return abs
		}
	}
	return ""
}
