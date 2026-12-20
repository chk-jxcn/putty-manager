package main

// Command review.
//
// An agent can take the reviewer role for some sessions or for all of
// them ('*', which includes sessions opened later). While a session has
// reviewers, everything another agent types into it (send_input,
// exec_command, file transfers, custom login steps) is first shown to
// every reviewer, together with the session's recent output. It reaches
// PuTTY only when all of them approve; one rejection stops it, and the
// sending agent gets every reviewer's reason. The sending agent's call
// blocks while the review runs, and a session reviews one request at a
// time, so commands reach the session in order. A bare Ctrl-C is never
// held back (an agent must always be able to stop a runaway command),
// and what the user types (in PuTTY or the web UI) is not reviewed.
//
// Reviewers poll for work (next_review). One that has not polled for
// reviewer_idle_seconds, and has nothing to decide, is dropped. One that
// does not decide within review_timeout_seconds rejects by silence.
//
// Every agent command (reviewed or not), every review and decision and
// every reviewer start/stop goes to <log_dir>\commands\commands-
// YYYY-MM-DD.jsonl (JSON lines), which command_history searches.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Reviewer struct {
	ID       string           `json:"id"`
	Name     string           `json:"name"`
	Agent    string           `json:"agent"` // the reviewing agent (name and route)
	Sessions []string         `json:"sessions"`
	Since    time.Time        `json:"since"`
	LastSeen time.Time        `json:"last_seen"`
	seen     map[string]int64 // session id -> output offset already shown
	wake     chan struct{}    // closed when there is new work
	ident    string           // the connection that took the role (Caller.Identity)
}

func (r *Reviewer) covers(sid string) bool {
	for _, x := range r.Sessions {
		if x == "*" || x == sid {
			return true
		}
	}
	return false
}

type ReviewDecision struct {
	Reviewer   string    `json:"reviewer"`
	ReviewerID string    `json:"reviewer_id"`
	Approve    bool      `json:"approve"`
	Reason     string    `json:"reason,omitempty"`
	At         time.Time `json:"at"`
}

type Review struct {
	ID          string            `json:"id"`
	Session     string            `json:"session"`
	SessionName string            `json:"session_name,omitempty"`
	Host        string            `json:"host,omitempty"`
	Agent       string            `json:"agent"`
	Kind        string            `json:"kind"` // input | exec | upload | download | login_steps
	Commands    []string          `json:"commands"`
	Created     time.Time         `json:"created"`
	Deadline    time.Time         `json:"deadline"`
	Reviewers   []string          `json:"reviewers"`
	Decisions   []ReviewDecision  `json:"decisions"`
	Outcome     string            `json:"outcome,omitempty"` // approved | rejected | timeout | withdrawn
	Human       *HumanReview      `json:"human_review,omitempty"`
	required    map[string]string // reviewer id -> name
	done        chan struct{}
	bump        chan struct{} // Deadline changed (Gate re-arms its timer)
}

// HumanReview: a reviewer asked the user (dialog in the session's PuTTY).
type HumanReview struct {
	RequestedBy string     `json:"requested_by"`
	Question    string     `json:"question"`
	Requested   time.Time  `json:"requested"`
	Deadline    time.Time  `json:"deadline"`
	Writing     bool       `json:"user_writing,omitempty"` // the user is writing a note: no time limit
	Decision    string     `json:"decision,omitempty"`     // approve | reject | timeout | cancelled | error
	Note        string     `json:"note,omitempty"`         // the user's note (for the reviewers)
	Answered    *time.Time `json:"answered,omitempty"`
	done        chan struct{}
	wake        chan struct{} // Writing changed
	cancel      context.CancelFunc
}

// snapshotLocked copies a review for use outside rv.mu.
func (rv *Review) snapshotLocked() Review {
	cp := *rv
	cp.Decisions = append([]ReviewDecision(nil), rv.Decisions...)
	cp.Reviewers = append([]string(nil), rv.Reviewers...)
	if rv.Human != nil {
		h := *rv.Human
		cp.Human = &h
	}
	return cp
}

func (rv *Review) bumpLocked() {
	if rv.bump == nil {
		return
	}
	select {
	case rv.bump <- struct{}{}:
	default:
	}
}

// CommandRecord is one line of the command log.
type CommandRecord struct {
	Time       time.Time        `json:"time"`
	Type       string           `json:"type"` // command | review | decision | reviewer
	Session    string           `json:"session,omitempty"`
	Host       string           `json:"host,omitempty"`
	Agent      string           `json:"agent,omitempty"`
	Kind       string           `json:"kind,omitempty"`
	Commands   []string         `json:"commands,omitempty"`
	ReviewID   string           `json:"review_id,omitempty"`
	Status     string           `json:"status,omitempty"` // command: done | error | rejected | timeout | withdrawn
	Reviewers  []string         `json:"reviewers,omitempty"`
	Decisions  []ReviewDecision `json:"decisions,omitempty"`
	Result     any              `json:"result,omitempty"`
	Error      string           `json:"error,omitempty"`
	Reviewer   string           `json:"reviewer,omitempty"`
	ReviewerID string           `json:"reviewer_id,omitempty"`
	Approve    *bool            `json:"approve,omitempty"`
	Reason     string           `json:"reason,omitempty"`
	Event      string           `json:"event,omitempty"` // reviewer: start | update | stop | expired; human: request | answer
	Sessions   []string         `json:"sessions,omitempty"`
	Question   string           `json:"question,omitempty"` // human: the reviewer's question
	Decision   string           `json:"decision,omitempty"` // human: approve | reject | timeout | cancelled | error
	Note       string           `json:"note,omitempty"`     // human: the user's note
	NoteHidden bool             `json:"note_hidden,omitempty"`
}

type reviewState struct {
	mu        sync.Mutex // never held while taking a Session's mu
	reviewers map[string]*Reviewer
	reviews   map[string]*Review
	recent    map[string][]CommandRecord // session id -> latest command records
	logMu     sync.Mutex
}

