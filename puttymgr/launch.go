package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type LoginStep struct {
	Expect    string   `json:"expect"`               // regex to wait for (optional)
	Line      string   `json:"line,omitempty"`       // then type this + Enter
	Text      string   `json:"text,omitempty"`       // or type this
	Keys      []string `json:"keys,omitempty"`       // or press these keys
	TimeoutMS int      `json:"timeout_ms,omitempty"` // default 20000
}

type LaunchRequest struct {
	Host         string   `json:"host"`
	Port         int      `json:"port"`
	Protocol     string   `json:"protocol"` // ssh (default) | telnet | serial | raw | rlogin
	Username     string   `json:"username"`
	Password     string   `json:"password"`
	SavedSession string   `json:"saved_session"`
	Name         string   `json:"name"`     // label for this session (usable instead of the id)
	Desktop      int      `json:"desktop"`  // virtual desktop (1-based); 0/omitted = default_desktop (2); -1 = current
	Activate     *bool    `json:"activate"` // bring window to front (default false)
	HostKey      string   `json:"hostkey"`  // prompt | accept-new | accept-any
	SerialConfig string   `json:"serial_config"`
	ExtraArgs    []string `json:"extra_args"`
	Cols         int      `json:"cols"`
	Rows         int      `json:"rows"`

	// Login automation for prompts typed into the terminal (telnet,
	// serial consoles ...). For SSH the password is handed to PuTTY
	// directly and these are not needed.
	Autologin      *bool       `json:"autologin"`
	LoginPrompt    string      `json:"login_prompt"`
	PasswordPrompt string      `json:"password_prompt"`
	LoginSteps     []LoginStep `json:"login_steps"`

	// Who asks (for the review of custom login steps); set by the handlers.
	Caller *Caller         `json:"-"`
	Ctx    context.Context `json:"-"`

	// Waiting
	WaitConnected bool   `json:"wait_connected"` // wait until logged in / connected
	WaitPattern   string `json:"wait_pattern"`   // wait until output matches this regex (e.g. a shell prompt)
	TimeoutMS     int    `json:"timeout_ms"`     // overall wait limit (default 30000)

	// Whether agents may use the window without asking. Forced on when
	// an agent opens it; the user may choose (default off).
	AgentControl *bool `json:"agent_control,omitempty"`

	reuse *Session // internal: reconnect binds the new window to this session
}

type LaunchResult struct {
	Session   SessionView `json:"session"`
	Command   []string    `json:"command"`
	Autologin string      `json:"autologin,omitempty"`
	Waited    string      `json:"waited,omitempty"`
	Screen    string      `json:"screen,omitempty"`
	Warnings  []string    `json:"warnings,omitempty"`
}

