package main

// Reconnecting a disconnected session under the same session id.
//
//   - PuTTY window still open (state closed/error): ask PuTTY to restart
//     the session in place, like its "Restart Session" menu item. A
//     -pwfile password given at launch is reused by PuTTY itself.
//   - PuTTY window gone (state exited): start a new PuTTY with the
//     original parameters and bind it to the same session (same id,
//     output offsets continue, same log set).
//
// Login prompts that still appear are answered with the remembered (or
// supplied) username/password.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

type ReconnectRequest struct {
	Force     bool   `json:"force"`      // also reconnect a session that is still connected (drops it first)
	Password  string `json:"password"`   // password to log in with (else the remembered one)
	Wait      *bool  `json:"wait"`       // wait until connected / a login prompt needs input (default true)
	TimeoutMS int    `json:"timeout_ms"` // default 30000
	Desktop   int    `json:"desktop"`    // relaunch only: 0 = where the window was
	Activate  bool   `json:"activate"`   // relaunch only

	Caller *Caller         `json:"-"` // who asks (review of custom login steps)
	Ctx    context.Context `json:"-"`
}

type ReconnectResult struct {
	Session  SessionView `json:"session"`
	Method   string      `json:"method"` // restart | relaunch
	Since    int64       `json:"since"`  // output offset before reconnecting
	Waited   string      `json:"waited,omitempty"`
	Login    string      `json:"login,omitempty"`
	Screen   string      `json:"screen,omitempty"`
	Command  []string    `json:"command,omitempty"`
	Warnings []string    `json:"warnings,omitempty"`
}

var errStillConnected = errors.New("session is still connected; pass force=true to drop the connection and reconnect")

var (
	passwordPromptRe = regexp.MustCompile(`(?i)(password|passphrase|密码)`)
	userPromptRe     = regexp.MustCompile(`(?i)(login as|user ?name|login)`)
)

func (m *Manager) Reconnect(s *Session, req ReconnectRequest) (*ReconnectResult, error) {
	timeout := time.Duration(req.TimeoutMS) * time.Millisecond
	if req.TimeoutMS <= 0 {
		timeout = 30 * time.Second
	}
	deadline := time.Now().Add(timeout)

	s.mu.Lock()
	if req.Password != "" && m.conf().RememberPasswords {
		s.secret = req.Password
	}
	pw := req.Password
	if pw == "" {
		pw = s.secret
	}
	var lr *LaunchRequest
	if s.launchReq != nil {
		c := *s.launchReq
		lr = &c
	}
	online, state, desktop := s.Online, s.State, s.Desktop
	agentCtl := s.AgentControl
	host, port, proto, user, name := s.Host, s.Port, s.Proto, s.User, s.Name
	since := s.base + int64(len(s.buf))
	s.lastInput = since // "output since last input" now means since the reconnect
	s.mu.Unlock()

	res := &ReconnectResult{Since: since}
	effProto := proto
	if lr != nil && lr.Protocol != "" {
		effProto = lr.Protocol
	}

	relaunch := !online
	if online {
		switch state {
		case "closed", "error":
		default:
			if !req.Force {
				return nil, errStillConnected
			}
		}
		args := []string{}
		if req.Force {
			args = append(args, "force")
		}
		if _, err := s.Request(5*time.Second, "restart", args...); err != nil {
			return nil, fmt.Errorf("restart: %w", err)
		}
		{
			res.Method = "restart"
			m.logf("session %s: restarting in its window", s.ID)
			// Wait (briefly) for PuTTY to leave the old closed/error state.
			start := time.Now()
			for time.Since(start) < 3*time.Second {
				ch := s.waitCh()
				if v := s.View(); (v.State != state && v.State != "closed") || !v.Online {
					break
				}
				select {
				case <-ch:
				case <-time.After(200 * time.Millisecond):
				}
			}
			// Terminal-typed logins (telnet ...) are not remembered by PuTTY.
			if lr != nil && effProto != "ssh" {
				l := *lr
				l.Password = pw
				if steps := loginSteps(l, effProto); len(steps) > 0 {
					res.Login = m.runLoginStepsGated(req.Ctx, s, req.Caller, steps, l.LoginSteps, since)
				}
			}
		}
	}
	if relaunch {
		if lr == nil {
			if host == "" {
				return nil, errors.New("cannot reconnect: the session's host is unknown (window was opened without one)")
			}
			lr = &LaunchRequest{Host: host, Port: port, Protocol: proto, Username: user}
		}
		lr.Password = pw
		lr.Name = name
		lr.Caller, lr.Ctx = req.Caller, req.Ctx
		lr.reuse = s
		lr.AgentControl = &agentCtl
		lr.Desktop = req.Desktop
		if lr.Desktop == 0 && desktop > 0 {
			lr.Desktop = desktop
		}
		if req.Activate {
			t := true
			lr.Activate = &t
		}
		lr.TimeoutMS = int(time.Until(deadline).Milliseconds())
		if lr.TimeoutMS < 5000 {
			lr.TimeoutMS = 5000
		}
		lres, err := m.Launch(*lr)
		if err != nil {
			return nil, fmt.Errorf("relaunch: %w", err)
		}
		res.Method = "relaunch"
		res.Command = lres.Command
		res.Login = lres.Autologin
		res.Warnings = append(res.Warnings, lres.Warnings...)
		m.logf("session %s: relaunched", s.ID)
	}

	if req.Wait == nil || *req.Wait {
		res.Waited = m.waitReconnected(s, deadline, user, pw)
		time.Sleep(150 * time.Millisecond)
		if scr, err := s.Snapshot(0, false); err == nil {
			res.Screen = scr.Text()
		}
	}
	res.Session = s.View()
	return res, nil
}

