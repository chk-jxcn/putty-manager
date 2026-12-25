package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Event struct {
	Type string `json:"type"`
	Data any    `json:"data"`
}

type pendingLaunch struct {
	ch    chan *Session
	reuse *Session // reconnect: bind the new PuTTY to this session
}

type Manager struct {
	cfgPtr     atomic.Pointer[Config]
	cfgMu      sync.Mutex // serialises settings updates
	started    Config     // config the manager started with (restart-only settings)
	linkSecret string
	linkPort   int // port the PuTTY link actually listens on

	mu       sync.Mutex
	sessions map[string]*Session
	nextID   int
	launches map[string]*pendingLaunch
	arch     archiveStore
	lx       *logIndex // full-text index of the logs (logfts.go)

	evMu       sync.Mutex
	subs       map[chan Event]struct{}
	listTimer  *time.Timer
	outThrottle map[string]time.Time

	rv reviewState // command review (review.go)
}

func NewManager(cfg *Config) *Manager {
	m := &Manager{
		started:     *cfg,
		linkSecret:  cfg.LinkToken,
		sessions:    map[string]*Session{},
		launches:    map[string]*pendingLaunch{},
		subs:        map[chan Event]struct{}{},
		outThrottle: map[string]time.Time{},
		nextID:      1,
		lx:          newLogIndex(),
	}
	m.cfgPtr.Store(cfg)
	m.loadState()
	m.loadArchive()
	return m
}

// conf returns the current configuration (treat as read-only).
func (m *Manager) conf() *Config { return m.cfgPtr.Load() }

func (m *Manager) allSessions() []*Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		out = append(out, s)
	}
	return out
}

func (m *Manager) logf(format string, args ...any) {
	log.Printf(format, args...)
}

type persistedState struct {
	NextID int `json:"next_id"`
}

func (m *Manager) loadState() {
	data, err := os.ReadFile(filepath.Join(configDir(), "state.json"))
	if err != nil {
		return
	}
	var st persistedState
	if json.Unmarshal(data, &st) == nil && st.NextID > m.nextID {
		m.nextID = st.NextID
	}
}

func (m *Manager) saveStateLocked() {
	data, _ := json.Marshal(persistedState{NextID: m.nextID})
	os.WriteFile(filepath.Join(configDir(), "state.json"), data, 0o600)
}

// ListenLink accepts connections from PuTTY windows and advertises the
// port + secret in link.txt.
func (m *Manager) ListenLink() error {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", m.conf().LinkPort))
	if err != nil {
		// fall back to any free port
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
	}
	port := ln.Addr().(*net.TCPAddr).Port
	m.linkPort = port
	content := fmt.Sprintf("port=%d\nsecret=%s\n", port, m.linkSecret)
	if err := os.WriteFile(filepath.Join(configDir(), "link.txt"), []byte(content), 0o600); err != nil {
		return err
	}
	m.logf("PuTTY link listening on 127.0.0.1:%d", port)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				m.logf("link accept: %v", err)
				time.Sleep(time.Second)
				continue
			}
			go m.handleLink(c)
		}
	}()
	return nil
}

func (m *Manager) Shutdown() {
	// Only remove link.txt if it is still ours (a restarted manager may
	// already have written its own).
	p := filepath.Join(configDir(), "link.txt")
	if b, err := os.ReadFile(p); err == nil && strings.Contains(string(b), m.linkSecret) {
		os.Remove(p)
	}
}

func (m *Manager) register(h *helloMsg, conn net.Conn) *Session {
	m.mu.Lock()
	var s *Session
	if h.SID != "" {
		if old, ok := m.sessions[h.SID]; ok {
			old.mu.Lock()
			if !old.Online || old.PID == h.PID {
				s = old
			}
			old.mu.Unlock()
		}
	}
	pl := m.launches[h.LaunchID]
	if s == nil && pl != nil && pl.reuse != nil {
		r := pl.reuse
		r.mu.Lock()
		if !r.Online {
			s = r
		}
		r.mu.Unlock()
		if s != nil {
			if cur, ok := m.sessions[s.ID]; !ok || cur != s {
				if ok {
					s = nil // the id was taken in the meantime
				} else {
					m.sessions[s.ID] = s // was reaped while relaunching
				}
			}
		}
	}
	if s == nil {
		id := h.SID
		m.arch.mu.Lock()
		_, archivedID := m.arch.entries[id]
		m.arch.mu.Unlock()
		if _, taken := m.sessions[id]; id == "" || taken || !strings.HasPrefix(id, "s") || (archivedID && h.SID == "") {
			id = fmt.Sprintf("s%d", m.nextID)
			m.nextID++
		} else if n, err := strconv.Atoi(id[1:]); err == nil && n >= m.nextID {
			m.nextID = n + 1
		}
		m.saveStateLocked()
		s = &Session{mgr: m, ID: id, CreatedAt: time.Now(), notify: make(chan struct{})}
		m.sessions[id] = s
	}
	if h.LaunchID != "" {
		delete(m.launches, h.LaunchID)
	}
	m.mu.Unlock()

	s.mu.Lock()
	s.conn = conn
	s.pending = map[int64]chan json.RawMessage{}
	s.Online = true
	s.PID = h.PID
	s.HWND = h.HWND
	s.Exe = h.Exe
	s.Proto = h.Proto
	s.Host = h.Host
	s.Port = h.Port
	s.User = h.User
	s.Title = h.Title
	s.Cols, s.Rows = h.Cols, h.Rows
	s.Desktop = h.Desktop
	s.Version = h.Version
	s.State = h.State
	s.StateMsg = h.StateMsg
	s.AgentControl = h.AgentCtl // PuTTY keeps the user's decision
	s.outTotal, s.zmTail = 0, nil // PuTTY restarts its count with every hello
	s.ExitedAt = time.Time{}
	if s.State == "connected" && s.ConnectedAt.IsZero() {
		s.ConnectedAt = time.Now()
	}
	if h.Name != "" {
		s.Name = h.Name
	}
	if h.LaunchID != "" {
		s.LaunchID = h.LaunchID
		s.Launched = true
	}
	s.changed()
	s.mu.Unlock()

	m.archiveSession(s)
	if pl != nil {
		pl.ch <- s
	}
	m.listChanged()
	return s
}