func (m *Manager) Launch(req LaunchRequest) (*LaunchResult, error) {
	putty := m.conf().PuttyPath
	if putty == "" {
		putty = guessPuttyPath()
	}
	if putty == "" {
		return nil, errors.New("putty.exe not found: set putty_path in " + filepath.Join(configDir(), "config.json"))
	}
	if req.Host == "" && req.SavedSession == "" {
		return nil, errors.New("host or saved_session is required")
	}
	proto := strings.ToLower(req.Protocol)
	effProto := proto
	if req.SavedSession != "" {
		ss, ok := GetSavedSession(req.SavedSession)
		if !ok {
			return nil, fmt.Errorf("saved session %q not found", req.SavedSession)
		}
		if effProto == "" {
			effProto = ss.Protocol
		}
	}
	if proto == "" && req.SavedSession == "" {
		proto, effProto = "ssh", "ssh"
	}
	if effProto == "" {
		effProto = "ssh"
	}

	launchID := randHex(8)
	var args []string
	if req.SavedSession != "" {
		args = append(args, "-load", req.SavedSession)
	}
	switch proto {
	case "":
	case "ssh", "telnet", "raw", "rlogin", "serial", "supdup":
		args = append(args, "-"+proto)
	default:
		return nil, fmt.Errorf("unknown protocol %q", proto)
	}
	if req.Port > 0 {
		args = append(args, "-P", strconv.Itoa(req.Port))
	}
	if req.Username != "" && effProto != "serial" && effProto != "raw" {
		args = append(args, "-l", req.Username)
	}
	var pwfile string
	if req.Password != "" && effProto == "ssh" {
		dir := filepath.Join(configDir(), "tmp")
		os.MkdirAll(dir, 0o700)
		pwfile = filepath.Join(dir, "pw-"+launchID+".txt")
		if err := os.WriteFile(pwfile, []byte(req.Password+"\n"), 0o600); err != nil {
			return nil, err
		}
		args = append(args, "-pwfile", pwfile)
		defer func() {
			// PuTTY reads the file while parsing its command line, so it is
			// safe to delete once the window has registered (or we gave up).
			go func() {
				time.Sleep(2 * time.Second)
				os.Remove(pwfile)
			}()
		}()
	}
	if req.SerialConfig != "" {
		args = append(args, "-sercfg", req.SerialConfig)
	}
	args = append(args, "-mgr-launch", launchID, "-mgr-url", m.LinkURL())
	desktop := req.Desktop
	if desktop == 0 {
		desktop = m.conf().DefaultDesktop
	}
	if desktop > 0 {
		args = append(args, "-mgr-desktop", strconv.Itoa(desktop))
	}
	if req.Activate == nil || !*req.Activate {
		args = append(args, "-mgr-noactivate")
	}
	hk := req.HostKey
	if hk == "" {
		hk = m.conf().HostKeyPolicy
	}
	args = append(args, "-mgr-hostkey", hk)
	if req.Name != "" {
		args = append(args, "-mgr-name", req.Name)
	}
	if req.AgentControl != nil && *req.AgentControl {
		args = append(args, "-mgr-agentctl", "on")
	} else {
		args = append(args, "-mgr-agentctl", "off")
	}
	args = append(args, req.ExtraArgs...)
	if req.Host != "" {
		args = append(args, req.Host)
	}

	shown := make([]string, 0, len(args)+1)
	shown = append(shown, putty)
	for i, a := range args {
		if i > 0 && args[i-1] == "-pwfile" {
			a = "<password file>"
		}
		if i > 0 && args[i-1] == "-mgr-url" {
			a = "<manager URL>"
		}
		shown = append(shown, a)
	}

	pl := &pendingLaunch{ch: make(chan *Session, 1), reuse: req.reuse}
	m.mu.Lock()
	m.launches[launchID] = pl
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.launches, launchID)
		m.mu.Unlock()
	}()

	// Start PuTTY detached from the manager so closing or restarting the
	// manager never takes the PuTTY windows with it.
	cmd, err := startDetached(putty, args)
	if err != nil {
		return nil, fmt.Errorf("start putty: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	timeout := time.Duration(req.TimeoutMS) * time.Millisecond
	if req.TimeoutMS <= 0 {
		timeout = 30 * time.Second
	}
	deadline := time.Now().Add(timeout)

	var s *Session
	select {
	case s = <-pl.ch:
	case err := <-exited:
		// PuTTY writes why it could not start (e.g. unknown host) here
		// instead of showing a dialog on the user's desktop.
		errFile := filepath.Join(configDir(), "tmp", "launch-"+launchID+".err")
		if b, rerr := os.ReadFile(errFile); rerr == nil {
			os.Remove(errFile)
			return nil, fmt.Errorf("%s", strings.Join(strings.Fields(string(b)), " "))
		}
		return nil, fmt.Errorf("putty exited before registering (%v); command: %s", err, strings.Join(shown, " "))
	case <-time.After(time.Until(deadline)):
		return nil, fmt.Errorf("putty (pid %d) did not register within %v. It may be showing an error dialog; command: %s",
			cmd.Process.Pid, timeout, strings.Join(shown, " "))
	}

	// Remember how to reconnect (password only in memory, if allowed).
	saved := req
	saved.Password, saved.reuse = "", nil
	saved.WaitConnected, saved.WaitPattern, saved.TimeoutMS, saved.Activate = false, "", 0, nil
	saved.Desktop = 0
	s.mu.Lock()
	s.launchReq = &saved
	if req.Password != "" && m.conf().RememberPasswords {
		s.secret = req.Password
	}
	s.mu.Unlock()

	res := &LaunchResult{Command: shown}
	if req.Cols > 0 && req.Rows > 0 {
		if _, err := s.Request(5*time.Second, "resize", strconv.Itoa(req.Cols), strconv.Itoa(req.Rows)); err != nil {
			res.Warnings = append(res.Warnings, "resize: "+err.Error())
		}
	}

	// Login automation for terminal-typed logins.
	steps := loginSteps(req, effProto)
	if len(steps) > 0 {
		res.Autologin = m.runLoginStepsGated(req.Ctx, s, req.Caller, steps, req.LoginSteps, 0)
	}

	if req.WaitConnected {
		res.Waited = m.waitConnected(s, deadline)
	}
	if req.WaitPattern != "" {
		to := int(time.Until(deadline).Milliseconds())
		if to < 1000 {
			to = 1000
		}
		var zero int64
		wr, err := s.Wait(WaitOptions{Pattern: req.WaitPattern, Since: &zero, TimeoutMS: to})
		if err != nil {
			res.Waited = "pattern: " + err.Error()
		} else if wr.Matched {
			res.Waited = "pattern matched"
		} else {
			res.Waited = "pattern: " + wr.Reason
		}
	}
	if req.WaitConnected || req.WaitPattern != "" || len(steps) > 0 {
		time.Sleep(150 * time.Millisecond)
		if scr, err := s.Snapshot(0, false); err == nil {
			res.Screen = scr.Text()
		}
	}
	res.Session = s.View()
	return res, nil
}

// waitConnected waits until the session reaches state "connected", or
// is stuck waiting for a password/host key, or closes.
func (m *Manager) waitConnected(s *Session, deadline time.Time) string {
	for {
		ch := s.waitCh()
		v := s.View()
		switch v.State {
		case "connected":
			return "connected"
		case "auth":
			// Give a supplied password a moment to be consumed.
			if v.Prompt != nil && time.Since(v.Prompt.At) > 1500*time.Millisecond {
				return "waiting for login input: " + v.StateMsg
			}
		case "hostkey":
			return "waiting for host key confirmation in the PuTTY window"
		case "error", "closed", "exited":
			return v.State + ": " + v.StateMsg
		}
		if time.Now().After(deadline) {
			return "timeout (state " + v.State + ")"
		}
		select {
		case <-ch:
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// loginSteps builds the prompt/answer steps for logins typed into the
// terminal (telnet, serial consoles ...) plus any custom login_steps.
func loginSteps(req LaunchRequest, effProto string) []LoginStep {
	auto := req.Autologin == nil || *req.Autologin
	var steps []LoginStep
	if auto && effProto != "ssh" && (req.Username != "" || req.Password != "") {
		lp := req.LoginPrompt
		if lp == "" {
			lp = `(?i)(login|user ?name|user)\s*:\s*$`
		}
		pp := req.PasswordPrompt
		if pp == "" {
			pp = `(?i)password\s*:\s*$`
		}
		if req.Username != "" {
			steps = append(steps, LoginStep{Expect: lp, Line: req.Username})
		}
		if req.Password != "" {
			steps = append(steps, LoginStep{Expect: pp, Line: req.Password})
		}
	}
	return append(steps, req.LoginSteps...)
}

// runLoginStepsGated runs login steps; if there are custom steps (not
// just the user name and password), the session's reviewers see them
// first.
func (m *Manager) runLoginStepsGated(ctx context.Context, s *Session, c *Caller, steps, custom []LoginStep, since int64) string {
	if len(custom) == 0 || c == nil {
		return runLoginSteps(s, steps, since)
	}
	res, err := m.Gate(ctx, s, c, "login_steps", loginStepsText(custom), false, func() (any, error) {
		return runLoginSteps(s, steps, since), nil
	})
	if err != nil {
		return "not run: " + err.Error()
	}
	if str, ok := res.(string); ok {
		return str
	}
	if mm, ok := res.(map[string]any); ok {
		if v, ok := mm["result"].(string); ok {
			return v + " (reviewed)"
		}
	}
	return "ok"
}

// runLoginSteps waits for each step's prompt (in output after since) and
// answers it. Returns "ok" or what went wrong.
func runLoginSteps(s *Session, steps []LoginStep, since int64) string {
	for i, st := range steps {
		if st.Expect != "" {
			to := st.TimeoutMS
			if to <= 0 {
				to = 20000
			}
			sv := since
			wr, err := s.Wait(WaitOptions{Pattern: st.Expect, Since: &sv, TimeoutMS: to})
			if err != nil {
				return fmt.Sprintf("step %d: %v", i+1, err)
			}
			if !wr.Matched {
				return fmt.Sprintf("step %d: waiting for %q: %s", i+1, st.Expect, wr.Reason)
			}
		}
		off, err := s.SendInput([]InputItem{{Line: st.Line, Text: st.Text, Keys: st.Keys}})
		if err != nil {
			return fmt.Sprintf("step %d: %v", i+1, err)
		}
		since = off
	}
	return "ok"
}
