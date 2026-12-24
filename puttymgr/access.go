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
	"errors"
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

	MCPSession string `json:"-"` // MCP: the client's Mcp-Session-Id
}

// Identity tells connections apart: the MCP session for MCP clients,
// else the route and agent name (X-Agent-Name).
func (c *Caller) Identity() string {
	if c == nil {
		return ""
	}
	if c.MCPSession != "" {
		return "mcp:" + c.MCPSession
	}
	return c.Via + "|" + c.Name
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
			c.MCPSession = sid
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

// consentWait is one question shown in PuTTY. Several agent requests
// may wait for the same answer. The question has no time limit: it stays
// until the user answers, or until every request waiting for it has gone
// (the agent disconnected or gave up), which closes the dialog.
type consentWait struct {
	done      chan struct{}
	decision  string // allow | deny | cancelled | error
	err       error
	waiters   int                // requests waiting (guarded by s.mu)
	cancel    context.CancelFunc // withdraws the question
	cancelled bool               // withdrawn; new requests ask again
	deadline  time.Time          // latest limit of the waiting requests (shown in PuTTY)
}

// maxConsentTimeout caps the limit an agent may ask for.
const maxConsentTimeout = time.Hour

// Authorize checks (and if needed asks the user) whether caller may
// perform action on s. It blocks while the PuTTY dialog is open, until
// the user answers, the configured time limit passes, or ctx (the
// agent's request) ends.
func (m *Manager) Authorize(ctx context.Context, s *Session, c *Caller, action string) error {
	return m.AuthorizeWithin(ctx, s, c, action, 0)
}

// AuthorizeWithin is Authorize with the caller's own time limit
// (0: the consent_timeout_seconds setting).
func (m *Manager) AuthorizeWithin(ctx context.Context, s *Session, c *Caller, action string, timeout time.Duration) error {
	if c == nil || c.IsUser() {
		return nil
	}
	if timeout <= 0 {
		timeout = time.Duration(m.conf().ConsentTimeoutSeconds) * time.Second
	}
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	if timeout > maxConsentTimeout {
		timeout = maxConsentTimeout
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
	owner := cw == nil || cw.cancelled
	var askCtx context.Context
	var prev *consentWait // withdrawn question whose dialog may still be closing
	if owner {
		prev = cw
		cw = &consentWait{done: make(chan struct{})}
		askCtx, cw.cancel = context.WithCancel(context.Background())
		s.consent = cw
	}
	cw.waiters++
	// The dialog shows the latest deadline of the requests waiting for it.
	myDeadline := time.Now().Add(timeout)
	extend := !owner && myDeadline.After(cw.deadline)
	if owner || extend {
		cw.deadline = myDeadline
	}
	target := s.Host
	if s.User != "" {
		target = s.User + "@" + target
	}
	text := fmt.Sprintf("An agent wants to access this PuTTY session.\n\n"+
		"Agent:\t%s\nVia:\t%s\nFrom:\t%s\nSession:\t%s  %s  %s\nRequest:\t%s\n\n"+
		"Allow agents to read and control this session?\n\n"+
		"Allow: allow (until you turn it off with the session's switch in PuTTY Manager)\n"+
		"Deny: deny this agent\n\n(This question closes when the time runs out, or earlier if the agent gives up.)",
		c.Name, c.Via, c.Addr, id, s.Proto, target, action)
	s.mu.Unlock()
	if extend {
		go s.Request(5*time.Second, "askdeadline", fmt.Sprint(time.Until(myDeadline).Milliseconds()))
	}

	// The request waits until the user answers, its time limit passes or
	// the agent goes away; the dialog closes once no request waits for it.
	ctx, stop := context.WithTimeout(ctx, timeout)
	defer stop()

	if owner {
		m.logf("session %s: asking the user to allow %s (%s)", id, c.Label(), action)
		go func() {
			// PuTTY shows one question at a time: let a withdrawn one
			// finish closing first (an agent often retries at once).
			if prev != nil {
				select {
				case <-prev.done:
				case <-askCtx.Done():
				}
			}
			var raw json.RawMessage
			var err error
			sent := askCtx.Err() == nil
			if sent {
				s.mu.Lock()
				left := time.Until(cw.deadline).Milliseconds()
				s.mu.Unlock()
				if left < 1 {
					left = 1
				}
				raw, err = s.RequestCtx(askCtx, "askcontrol", text, fmt.Sprint(left))
			}
			var resp struct {
				Decision string `json:"decision"`
			}
			decision := "error"
			if askCtx.Err() != nil {
				// Every waiting request has gone: close the dialog. PuTTY
				// replies once it is closed, with the user's answer if
				// they clicked at the same moment.
				decision, err = "cancelled", nil
				if sent {
					craw, cerr := s.Request(10*time.Second, "cancelask")
					if cerr != nil {
						m.logf("session %s: closing the access dialog: %v", id, cerr)
					} else if json.Unmarshal(craw, &resp) == nil &&
						(resp.Decision == "allow" || resp.Decision == "deny") {
						decision = resp.Decision
					}
				}
			} else if err == nil {
				json.Unmarshal(raw, &resp)
				decision = resp.Decision
			}
			cw.cancel()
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
			if s.consent == cw {
				s.consent = nil
			}
			s.changed()
			s.mu.Unlock()
			cw.decision, cw.err = decision, err
			close(cw.done)
			m.logf("session %s: user answered %s for %s", id, decision, c.Label())
			m.listChanged()
		}()
	}
	select {
	case <-cw.done:
	case <-ctx.Done():
		s.mu.Lock()
		cw.waiters--
		if cw.waiters == 0 && !cw.cancelled {
			select {
			case <-cw.done:
			default:
				cw.cancelled = true
				cw.cancel()
				m.logf("session %s: access request withdrawn (%s went away)", id, c.Label())
			}
		}
		s.mu.Unlock()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return &AccessError{fmt.Sprintf("the user did not answer the access request for session %s within %s", id, humanDuration(timeout))}
		}
		return &AccessError{fmt.Sprintf("the access request for session %s was withdrawn: %v", id, ctx.Err())}
	}
	s.mu.Lock()
	cw.waiters--
	s.mu.Unlock()
	switch cw.decision {
	case "allow":
		return nil
	case "deny":
		return &AccessError{fmt.Sprintf("the user denied agent access to session %s", id)}
	case "cancelled":
		return &AccessError{fmt.Sprintf("the access request for session %s was withdrawn", id)}
	default:
		return &AccessError{fmt.Sprintf("could not ask the user for access to session %s: %v", id, cw.err)}
	}
}

func humanDuration(d time.Duration) string {
	if d%time.Minute == 0 {
		if d == time.Minute {
			return "1 minute"
		}
		return fmt.Sprintf("%d minutes", int(d/time.Minute))
	}
	if d < 2*time.Second {
		return "1 second"
	}
	return fmt.Sprintf("%d seconds", int(d/time.Second))
}

// requestAccess: POST /api/sessions/{id}/request_access {"timeout_ms": N}
// asks the user (if needed) and blocks until they answer, the limit
// passes or the agent disconnects (which closes the dialog).
func (a *API) requestAccess(w http.ResponseWriter, r *http.Request) {
	s := a.session(w, r)
	if s == nil {
		return
	}
	var body struct {
		TimeoutMS int `json:"timeout_ms"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := a.m.AuthorizeWithin(r.Context(), s, callerOf(r), "request access",
		time.Duration(body.TimeoutMS)*time.Millisecond); err != nil {
		writeErr(w, 403, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "agent_control": true, "session": s.View()})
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
	if err := a.m.Authorize(r.Context(), s, callerOf(r), action); err != nil {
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