func (m *Manager) unregister(s *Session, conn net.Conn) {
	s.mu.Lock()
	if s.conn != conn {
		s.mu.Unlock()
		return
	}
	s.conn = nil
	s.Online = false
	s.State = "exited"
	s.ExitedAt = time.Now()
	s.Prompt = nil
	if s.zm != nil {
		s.zm.Cancel()
	}
	s.logRotateLocked() // finish (and compress) the log; a reconnect starts a new part
	for id, ch := range s.pending {
		close(ch)
		delete(s.pending, id)
	}
	s.changed()
	s.mu.Unlock()
	m.logf("session %s went offline (archived)", s.ID)
	m.archiveSession(s)
	m.listChanged()
}

func (m *Manager) Get(ref string) (*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.sessions[ref]; ok {
		return s, nil
	}
	var found []*Session
	for _, s := range m.sessions {
		s.mu.Lock()
		if s.Name != "" && strings.EqualFold(s.Name, ref) {
			found = append(found, s)
		}
		s.mu.Unlock()
	}
	if len(found) == 1 {
		return found[0], nil
	}
	if len(found) > 1 {
		// prefer the online one
		for _, s := range found {
			if s.Online {
				return s, nil
			}
		}
		return found[0], nil
	}
	return nil, fmt.Errorf("no session %q", ref)
}

func (m *Manager) List() []SessionView {
	m.mu.Lock()
	list := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		list = append(list, s)
	}
	m.mu.Unlock()
	views := make([]SessionView, 0, len(list))
	for _, s := range list {
		views = append(views, s.View())
	}
	sort.Slice(views, func(i, j int) bool {
		ni, _ := strconv.Atoi(strings.TrimPrefix(views[i].ID, "s"))
		nj, _ := strconv.Atoi(strings.TrimPrefix(views[j].ID, "s"))
		return ni < nj
	})
	return views
}

func (m *Manager) Remove(s *Session) {
	m.mu.Lock()
	delete(m.sessions, s.ID)
	m.mu.Unlock()
	s.mu.Lock()
	s.logRotateLocked()
	s.mu.Unlock()
	m.listChanged()
}

// reaper drops sessions that exited a while ago.
func (m *Manager) reaper() {
	for range time.Tick(30 * time.Second) {
		keep := time.Duration(m.conf().KeepExitedSeconds) * time.Second
		var drop []*Session
		m.mu.Lock()
		for _, s := range m.sessions {
			s.mu.Lock()
			if !s.Online && !s.ExitedAt.IsZero() && time.Since(s.ExitedAt) > keep {
				drop = append(drop, s)
			}
			s.mu.Unlock()
		}
		m.mu.Unlock()
		for _, s := range drop {
			m.Remove(s)
		}
	}
}

// ---------------------------------------------------------------------
// Events (for the web UI)

func (m *Manager) Subscribe() chan Event {
	ch := make(chan Event, 64)
	m.evMu.Lock()
	m.subs[ch] = struct{}{}
	m.evMu.Unlock()
	return ch
}

func (m *Manager) Unsubscribe(ch chan Event) {
	m.evMu.Lock()
	delete(m.subs, ch)
	m.evMu.Unlock()
}

func (m *Manager) broadcast(ev Event) {
	m.evMu.Lock()
	defer m.evMu.Unlock()
	for ch := range m.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (m *Manager) listChanged() {
	m.evMu.Lock()
	if m.listTimer == nil {
		m.listTimer = time.AfterFunc(100*time.Millisecond, func() {
			m.evMu.Lock()
			m.listTimer = nil
			m.evMu.Unlock()
			m.broadcast(Event{Type: "sessions", Data: m.List()})
		})
	}
	m.evMu.Unlock()
}

func (m *Manager) outputEvent(s *Session) {
	m.evMu.Lock()
	last := m.outThrottle[s.ID]
	if time.Since(last) < 500*time.Millisecond {
		m.evMu.Unlock()
		return
	}
	m.outThrottle[s.ID] = time.Now()
	m.evMu.Unlock()
	m.broadcast(Event{Type: "output", Data: map[string]any{"id": s.ID, "total": s.OutTotal()}})
}

// LinkURL is what a PuTTY window needs to find this manager: paste it into
// PuTTY's "PuTTY Manager URL" setting (Connection panel), or the manager
// passes it with -mgr-url to the windows it starts.
func (m *Manager) LinkURL() string {
	return fmt.Sprintf("pmgr://%s@127.0.0.1:%d", m.linkSecret, m.linkPort)
}