// ReviewError: the reviewers did not let the input through.
type ReviewError struct {
	Msg    string
	Review *Review
}

func (e *ReviewError) Error() string { return e.Msg }

func (m *Manager) rvInit() {
	if m.rv.reviewers == nil {
		m.rv.reviewers = map[string]*Reviewer{}
		m.rv.reviews = map[string]*Review{}
		m.rv.recent = map[string][]CommandRecord{}
	}
}

func (m *Manager) reviewTimes() (timeout, idle time.Duration) {
	cfg := m.conf()
	timeout = time.Duration(cfg.ReviewTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	idle = time.Duration(cfg.ReviewerIdleSeconds) * time.Second
	if idle <= 0 {
		idle = 3 * time.Minute
	}
	return
}

// ---------------------------------------------------------------------
// Reviewers

func (m *Manager) StartReviewer(c *Caller, id, name string, sessions []string) (*Reviewer, error) {
	var ids []string
	for _, ref := range sessions {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		if ref == "*" || ref == "all" {
			ids = []string{"*"}
			break
		}
		s, err := m.Get(ref)
		if err != nil {
			return nil, err
		}
		ids = append(ids, s.ID)
	}
	if len(ids) == 0 {
		return nil, errors.New("'sessions' is required: session ids, or '*' for all sessions (also ones opened later)")
	}
	name = cleanName(name)
	if name == "" && c != nil {
		name = c.Name
	}
	m.rv.mu.Lock()
	m.rvInit()
	event := "update"
	r := m.rv.reviewers[id]
	if id != "" && r == nil {
		m.rv.mu.Unlock()
		return nil, fmt.Errorf("unknown reviewer id %q (it may have been dropped after a long silence); call start_review without reviewer_id", id)
	}
	if r != nil && r.ident != c.Identity() {
		m.rv.mu.Unlock()
		return nil, errNotYourReviewer(id)
	}
	if r == nil {
		event = "start"
		r = &Reviewer{ID: "r" + randHex(6), Since: time.Now(), seen: map[string]int64{},
			wake: make(chan struct{}), ident: c.Identity()}
		if c != nil {
			r.Agent = c.Label()
		}
		m.rv.reviewers[r.ID] = r
	}
	if name != "" {
		r.Name = name
	}
	if r.Name == "" {
		r.Name = r.ID
	}
	r.Sessions = ids
	r.LastSeen = time.Now()
	cp := *r
	m.rv.mu.Unlock()
	m.cmdLog(CommandRecord{Type: "reviewer", Event: event, Reviewer: cp.Name, ReviewerID: cp.ID,
		Agent: cp.Agent, Sessions: cp.Sessions})
	m.logf("reviewer %s (%s): %s for %s", cp.Name, cp.ID, event, strings.Join(cp.Sessions, ","))
	m.listChanged()
	return &cp, nil
}

func errNotYourReviewer(id string) error {
	return &AccessError{fmt.Sprintf("reviewer id %q belongs to another connection; only the connection that called start_review can use it", id)}
}

// IsReviewer: the caller's connection holds the reviewer role. Reviewers
// only watch and decide: they cannot type into, open, close or change
// anything (see reviewerMayUse).
func (m *Manager) IsReviewer(c *Caller) bool {
	if c == nil || c.IsUser() {
		return false
	}
	id := c.Identity()
	m.rv.mu.Lock()
	defer m.rv.mu.Unlock()
	for _, r := range m.rv.reviewers {
		if r.ident == id {
			return true
		}
	}
	return false
}

func errReviewerReadOnly() error {
	return &AccessError{"this connection is a reviewer: reviewers can only read sessions and approve or reject other agents' input; they cannot type into, open, close or change anything. Use another connection to act, or stop_review first"}
}

// reviewerMayUseHTTP: what a reviewer connection may call over HTTP
// (every GET, the review endpoints, MCP, and the read-only wait/save).
func reviewerMayUseHTTP(r *http.Request) bool {
	if r.Method == http.MethodGet {
		return true
	}
	p := r.URL.Path
	switch {
	case r.Method == http.MethodPost && (p == "/mcp" || p == "/api/reviewers" ||
		strings.HasPrefix(p, "/api/reviews/")):
		return true
	case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/reviewers/"):
		return true
	case r.Method == http.MethodPost && strings.HasPrefix(p, "/api/sessions/") &&
		(strings.HasSuffix(p, "/wait") || strings.HasSuffix(p, "/save")):
		return true // read-only
	}
	return false
}

// reviewerTools are the MCP tools a reviewer may use (read-only and the
// review tools); "window" only with action=info.
var reviewerTools = map[string]bool{
	"list_sessions": true, "read_screen": true, "read_output": true, "wait_for": true,
	"save_output": true, "search_archive": true, "read_archived_log": true,
	"get_settings": true, "list_desktops": true, "list_saved_sessions": true,
	"start_review": true, "next_review": true, "submit_review": true, "stop_review": true,
	"list_reviewers": true, "command_history": true, "request_human_review": true,
}

func reviewerMayUseTool(tool string, args map[string]any) bool {
	if tool == "window" {
		act := argStr(args, "action")
		return act == "" || act == "info"
	}
	return reviewerTools[tool]
}

func (m *Manager) StopReviewer(c *Caller, id string) error {
	m.rv.mu.Lock()
	m.rvInit()
	r := m.rv.reviewers[id]
	if r == nil {
		m.rv.mu.Unlock()
		return fmt.Errorf("unknown reviewer id %q", id)
	}
	if !c.IsUser() && r.ident != c.Identity() {
		m.rv.mu.Unlock()
		return errNotYourReviewer(id)
	}
	m.dropReviewerLocked(r, "stopped reviewing")
	m.rv.mu.Unlock()
	m.cmdLog(CommandRecord{Type: "reviewer", Event: "stop", Reviewer: r.Name, ReviewerID: r.ID, Agent: r.Agent})
	m.logf("reviewer %s (%s): stopped", r.Name, r.ID)
	m.listChanged()
	return nil
}

// dropReviewerLocked removes r; reviews still waiting for its decision
// are rejected (a command only runs with every reviewer's approval).
func (m *Manager) dropReviewerLocked(r *Reviewer, why string) {
	delete(m.rv.reviewers, r.ID)
	for _, rv := range m.rv.reviews {
		if _, ok := rv.required[r.ID]; ok && rv.Outcome == "" && !rv.decidedBy(r.ID) {
			rv.Decisions = append(rv.Decisions, ReviewDecision{Reviewer: r.Name, ReviewerID: r.ID,
				Approve: false, Reason: "reviewer " + why + " before deciding", At: time.Now()})
			m.finishReviewLocked(rv, "rejected")
		}
	}
}

func (rv *Review) decidedBy(rid string) bool {
	for _, d := range rv.Decisions {
		if d.ReviewerID == rid {
			return true
		}
	}
	return false
}

func (rv *Review) undecided() []string {
	var out []string
	for id, name := range rv.required {
		if !rv.decidedBy(id) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func (m *Manager) finishReviewLocked(rv *Review, outcome string) {
	if rv.Outcome != "" {
		return
	}
	rv.Outcome = outcome
	close(rv.done)
	delete(m.rv.reviews, rv.ID)
	if rv.Human != nil && rv.Human.Decision == "" && rv.Human.cancel != nil {
		rv.Human.cancel() // closes the dialog
	}
}

// pruneLocked drops reviewers that stopped polling and have nothing
// left to decide.
func (m *Manager) pruneLocked() []*Reviewer {
	_, idle := m.reviewTimes()
	var gone []*Reviewer
	for _, r := range m.rv.reviewers {
		if time.Since(r.LastSeen) < idle {
			continue
		}
		busy := false
		for _, rv := range m.rv.reviews {
			if _, ok := rv.required[r.ID]; ok && !rv.decidedBy(r.ID) {
				busy = true
			}
		}
		if !busy {
			m.dropReviewerLocked(r, "went silent")
			gone = append(gone, r)
		}
	}
	return gone
}

func (m *Manager) logPruned(gone []*Reviewer) {
	for _, r := range gone {
		m.cmdLog(CommandRecord{Type: "reviewer", Event: "expired", Reviewer: r.Name, ReviewerID: r.ID, Agent: r.Agent})
		m.logf("reviewer %s (%s): dropped (no polling)", r.Name, r.ID)
	}
	if len(gone) > 0 {
		m.listChanged()
	}
}

// reviewersOf returns the reviewers of a session (after pruning).
func (m *Manager) reviewersOf(sid string) []*Reviewer {
	m.rv.mu.Lock()
	m.rvInit()
	gone := m.pruneLocked()
	var out []*Reviewer
	for _, r := range m.rv.reviewers {
		if r.covers(sid) {
			out = append(out, r)
		}
	}
	m.rv.mu.Unlock()
	m.logPruned(gone)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// reviewerNames is for SessionView (called with the session's mu held).
func (m *Manager) reviewerNames(sid string) []string {
	m.rv.mu.Lock()
	defer m.rv.mu.Unlock()
	var out []string
	for _, r := range m.rv.reviewers {
		if r.covers(sid) {
			out = append(out, r.Name)
		}
	}
	sort.Strings(out)
	return out
}

type ReviewerInfo struct {
	Reviewer
	Pending []string `json:"pending_reviews"`
}

func (m *Manager) ListReviewers() []ReviewerInfo {
	m.rv.mu.Lock()
	m.rvInit()
	gone := m.pruneLocked()
	out := []ReviewerInfo{}
	for _, r := range m.rv.reviewers {
		ri := ReviewerInfo{Reviewer: *r, Pending: []string{}}
		for _, rv := range m.rv.reviews {
			if _, ok := rv.required[r.ID]; ok && !rv.decidedBy(r.ID) {
				ri.Pending = append(ri.Pending, rv.ID)
			}
		}
		out = append(out, ri)
	}
	m.rv.mu.Unlock()
	m.logPruned(gone)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ---------------------------------------------------------------------
// Reviewing

// ReviewTask is a review as handed to one reviewer.
type ReviewTask struct {
	*Review
	Output         string          `json:"output"`      // session output since this reviewer last saw it (tail)
	OutputFrom     int64           `json:"output_from"` // offsets for read_output
	OutputNext     int64           `json:"output_next"`
	Screen         string          `json:"screen,omitempty"` // what the terminal shows now
	RecentCommands []CommandRecord `json:"recent_commands"`  // latest commands in this session
}

const reviewOutputMax = 8000

// NextReviews returns the reviews waiting for this reviewer's decision,
// waiting up to wait for one to arrive.
func (m *Manager) NextReviews(ctx context.Context, c *Caller, rid string, wait time.Duration) ([]ReviewTask, error) {
	if wait < 0 {
		wait = 0
	}
	if wait > 2*time.Minute {
		wait = 2 * time.Minute
	}
	end := time.Now().Add(wait)
	for {
		m.rv.mu.Lock()
		m.rvInit()
		r := m.rv.reviewers[rid]
		if r == nil {
			m.rv.mu.Unlock()
			return nil, fmt.Errorf("unknown reviewer id %q (dropped after %d s without polling, or stopped); call start_review again", rid, int(m.idleSecs()))
		}
		if r.ident != c.Identity() {
			m.rv.mu.Unlock()
			return nil, errNotYourReviewer(rid)
		}
		r.LastSeen = time.Now()
		var todo []*Review
		for _, rv := range m.rv.reviews {
			if _, ok := rv.required[rid]; ok && rv.Outcome == "" && !rv.decidedBy(rid) {
				todo = append(todo, rv)
			}
		}
		wake := r.wake
		m.rv.mu.Unlock()
		if len(todo) > 0 {
			sort.Slice(todo, func(i, j int) bool { return todo[i].Created.Before(todo[j].Created) })
			return m.reviewTasks(r, todo), nil
		}
		left := time.Until(end)
		if left <= 0 {
			return []ReviewTask{}, nil
		}
		t := time.NewTimer(left)
		select {
		case <-wake:
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		}
		t.Stop()
	}
}

func (m *Manager) idleSecs() float64 {
	_, idle := m.reviewTimes()
	return idle.Seconds()
}

func (m *Manager) reviewTasks(r *Reviewer, todo []*Review) []ReviewTask {
	var out []ReviewTask
	for _, rv := range todo {
		m.rv.mu.Lock()
		cp := rv.snapshotLocked()
		from, seen := r.seen[rv.Session]
		recent := append([]CommandRecord(nil), m.rv.recent[rv.Session]...)
		m.rv.mu.Unlock()
		t := ReviewTask{Review: &cp, RecentCommands: recent}
		if t.RecentCommands == nil {
			t.RecentCommands = []CommandRecord{}
		}
		if s, err := m.Get(rv.Session); err == nil {
			if !seen {
				from = s.OutTotal() - reviewOutputMax
				if from < 0 {
					from = 0
				}
			}
			data, start, end := s.OutputSince(from)
			text := CleanText(data)
			if len(text) > reviewOutputMax {
				text = "..." + text[len(text)-reviewOutputMax:]
			}
			t.Output, t.OutputFrom, t.OutputNext = text, start, end
			if scr, err := s.Snapshot(0, false); err == nil {
				t.Screen = scr.Text()
			}
			m.rv.mu.Lock()
			r.seen[rv.Session] = end
			m.rv.mu.Unlock()
		}
		out = append(out, t)
	}
	return out
}

func (m *Manager) SubmitReview(c *Caller, rid, reviewID string, approve bool, reason string) (*Review, error) {
	reason = strings.TrimSpace(reason)
	if !approve && reason == "" {
		return nil, errors.New("a rejection needs a 'reason' (it is passed to the agent that sent the input)")
	}
	m.rv.mu.Lock()
	m.rvInit()
	r := m.rv.reviewers[rid]
	if r == nil {
		m.rv.mu.Unlock()
		return nil, fmt.Errorf("unknown reviewer id %q; call start_review again", rid)
	}
	if r.ident != c.Identity() {
		m.rv.mu.Unlock()
		return nil, errNotYourReviewer(rid)
	}
	r.LastSeen = time.Now()
	rv := m.rv.reviews[reviewID]
	if rv == nil {
		m.rv.mu.Unlock()
		return nil, fmt.Errorf("review %q is not open (already decided, timed out or withdrawn)", reviewID)
	}
	if _, ok := rv.required[rid]; !ok {
		m.rv.mu.Unlock()
		return nil, fmt.Errorf("review %q is not yours: it was asked of %s", reviewID, strings.Join(rv.Reviewers, ", "))
	}
	if rv.decidedBy(rid) {
		m.rv.mu.Unlock()
		return nil, fmt.Errorf("you already decided review %q", reviewID)
	}
	if h := rv.Human; h != nil && approve {
		if h.Decision == "" {
			m.rv.mu.Unlock()
			return nil, errors.New("the user has not answered the human review yet; call request_human_review again to wait for the answer")
		}
		if h.Decision != "approve" {
			m.rv.mu.Unlock()
			return nil, fmt.Errorf("the user did not approve this in the human review (%s); you can only reject it", h.Decision)
		}
	}
	d := ReviewDecision{Reviewer: r.Name, ReviewerID: rid, Approve: approve, Reason: reason, At: time.Now()}
	rv.Decisions = append(rv.Decisions, d)
	if !approve {
		m.finishReviewLocked(rv, "rejected")
	} else if len(rv.undecided()) == 0 {
		m.finishReviewLocked(rv, "approved")
	}
	cp := rv.snapshotLocked()
	m.rv.mu.Unlock()
	a := approve
	m.cmdLog(CommandRecord{Type: "decision", Session: rv.Session, Host: rv.Host, Agent: rv.Agent,
		ReviewID: rv.ID, Reviewer: r.Name, ReviewerID: rid, Approve: &a, Reason: reason})
	return &cp, nil
}

// ---------------------------------------------------------------------
// The gate every agent input goes through.

// gateFor returns the per-session semaphore that orders reviewed input.
func (s *Session) gateCh() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inputGate == nil {
		s.inputGate = make(chan struct{}, 1)
	}
	return s.inputGate
}

// Gate runs an agent's input (run) after the session's reviewers have
// approved it, and logs it. Input from the user is not reviewed.
func (m *Manager) Gate(ctx context.Context, s *Session, c *Caller, kind string, commands []string, ctrlCOnly bool, run func() (any, error)) (any, error) {
	if c == nil || c.IsUser() {
		return run()
	}
	if m.IsReviewer(c) {
		return nil, errReviewerReadOnly()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	gate := s.gateCh()
	select {
	case gate <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-gate }()

	v := s.View()
	rec := CommandRecord{Type: "command", Session: s.ID, Host: v.Host, Agent: c.Label(), Kind: kind, Commands: commands}
	var review *Review
	if revs := m.reviewersOf(s.ID); len(revs) > 0 && !ctrlCOnly {
		timeout, _ := m.reviewTimes()
		review = &Review{ID: "v" + randHex(6), Session: s.ID, SessionName: v.Name, Host: v.Host,
			Agent: c.Label(), Kind: kind, Commands: commands, Created: time.Now(),
			Deadline: time.Now().Add(timeout), required: map[string]string{},
			Decisions: []ReviewDecision{}, done: make(chan struct{}), bump: make(chan struct{}, 1)}
		m.rv.mu.Lock()
		for _, r := range revs {
			if m.rv.reviewers[r.ID] == nil {
				continue // dropped meanwhile
			}
			review.required[r.ID] = r.Name
			review.Reviewers = append(review.Reviewers, r.Name)
			close(r.wake)
			r.wake = make(chan struct{})
		}
		m.rv.reviews[review.ID] = review
		if len(review.required) == 0 {
			m.finishReviewLocked(review, "approved")
		}
		m.rv.mu.Unlock()
		m.cmdLog(CommandRecord{Type: "review", Session: s.ID, Host: v.Host, Agent: c.Label(), Kind: kind,
			Commands: commands, ReviewID: review.ID, Reviewers: review.Reviewers})
		m.logf("session %s: review %s of %s's %s by %s", s.ID, review.ID, c.Label(), kind, strings.Join(review.Reviewers, ", "))

		// The deadline moves when a reviewer asks the user, and there is
		// none while the user is writing a note in that dialog.
	wait:
		for {
			m.rv.mu.Lock()
			left := time.Until(review.Deadline)
			writing := review.Human != nil && review.Human.Writing && review.Human.Decision == ""
			m.rv.mu.Unlock()
			var tc <-chan time.Time
			var t *time.Timer
			if !writing {
				t = time.NewTimer(left)
				tc = t.C
			}
			select {
			case <-review.done:
			case <-review.bump:
				if t != nil {
					t.Stop()
				}
				continue
			case <-tc:
				m.rv.mu.Lock()
				if review.Outcome == "" && (time.Now().Before(review.Deadline) ||
					(review.Human != nil && review.Human.Writing && review.Human.Decision == "")) {
					m.rv.mu.Unlock()
					continue
				}
				if review.Outcome == "" {
					for _, name := range review.undecided() {
						review.Decisions = append(review.Decisions, ReviewDecision{Reviewer: name, Approve: false,
							Reason: "did not answer in time", At: time.Now()})
					}
				}
				m.finishReviewLocked(review, "timeout")
				m.rv.mu.Unlock()
			case <-ctx.Done():
				m.rv.mu.Lock()
				m.finishReviewLocked(review, "withdrawn")
				m.rv.mu.Unlock()
			}
			if t != nil {
				t.Stop()
			}
			break wait
		}
		m.rv.mu.Lock()
		outcome := review.Outcome
		rcopy := review.snapshotLocked()
		m.rv.mu.Unlock()
		rec.ReviewID, rec.Reviewers, rec.Decisions = review.ID, review.Reviewers, rcopy.Decisions
		if outcome != "approved" {
			rec.Status = outcome
			m.cmdLog(rec)
			m.logf("session %s: review %s %s", s.ID, review.ID, outcome)
			return nil, &ReviewError{Msg: reviewRefusal(&rcopy), Review: &rcopy}
		}
		review = &rcopy
	}

	res, err := run()
	rec.Status = "done"
	if err != nil {
		rec.Status, rec.Error = "error", err.Error()
	}
	rec.Result = summarizeResult(res)
	m.cmdLog(rec)
	if review != nil && err == nil {
		res = withReview(res, review)
	}
	return res, err
}

func reviewRefusal(rv *Review) string {
	var why []string
	for _, d := range rv.Decisions {
		if !d.Approve {
			why = append(why, fmt.Sprintf("%s: %s", d.Reviewer, d.Reason))
		}
	}
	switch rv.Outcome {
	case "rejected":
		return fmt.Sprintf("review %s rejected the input, nothing was sent. %s", rv.ID, strings.Join(why, "; "))
	case "timeout":
		return fmt.Sprintf("review %s: not every reviewer answered in time, nothing was sent. %s", rv.ID, strings.Join(why, "; "))
	default:
		return fmt.Sprintf("review %s was withdrawn (the request ended), nothing was sent", rv.ID)
	}
}

// withReview adds the review to a result object.
func withReview(res any, rv *Review) any {
	out := map[string]any{}
	if res != nil {
		if b, err := json.Marshal(res); err == nil {
			if json.Unmarshal(b, &out) != nil {
				out = map[string]any{"result": res}
			}
		}
	}
	out["review"] = map[string]any{"id": rv.ID, "outcome": rv.Outcome, "reviewers": rv.Reviewers, "decisions": rv.Decisions}
	return out
}

// summarizeResult keeps a result small for the command log: long text
// fields are cut to their tail.
func summarizeResult(res any) any {
	if res == nil {
		return nil
	}
	b, err := json.Marshal(res)
	if err != nil {
		return nil
	}
	var v any
	if json.Unmarshal(b, &v) != nil {
		return nil
	}
	return trimJSON(v, 0)
}

func trimJSON(v any, depth int) any {
	const max = 2000
	switch x := v.(type) {
	case string:
		if len(x) > max {
			return "..." + x[len(x)-max:]
		}
		return x
	case map[string]any:
		for k, e := range x {
			if k == "screen" || k == "lines" {
				delete(x, k)
				continue
			}
			x[k] = trimJSON(e, depth+1)
		}
		return x
	case []any:
		for i, e := range x {
			x[i] = trimJSON(e, depth+1)
		}
		return x
	}
	return v
}

// describeInput renders input items for reviewers and the log.
func describeInput(items []InputItem) []string {
	var out []string
	for _, it := range items {
		switch {
		case it.Text != "":
			out = append(out, "text: "+it.Text)
		case it.Line != "":
			out = append(out, it.Line)
		case len(it.Keys) > 0 || it.Key != "":
			keys := it.Keys
			if it.Key != "" {
				keys = append([]string{it.Key}, keys...)
			}
			out = append(out, "keys: "+strings.Join(keys, " "))
		case it.Paste != "":
			out = append(out, "paste: "+it.Paste)
		case it.Raw != "":
			out = append(out, "raw: "+strconv.Quote(it.Raw))
		}
	}
	return out
}

// onlyCtrlC: the input is nothing but Ctrl-C presses (never reviewed).
func onlyCtrlC(items []InputItem) bool {
	n := 0
	for _, it := range items {
		if it.Text != "" || it.Line != "" || it.Paste != "" || it.Raw != "" {
			return false
		}
		keys := it.Keys
		if it.Key != "" {
			keys = append([]string{it.Key}, keys...)
		}
		for _, k := range keys {
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "ctrl-c", "ctrl+c", "c-c", "^c":
				n++
			default:
				return false
			}
		}
	}
	return n > 0
}

func loginStepsText(steps []LoginStep) []string {
	var out []string
	for _, st := range steps {
		d := describeInput([]InputItem{{Line: st.Line, Text: st.Text, Keys: st.Keys}})
		if st.Expect != "" {
			for i := range d {
				d[i] = fmt.Sprintf("%s   (after output matches %q)", d[i], st.Expect)
			}
		}
		out = append(out, d...)
	}
	return out
}

// ---------------------------------------------------------------------
// Command log

func (m *Manager) commandLogDir() string {
	return filepath.Join(m.conf().LogDir, "commands")
}

func (m *Manager) cmdLog(rec CommandRecord) {
	if rec.Time.IsZero() {
		rec.Time = time.Now()
	}
	if rec.Type == "command" && rec.Session != "" {
		m.rv.mu.Lock()
		m.rvInit()
		l := append(m.rv.recent[rec.Session], rec)
		if len(l) > 10 {
			l = l[len(l)-10:]
		}
		m.rv.recent[rec.Session] = l
		m.rv.mu.Unlock()
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	dir := m.commandLogDir()
	m.rv.logMu.Lock()
	defer m.rv.logMu.Unlock()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		m.logf("command log: %v", err)
		return
	}
	p := filepath.Join(dir, "commands-"+rec.Time.Format("2006-01-02")+".jsonl")
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		m.logf("command log: %v", err)
		return
	}
	f.Write(append(b, '\n'))
	f.Close()
}

type HistoryQuery struct {
	Session  string `json:"session"`
	Agent    string `json:"agent"` // substring of the agent or reviewer
	Host     string `json:"host"`
	Type     string `json:"type"` // command | review | decision | reviewer
	ReviewID string `json:"review_id"`
	Text     string `json:"text"` // substring of the commands
	From     string `json:"from"`
	To       string `json:"to"`
	Limit    int    `json:"limit"`
}

// CommandHistory searches the command log, newest first.
func (m *Manager) CommandHistory(c *Caller, q HistoryQuery) ([]CommandRecord, error) {
	hideNotes := c != nil && !c.IsUser() && !m.IsReviewer(c)
	var from, to time.Time
	var err error
	if q.From != "" {
		if from, err = parseWhen(q.From, false); err != nil {
			return nil, err
		}
	}
	if q.To != "" {
		if to, err = parseWhen(q.To, true); err != nil {
			return nil, err
		}
	}
	if q.Limit <= 0 {
		q.Limit = 50
	}
	if q.Limit > 1000 {
		q.Limit = 1000
	}
	if q.Session != "" {
		if s, err := m.Get(q.Session); err == nil {
			q.Session = s.ID
		}
	}
	dir := m.commandLogDir()
	ents, _ := os.ReadDir(dir)
	var files []string
	for _, e := range ents {
		n := e.Name()
		if strings.HasPrefix(n, "commands-") && strings.HasSuffix(n, ".jsonl") {
			if !from.IsZero() && n < "commands-"+from.Format("2006-01-02") {
				continue
			}
			if !to.IsZero() && n > "commands-"+to.Format("2006-01-02")+".jsonl" {
				continue
			}
			files = append(files, n)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(files)))
	agent := strings.ToLower(q.Agent)
	text := strings.ToLower(q.Text)
	out := []CommandRecord{}
	for _, n := range files {
		f, err := os.Open(filepath.Join(dir, n))
		if err != nil {
			continue
		}
		var recs []CommandRecord
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 16<<20)
		for sc.Scan() {
			var r CommandRecord
			if json.Unmarshal(sc.Bytes(), &r) != nil {
				continue
			}
			if q.Session != "" && r.Session != q.Session {
				continue
			}
			if q.Type != "" && r.Type != q.Type {
				continue
			}
			if q.ReviewID != "" && r.ReviewID != q.ReviewID {
				continue
			}
			if q.Host != "" && !strings.Contains(strings.ToLower(r.Host), strings.ToLower(q.Host)) {
				continue
			}
			if agent != "" && !strings.Contains(strings.ToLower(r.Agent), agent) &&
				!strings.Contains(strings.ToLower(r.Reviewer), agent) {
				continue
			}
			if text != "" && !strings.Contains(strings.ToLower(strings.Join(r.Commands, "\n")), text) {
				continue
			}
			if (!from.IsZero() && r.Time.Before(from)) || (!to.IsZero() && r.Time.After(to)) {
				continue
			}
			if hideNotes && r.Note != "" {
				r.Note, r.NoteHidden = "", true // reviewers decide what agents hear
			}
			recs = append(recs, r)
		}
		f.Close()
		for i := len(recs) - 1; i >= 0 && len(out) < q.Limit; i-- {
			out = append(out, recs[i])
		}
		if len(out) >= q.Limit {
			break
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------
// HTTP API

func (a *API) startReviewer(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ReviewerID string   `json:"reviewer_id"`
		Name       string   `json:"name"`
		Sessions   []string `json:"sessions"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, 400, err)
		return
	}
	rv, err := a.m.StartReviewer(callerOf(r), body.ReviewerID, body.Name, body.Sessions)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]any{"reviewer": rv})
}

func (a *API) listReviewers(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"reviewers": a.m.ListReviewers()})
}

func (a *API) stopReviewer(w http.ResponseWriter, r *http.Request) {
	if err := a.m.StopReviewer(callerOf(r), r.PathValue("rid")); err != nil {
		writeErr(w, statusFor(err), err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (a *API) nextReview(w http.ResponseWriter, r *http.Request) {
	wait := 30000
	if v := r.URL.Query().Get("wait_ms"); v != "" {
		wait, _ = strconv.Atoi(v)
	}
	tasks, err := a.m.NextReviews(r.Context(), callerOf(r), r.PathValue("rid"), time.Duration(wait)*time.Millisecond)
	if err != nil {
		writeErr(w, statusFor(err), err)
		return
	}
	writeJSON(w, 200, map[string]any{"reviews": tasks})
}

func (a *API) submitReview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ReviewerID string `json:"reviewer_id"`
		Approve    bool   `json:"approve"`
		Reason     string `json:"reason"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, 400, err)
		return
	}
	rv, err := a.m.SubmitReview(callerOf(r), body.ReviewerID, r.PathValue("vid"), body.Approve, body.Reason)
	if err != nil {
		writeErr(w, statusFor(err), err)
		return
	}
	writeJSON(w, 200, map[string]any{"review": rv})
}

func (a *API) commandHistory(w http.ResponseWriter, r *http.Request) {
	qv := r.URL.Query()
	q := HistoryQuery{Session: qv.Get("session"), Agent: qv.Get("agent"), Host: qv.Get("host"),
		Type: qv.Get("type"), ReviewID: qv.Get("review_id"), Text: qv.Get("text"),
		From: qv.Get("from"), To: qv.Get("to")}
	q.Limit, _ = strconv.Atoi(qv.Get("limit"))
	recs, err := a.m.CommandHistory(callerOf(r), q)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, map[string]any{"records": recs})
}

// ---------------------------------------------------------------------
// Gated entry points used by the HTTP and MCP handlers.

func (m *Manager) InputGated(ctx context.Context, s *Session, c *Caller, items []InputItem) (any, error) {
	return m.Gate(ctx, s, c, "input", describeInput(items), onlyCtrlC(items), func() (any, error) {
		since, err := s.SendInput(items)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "since": since}, nil
	})
}

// ExecGated runs one command (command) or a batch (commands): a batch is
// reviewed as a whole, then run in order.
func (m *Manager) ExecGated(ctx context.Context, s *Session, c *Caller, o ExecOptions) (any, error) {
	if o.Command != "" && len(o.Commands) > 0 {
		return nil, errors.New("give either 'command' or 'commands', not both")
	}
	cmds := o.Commands
	if len(cmds) == 0 {
		if strings.TrimSpace(o.Command) == "" {
			return nil, errors.New("'command' (or 'commands') is required")
		}
		cmds = []string{o.Command}
	}
	return m.Gate(ctx, s, c, "exec", cmds, false, func() (any, error) {
		if len(o.Commands) > 0 {
			return s.ExecBatch(o)
		}
		return s.Exec(o)
	})
}

func uploadText(local []string, remoteDir string) []string {
	dir := remoteDir
	if dir == "" {
		dir = "the shell's current directory"
	}
	out := []string{fmt.Sprintf("upload_file: send %d local file(s) to %s (types `rz` in the shell)", len(local), dir)}
	for _, p := range local {
		out = append(out, "  "+filepath.Base(p))
	}
	return out
}

func downloadText(remote []string) []string {
	return []string{"download_file: sz " + strings.Join(remote, " ") + "   (types `sz` in the shell)"}
}

// ---------------------------------------------------------------------
// Human review: a reviewer asks the user.

// RequestHumanReview shows the review to the user in a dialog of the
// session's PuTTY and waits for the answer: approve or reject plus an
// optional note, which goes to the reviewers only. No answer within the
// limit means reject; the limit stops once the user starts writing a
// note. The review's own deadline is moved past it. Calling again (by
// any of its reviewers) waits for, or returns, the same answer.
func (m *Manager) RequestHumanReview(ctx context.Context, c *Caller, rid, reviewID, question string, timeout time.Duration) (*HumanReview, error) {
	question = strings.TrimSpace(question)
	m.rv.mu.Lock()
	m.rvInit()
	r := m.rv.reviewers[rid]
	if r == nil {
		m.rv.mu.Unlock()
		return nil, fmt.Errorf("unknown reviewer id %q; call start_review again", rid)
	}
	if r.ident != c.Identity() {
		m.rv.mu.Unlock()
		return nil, errNotYourReviewer(rid)
	}
	r.LastSeen = time.Now()
	rv := m.rv.reviews[reviewID]
	if rv == nil {
		m.rv.mu.Unlock()
		return nil, fmt.Errorf("review %q is not open (already decided, timed out or withdrawn)", reviewID)
	}
	if _, ok := rv.required[rid]; !ok {
		m.rv.mu.Unlock()
		return nil, fmt.Errorf("review %q is not yours", reviewID)
	}
	h := rv.Human
	if h == nil {
		if question == "" {
			m.rv.mu.Unlock()
			return nil, errors.New("'question' is required: tell the user what you cannot judge or what the risk is")
		}
		if timeout <= 0 {
			timeout = time.Duration(m.conf().HumanReviewTimeoutSeconds) * time.Second
		}
		if timeout <= 0 {
			timeout = 5 * time.Minute
		}
		if timeout > time.Hour {
			timeout = time.Hour
		}
		hctx, cancel := context.WithCancel(context.Background())
		h = &HumanReview{RequestedBy: r.Name, Question: question, Requested: time.Now(),
			Deadline: time.Now().Add(timeout), done: make(chan struct{}),
			wake: make(chan struct{}, 1), cancel: cancel}
		rv.Human = h
		// Leave the reviewers time to decide after the user answers.
		if d := h.Deadline.Add(2 * time.Minute); d.After(rv.Deadline) {
			rv.Deadline = d
			rv.bumpLocked()
		}
		text := humanReviewText(rv, r.Name, question, timeout)
		sid, host, agent := rv.Session, rv.Host, rv.Agent
		m.rv.mu.Unlock()
		m.cmdLog(CommandRecord{Type: "human", Event: "request", Session: sid, Host: host, Agent: agent,
			ReviewID: reviewID, Reviewer: r.Name, ReviewerID: rid, Question: question})
		m.logf("session %s: reviewer %s asks the user about review %s", sid, r.Name, reviewID)
		go m.runHumanReview(rv, h, hctx, text, timeout)
	} else {
		m.rv.mu.Unlock()
	}
	select {
	case <-h.done:
	case <-ctx.Done():
		return nil, fmt.Errorf("stopped waiting (%v); the dialog stays open, call request_human_review again for the answer", ctx.Err())
	}
	m.rv.mu.Lock()
	cp := *h
	m.rv.mu.Unlock()
	return &cp, nil
}

func humanReviewText(rv *Review, reviewer, question string, timeout time.Duration) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Reviewer \"%s\" asks you to review input from an agent.\n\n", reviewer)
	target := rv.Session
	if rv.SessionName != "" {
		target += "  " + rv.SessionName
	}
	if rv.Host != "" {
		target += "  " + rv.Host
	}
	fmt.Fprintf(&b, "Session:\t%s\nAgent:\t%s\nKind:\t%s\n\n", target, rv.Agent, rv.Kind)
	b.WriteString("It wants to type:\n")
	for _, c := range rv.Commands {
		b.WriteString("    " + c + "\n")
	}
	fmt.Fprintf(&b, "\nThe reviewer says:\n%s\n\n", question)
	fmt.Fprintf(&b, "Approve lets the reviewer pass it; Reject stops it. Your note goes to the reviewer, "+
		"which decides whether the agent sees it. No answer within %s rejects it.", humanDuration(timeout))
	return b.String()
}