// waitReconnected waits for "connected", answering PuTTY login prompts
// (username / password) once each when we know the answer.
func (m *Manager) waitReconnected(s *Session, deadline time.Time, user, pw string) string {
	sentUser, sentPw := false, false
	var answered time.Time
	for {
		ch := s.waitCh()
		v := s.View()
		switch v.State {
		case "connected":
			return "connected"
		case "auth":
			if p := v.Prompt; p != nil && len(p.Prompts) > 0 && p.At.After(answered) {
				last := p.Prompts[len(p.Prompts)-1]
				switch {
				case !last.Echo && passwordPromptRe.MatchString(last.Text) && pw != "" && !sentPw:
					sentPw, answered = true, time.Now()
					s.SendInput([]InputItem{{Line: pw}})
					continue
				case last.Echo && userPromptRe.MatchString(last.Text) && user != "" && !sentUser:
					sentUser, answered = true, time.Now()
					s.SendInput([]InputItem{{Line: user}})
					continue
				}
				if time.Since(p.At) > 1500*time.Millisecond {
					return "waiting for login input: " + strings.TrimSpace(last.Text)
				}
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

// Disconnect drops the connection but keeps the PuTTY window open.
func (m *Manager) Disconnect(s *Session) error {
	_, err := s.Request(5*time.Second, "disconnect")
	return err
}

// ---------------------------------------------------------------------
// HTTP handlers

func (a *API) reconnect(w http.ResponseWriter, r *http.Request) {
	s, err := a.m.GetOrRestore(r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	if err := a.m.Authorize(r.Context(), s, callerOf(r), "reconnect"); err != nil {
		writeErr(w, 403, err)
		return
	}
	var req ReconnectRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	req.Caller, req.Ctx = callerOf(r), r.Context()
	res, err := a.m.Reconnect(s, req)
	if err != nil {
		code := 400
		if errors.Is(err, errStillConnected) {
			code = 409
		}
		writeErr(w, code, err)
		return
	}
	writeJSON(w, 200, res)
}

func (a *API) disconnect(w http.ResponseWriter, r *http.Request) {
	s := a.gated(w, r, "disconnect")
	if s == nil {
		return
	}
	if err := a.m.Disconnect(s); err != nil {
		writeErr(w, statusFor(err), err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "session": s.View()})
}
