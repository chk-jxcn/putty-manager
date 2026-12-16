package main

// Who is calling, and whether an agent may use a given session.
//
// Two credentials exist: the web token (web UI and tray, i.e. the user)
// and the API token (agents: HTTP, MCP, CLI). The user can always use
// every session. An agent may use a session only while its "agent
// control" switch is on; it is on for windows agents opened and off for
// windows the user opened. When it is off, the first agent request makes
// PuTTY ask the user in a dialog. "Allow" turns the switch on, "Deny"
// blocks that agent for the session until the user flips the switch.
//
// This guards against agents acting on the user's own sessions by
// accident; it is not a sandbox against code running as the same
// Windows user (which can read config.json).

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"
)

type ctxKey int

const callerKey ctxKey = 1

type Caller struct {
	Role string // "user" (web token) or "agent" (API token)
	Name string // agent name as far as known
	Via  string // web, MCP, HTTP API
	Addr string // remote address
}

func (c *Caller) IsUser() bool { return c != nil && c.Role == "user" }

// Key identifies an agent for remembered denials.
func (c *Caller) Key() string { return c.Via + "|" + c.Name }

func (c *Caller) Label() string {
	if c == nil {
		return "unknown"
	}
	return fmt.Sprintf("%s (via %s)", c.Name, c.Via)
}

func callerOf(r *http.Request) *Caller {
	if c, ok := r.Context().Value(callerKey).(*Caller); ok {
		return c
	}
	return &Caller{Role: "agent", Name: "unknown agent", Via: "HTTP API"}
}

// mcpClients maps Mcp-Session-Id to the client name from initialize.
var mcpClients sync.Map

func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if len(s) > 80 {
		s = s[:80]
	}
	return s
}

func (a *API) callerFor(r *http.Request, role string) *Caller {
	c := &Caller{Role: role, Addr: r.RemoteAddr}
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		c.Addr = h
	}
	if role == "user" {
		c.Name, c.Via = "web UI", "web"
		return c
	}
	c.Via = "HTTP API"
	if strings.HasPrefix(r.URL.Path, "/mcp") {
		c.Via = "MCP"
		if sid := r.Header.Get("Mcp-Session-Id"); sid != "" {
			if v, ok := mcpClients.Load(sid); ok {
				c.Name = v.(string)
			}
		}
	}
	if n := cleanName(r.Header.Get("X-Agent-Name")); n != "" {
		c.Name = n
	}
	if c.Name == "" {
		c.Name = cleanName(r.UserAgent())
	}
	if c.Name == "" {
		c.Name = "unknown agent"
	}
	return c
}

func withCaller(r *http.Request, c *Caller) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), callerKey, c))
}

// AccessError is returned (HTTP 403) when an agent may not use a session.
type AccessError struct{ Msg string }

func (e *AccessError) Error() string { return e.Msg }

type consentWait struct {
	done     chan struct{}
	decision string // allow | deny | timeout | error
	err      error
}

const consentTimeout = 60 * time.Second

// Authorize checks (and if needed asks the user) whether caller may
// perform action on s. It blocks while the PuTTY dialog is open.
func (m *Manager) Authorize(s *Session, c *Caller, action string) error {
	if c == nil || c.IsUser() {
		return nil
	}
	s.mu.Lock()
	if s.AgentControl {
		s.mu.Unlock()
		return nil
	}
	id := s.ID
	if s.denied[c.Key()] {
		s.mu.Unlock()
		return &AccessError{fmt.Sprintf("the user denied %s access to session %s; they can allow it with the session's switch in the PuTTY Manager web UI", c.Name, id)}
	}
	if !s.Online || s.conn == nil {
		s.mu.Unlock()
		return &AccessError{fmt.Sprintf("agent access to session %s is off and its PuTTY window is closed; the user can allow it with the session's switch in the PuTTY Manager web UI", id)}
	}
	cw := s.consent
	owner := cw == nil
	if owner {
		cw = &consentWait{done: make(chan struct{})}
		s.consent = cw
	}
	target := s.Host
	if s.User != "" {
		target = s.User + "@" + target
	}
	text := fmt.Sprintf("An agent wants to access this PuTTY session.\n\n"+
		"Agent:\t%s\nVia:\t%s\nFrom:\t%s\nSession:\t%s  %s  %s\nRequest:\t%s\n\n"+
		"Allow agents to read and control this session?\n\n"+
		"Yes: allow (until you turn it off with the session's switch in PuTTY Manager)\n"+
		"No: deny this agent\n\n(This question closes by itself after %d seconds.)",
		c.Name, c.Via, c.Addr, id, s.Proto, target, action, int(consentTimeout/time.Second))
	s.mu.Unlock()

	if owner {
		m.logf("session %s: asking the user to allow %s (%s)", id, c.Label(), action)
		go func() {
			raw, err := s.Request(consentTimeout+10*time.Second, "askcontrol", text,
				fmt.Sprint(int(consentTimeout/time.Millisecond)))
			var resp struct {
				Decision string `json:"decision"`
			}
			decision := "error"
			if err == nil {
				json.Unmarshal(raw, &resp)
				decision = resp.Decision
			}
			s.mu.Lock()
			switch decision {
			case "allow":
				s.AgentControl = true
				s.denied = nil
			case "deny":
				if s.denied == nil {
					s.denied = map[string]bool{}
				}
				s.denied[c.Key()] = true
			}
			s.consent = nil
			s.changed()
			s.mu.Unlock()
			cw.decision, cw.err = decision, err
			close(cw.done)
			m.logf("session %s: user answered %s for %s", id, decision, c.Label())
			m.listChanged()
		}()
	}
	<-cw.done
	switch cw.decision {
	case "allow":
		return nil
	case "deny":
		return &AccessError{fmt.Sprintf("the user denied agent access to session %s", id)}
	case "timeout":
		return &AccessError{fmt.Sprintf("the user did not answer the access request for session %s within %d seconds", id, int(consentTimeout/time.Second))}
	default:
		return &AccessError{fmt.Sprintf("could not ask the user for access to session %s: %v", id, cw.err)}
	}
}

// SetAgentControl is the user's switch. Flipping it clears remembered
// denials, so with the switch off the next agent request asks again.
func (m *Manager) SetAgentControl(s *Session, on bool) error {
	if s.View().Online {
		arg := "off"
		if on {
			arg = "on"
		}
		if _, err := s.Request(5*time.Second, "agentctl", arg); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.AgentControl = on
	s.denied = nil
	s.changed()
	s.mu.Unlock()
	m.logf("session %s: agent control %v (set by the user)", s.ID, on)
	m.archiveSession(s)
	m.listChanged()
	return nil
}

// gated resolves the session in the URL and checks agent access.
func (a *API) gated(w http.ResponseWriter, r *http.Request, action string) *Session {
	s := a.session(w, r)
	if s == nil {
		return nil
	}
	if err := a.m.Authorize(s, callerOf(r), action); err != nil {
		writeErr(w, 403, err)
		return nil
	}
	return s
}

// toolAction describes an MCP tool call for the consent dialog.
func toolAction(tool string, args map[string]any) string {
	for _, k := range []string{"command", "line", "text", "pattern", "action"} {
		if v, ok := args[k].(string); ok && v != "" {
			if len(v) > 80 {
				v = v[:80] + "..."
			}
			return fmt.Sprintf("%s: %s", tool, v)
		}
	}
	return tool
}