func (m *Manager) runHumanReview(rv *Review, h *HumanReview, hctx context.Context, text string, timeout time.Duration) {
	decision, note := "error", ""
	s, err := m.Get(rv.Session)
	if err == nil {
		type answer struct {
			raw json.RawMessage
			err error
		}
		ch := make(chan answer, 1)
		go func() {
			raw, err := s.RequestCtx(hctx, "humanreview", text, fmt.Sprint(timeout.Milliseconds()))
			ch <- answer{raw, err}
		}()
		parse := func(raw json.RawMessage) (string, string) {
			var a struct {
				Decision string `json:"decision"`
				Note     string `json:"note"`
			}
			json.Unmarshal(raw, &a)
			return a.Decision, a.Note
		}
		closeDialog := func() {
			// The reply comes once the dialog is gone and carries an
			// answer given at the last moment.
			if raw, cerr := s.Request(10*time.Second, "cancelhuman"); cerr == nil {
				if d, n := parse(raw); d == "approve" || d == "reject" {
					decision, note = d, n
				} else if n != "" {
					note = n
				}
			}
		}
	loop:
		for {
			m.rv.mu.Lock()
			left, writing := time.Until(h.Deadline), h.Writing
			m.rv.mu.Unlock()
			var tc <-chan time.Time
			var t *time.Timer
			if !writing {
				t = time.NewTimer(left)
				tc = t.C
			}
			select {
			case a := <-ch:
				if a.err != nil {
					if hctx.Err() != nil {
						decision = "cancelled"
					} else {
						err = a.err
					}
				} else {
					decision, note = parse(a.raw)
				}
			case <-h.wake:
				if t != nil {
					t.Stop()
				}
				continue
			case <-tc:
				decision = "timeout"
				closeDialog()
				h.cancel()
			case <-hctx.Done():
				decision = "cancelled"
				closeDialog()
			}
			if t != nil {
				t.Stop()
			}
			break loop
		}
	}
	if decision == "" {
		decision = "error"
	}
	if decision == "error" && err != nil {
		note = "could not show the dialog: " + err.Error()
	}
	now := time.Now()
	m.rv.mu.Lock()
	h.Decision, h.Note, h.Answered = decision, note, &now
	close(h.done)
	h.cancel()
	if rv.Outcome == "" {
		if d := now.Add(2 * time.Minute); d.After(rv.Deadline) {
			rv.Deadline = d
		}
		rv.bumpLocked()
	}
	m.rv.mu.Unlock()
	m.cmdLog(CommandRecord{Type: "human", Event: "answer", Session: rv.Session, Host: rv.Host, Agent: rv.Agent,
		ReviewID: rv.ID, Reviewer: h.RequestedBy, Decision: decision, Note: note})
	m.logf("session %s: the user answered %s to review %s", rv.Session, decision, rv.ID)
}

// humanWriting: the user started writing a note in the dialog of this
// session, so neither the dialog nor the review times out any more.
func (m *Manager) humanWriting(sid string) {
	m.rv.mu.Lock()
	defer m.rv.mu.Unlock()
	for _, rv := range m.rv.reviews {
		if rv.Session == sid && rv.Human != nil && rv.Human.Decision == "" && !rv.Human.Writing {
			rv.Human.Writing = true
			select {
			case rv.Human.wake <- struct{}{}:
			default:
			}
			rv.bumpLocked()
		}
	}
}

func (a *API) humanReview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ReviewerID string `json:"reviewer_id"`
		Question   string `json:"question"`
		TimeoutMS  int    `json:"timeout_ms"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, 400, err)
		return
	}
	h, err := a.m.RequestHumanReview(r.Context(), callerOf(r), body.ReviewerID, r.PathValue("vid"), body.Question,
		time.Duration(body.TimeoutMS)*time.Millisecond)
	if err != nil {
		writeErr(w, statusFor(err), err)
		return
	}
	writeJSON(w, 200, map[string]any{"human_review": h})
}
