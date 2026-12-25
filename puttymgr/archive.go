package main

// Session archive: every session whose PuTTY window has exited is kept
// here (one JSON file per session under <config>\archive), searchable by
// text, host/IP, date and log content, and can be reconnected under its
// old id. Entries are written when a session registers (so a window that
// closes while the manager is down is still archived) and when it exits.

import (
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

type logSetRef struct {
	Dir  string `json:"dir"`
	Base string `json:"base"`
}

type ArchiveEntry struct {
	ID           string         `json:"id"`
	Name         string         `json:"name,omitempty"`
	Proto        string         `json:"proto"`
	Host         string         `json:"host"`
	Port         int            `json:"port"`
	User         string         `json:"user,omitempty"`
	Title        string         `json:"title"`
	Desktop      int            `json:"desktop"`
	Launched     bool           `json:"launched_by_manager"`
	AgentControl bool           `json:"agent_control"`
	CreatedAt    time.Time      `json:"created_at"`
	ConnectedAt  *time.Time     `json:"connected_at,omitempty"`
	ExitedAt     *time.Time     `json:"exited_at,omitempty"`
	LastSeen     time.Time      `json:"last_seen"`
	Alive        bool           `json:"alive"` // window was open when last written
	OutputBytes  int64          `json:"output_bytes"`
	LogSets      []logSetRef    `json:"log_sets,omitempty"`
	LaunchReq    *LaunchRequest `json:"launch,omitempty"` // password never stored
}

type archiveStore struct {
	mu      sync.Mutex
	entries map[string]*ArchiveEntry
}

func archiveDir() string { return filepath.Join(configDir(), "archive") }

func (m *Manager) loadArchive() {
	m.arch.entries = map[string]*ArchiveEntry{}
	ents, _ := os.ReadDir(archiveDir())
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(archiveDir(), e.Name()))
		if err != nil {
			continue
		}
		var a ArchiveEntry
		if json.Unmarshal(b, &a) == nil && a.ID != "" {
			m.arch.entries[a.ID] = &a
		}
	}
}

func writeArchiveEntry(a *ArchiveEntry) error {
	os.MkdirAll(archiveDir(), 0o700)
	b, _ := json.MarshalIndent(a, "", "  ")
	p := filepath.Join(archiveDir(), safeName(a.ID)+".json")
	if err := os.WriteFile(p+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(p+".tmp", p)
}

// archiveSession writes the session's current state to the archive.
func (m *Manager) archiveSession(s *Session) {
	s.mu.Lock()
	a := &ArchiveEntry{
		ID: s.ID, Name: s.Name, Proto: s.Proto, Host: s.Host, Port: s.Port, User: s.User,
		Title: s.Title, Desktop: s.Desktop, Launched: s.Launched, AgentControl: s.AgentControl,
		CreatedAt: s.CreatedAt, ConnectedAt: tptr(s.ConnectedAt), ExitedAt: tptr(s.ExitedAt),
		LastSeen: time.Now(), Alive: s.Online, OutputBytes: s.prevBytes + s.base + int64(len(s.buf)),
	}
	for _, set := range s.log.sets {
		a.LogSets = append(a.LogSets, logSetRef{Dir: set.dir, Base: set.base})
	}
	if s.launchReq != nil {
		c := *s.launchReq
		c.Password, c.reuse = "", nil
		a.LaunchReq = &c
	}
	s.mu.Unlock()
	m.arch.mu.Lock()
	if old := m.arch.entries[a.ID]; old != nil {
		// Keep log sets written before a manager restart.
		seen := map[string]bool{}
		for _, r := range a.LogSets {
			seen[r.Dir+"|"+r.Base] = true
		}
		var merged []logSetRef
		for _, r := range old.LogSets {
			if !seen[r.Dir+"|"+r.Base] {
				merged = append(merged, r)
			}
		}
		a.LogSets = append(merged, a.LogSets...)
		if a.CreatedAt.IsZero() || (!old.CreatedAt.IsZero() && old.CreatedAt.Before(a.CreatedAt)) {
			a.CreatedAt = old.CreatedAt
		}
	}
	m.arch.entries[a.ID] = a
	m.arch.mu.Unlock()
	if err := writeArchiveEntry(a); err != nil {
		m.logf("archive %s: %v", a.ID, err)
	}
}

// archiveMaintenance: entries left "alive" by a previous manager run
// whose window did not come back are marked exited; old entries expire.
func (m *Manager) archiveMaintenance(startup bool) {
	keep := m.conf().ArchiveKeepDays
	m.mu.Lock()
	online := map[string]bool{}
	for id, s := range m.sessions {
		if s.View().Online {
			online[id] = true
		}
	}
	m.mu.Unlock()
	m.arch.mu.Lock()
	var write []*ArchiveEntry
	for id, a := range m.arch.entries {
		if online[id] {
			a.LastSeen = time.Now()
			write = append(write, a)
			continue
		}
		if a.Alive && startup {
			a.Alive = false
			t := a.LastSeen
			a.ExitedAt = &t
			write = append(write, a)
		}
		if keep > 0 && a.ExitedAt != nil && time.Since(*a.ExitedAt) > time.Duration(keep)*24*time.Hour {
			delete(m.arch.entries, id)
			os.Remove(filepath.Join(archiveDir(), safeName(id)+".json"))
		}
	}
	m.arch.mu.Unlock()
	for _, a := range write {
		writeArchiveEntry(a)
	}
}

func (m *Manager) archiveJanitor() {
	time.Sleep(20 * time.Second) // let open windows re-register first
	m.archiveMaintenance(true)
	for range time.Tick(5 * time.Minute) {
		m.archiveMaintenance(false)
	}
}

func (m *Manager) archived(ref string) *ArchiveEntry {
	m.arch.mu.Lock()
	defer m.arch.mu.Unlock()
	if a := m.arch.entries[ref]; a != nil {
		return a
	}
	var best *ArchiveEntry
	for _, a := range m.arch.entries {
		if a.Name != "" && strings.EqualFold(a.Name, ref) && (best == nil || a.LastSeen.After(best.LastSeen)) {
			best = a
		}
	}
	return best
}

// GetOrRestore returns a live session, or rebuilds an archived one (state
// "exited", old log files attached) so it can be reconnected.
func (m *Manager) GetOrRestore(ref string) (*Session, error) {
	if s, err := m.Get(ref); err == nil {
		return s, nil
	}
	a := m.archived(ref)
	if a == nil {
		return nil, fmt.Errorf("no session %q (live or archived)", ref)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.sessions[a.ID]; ok {
		return s, nil
	}
	s := &Session{mgr: m, ID: a.ID, Name: a.Name, Proto: a.Proto, Host: a.Host, Port: a.Port,
		User: a.User, Title: a.Title, Desktop: a.Desktop, Launched: a.Launched, CreatedAt: a.CreatedAt,
		State: "exited", AgentControl: a.AgentControl, notify: make(chan struct{}), prevBytes: a.OutputBytes}
	if a.ExitedAt != nil {
		s.ExitedAt = *a.ExitedAt
	} else {
		s.ExitedAt = a.LastSeen
	}
	if a.LaunchReq != nil {
		c := *a.LaunchReq
		s.launchReq = &c
	}
	for _, r := range a.LogSets {
		next := 1
		if parts := setParts(r.Dir, r.Base); len(parts) > 0 {
			if pm := logNameRe.FindStringSubmatch(filepath.Base(parts[len(parts)-1])); pm != nil {
				n, _ := strconv.Atoi(pm[2])
				next = n + 1
			}
		}
		s.log.sets = append(s.log.sets, &logSet{dir: r.Dir, base: r.Base, nextSeq: next})
	}
	m.sessions[a.ID] = s
	return s, nil
}

// ---------------------------------------------------------------------
// Search

type ArchiveMatch struct {
	Line string     `json:"line"`
	Time *time.Time `json:"time,omitempty"` // when it was written (index precision ~10 s)
}

type ArchiveView struct {
	*ArchiveEntry
	LogBytes     int64          `json:"log_bytes"`
	LogFiles     int            `json:"log_files"`
	Reconnect    bool           `json:"reconnectable"`
	Matches      []ArchiveMatch `json:"matches,omitempty"`
	MatchCount   int            `json:"match_count,omitempty"`
	AgentBlocked bool           `json:"agent_blocked,omitempty"` // log not searchable by the calling agent
}

type ArchiveQuery struct {
	Q      string `json:"q"`      // id, name, host, user, title, protocol
	Host   string `json:"host"`   // host / IP substring
	From   string `json:"from"`   // date (YYYY-MM-DD) or RFC3339: active on/after
	To     string `json:"to"`     // date or RFC3339: active on/before
	Text   string `json:"text"`   // search the session logs
	Limit  int    `json:"limit"`  // page size, default 200
	Offset int    `json:"offset"` // matches to skip (paging)
}

type ArchiveResult struct {
	Sessions []ArchiveView `json:"sessions"`
	Total    int           `json:"total"`   // archived sessions overall
	Matched  int           `json:"matched"` // matching the filters
	Offset   int           `json:"offset"`  // first match in Sessions
	Partial  bool          `json:"partial,omitempty"`
	Skipped  int           `json:"skipped_no_access,omitempty"`
	Scanned  int64         `json:"scanned_bytes,omitempty"` // log bytes searched
	Indexed  int           `json:"indexed_files,omitempty"` // log files answered by the index
	Elapsed  int64         `json:"elapsed_ms"`
}

// parseWhen accepts RFC3339, "YYYY-MM-DD HH:MM[:SS]", "YYYY-MM-DDTHH:MM[:SS]"
// (local time) or a date; a date used as an end means the end of that day.
func parseWhen(s string, end bool) (time.Time, error) {
	s = strings.TrimSpace(s)
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	for _, l := range []string{"2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006-01-02 15:04", "2006-01-02T15:04"} {
		if t, err := time.ParseInLocation(l, s, time.Local); err == nil {
			if end && len(s) <= 16 {
				t = t.Add(time.Minute - time.Nanosecond)
			}
			return t, nil
		}
	}
	t, err := time.ParseInLocation("2006-01-02", s, time.Local)
	if err != nil {
		return t, fmt.Errorf("bad time %q (use YYYY-MM-DD or YYYY-MM-DD HH:MM)", s)
	}
	if end {
		t = t.Add(24*time.Hour - time.Nanosecond)
	}
	return t, nil
}

// timeRange reads ?from= and ?to= of a request.
func timeRange(r *http.Request) (from, to time.Time, err error) {
	if v := r.URL.Query().Get("from"); v != "" {
		if from, err = parseWhen(v, false); err != nil {
			return
		}
	}
	if v := r.URL.Query().Get("to"); v != "" {
		to, err = parseWhen(v, true)
	}
	return
}

func (a *ArchiveEntry) logParts() []string { return partsOf(a.LogSets) }

func (m *Manager) SearchArchive(q ArchiveQuery, c *Caller) (*ArchiveResult, error) {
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
	limit, offset := q.Limit, q.Offset
	if limit <= 0 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	online := map[string]bool{}
	for _, v := range m.List() {
		if v.Online {
			online[v.ID] = true
		}
	}
	m.arch.mu.Lock()
	all := make([]*ArchiveEntry, 0, len(m.arch.entries))
	for id, a := range m.arch.entries {
		if !online[id] {
			c := *a
			all = append(all, &c)
		}
	}
	m.arch.mu.Unlock()
	sort.Slice(all, func(i, j int) bool { return lastTime(all[i]).After(lastTime(all[j])) })

	start := time.Now()
	res := &ArchiveResult{Total: len(all), Offset: offset}
	ql, hl := strings.ToLower(q.Q), strings.ToLower(q.Host)
	text := strings.TrimSpace(q.Text)
	var cands []ArchiveView
	var candParts [][]string
	dirs := dirCache{} // each log folder is read once per search
	for _, a := range all {
		if ql != "" && !strings.Contains(strings.ToLower(strings.Join([]string{a.ID, a.Name, a.Host, a.User, a.Title, a.Proto}, " ")), ql) {
			continue
		}
		if hl != "" && !strings.Contains(strings.ToLower(a.Host), hl) {
			continue
		}
		if !from.IsZero() && lastTime(a).Before(from) {
			continue
		}
		if !to.IsZero() && a.CreatedAt.After(to) {
			continue
		}
		if text != "" && c != nil && !c.IsUser() && !a.AgentControl {
			res.Skipped++
			continue
		}
		v := ArchiveView{ArchiveEntry: a, Reconnect: a.LaunchReq != nil || a.Host != ""}
		cands = append(cands, v)
		if text != "" {
			candParts = append(candParts, partsOfCached(a.LogSets, dirs))
		}
	}
	if text == "" {
		res.Matched = len(cands)
		end := offset + limit
		if end > len(cands) {
			end = len(cands)
		}
		res.Sessions = []ArchiveView{}
		for i := offset; i < end; i++ {
			v := cands[i]
			v.addLogSize(partsOfCached(v.LogSets, dirs))
			res.Sessions = append(res.Sessions, v)
		}
		res.Elapsed = time.Since(start).Milliseconds()
		return res, nil
	}
	// Log search. Parts in the full-text index (logfts.go) are answered
	// from it; the others (not indexed yet, or no index) are scanned, all
	// in parallel, hits outside [from, to] dropped using the time index.
	ctx, cancel := context.WithDeadline(context.Background(), start.Add(20*time.Second))
	defer cancel()
	scanParts := candParts
	var dbCounts map[string]int
	if m.lx.usable() && ftsUsable(text) {
		if counts, err := m.lx.counts(ctx, text, from, to); err == nil {
			dbCounts = counts
			scanParts = make([][]string, len(candParts))
			for i, ps := range candParts {
				for _, p := range ps {
					if m.lx.isDone(partKey(p)) {
						res.Indexed++
					} else {
						scanParts[i] = append(scanParts[i], p)
					}
				}
			}
		} else {
			m.logf("log index search failed, scanning instead: %v", err)
		}
	}
	hits, scanned, partial := searchLogs(scanParts, text, from, to, start.Add(20*time.Second))
	res.Scanned, res.Partial = scanned, partial
	for i, v := range cands {
		fromIndex := dbCounts[v.ID]
		v.MatchCount = fromIndex
		var scanMatches []ArchiveMatch
		for _, h := range hits[i] {
			v.MatchCount += h.count
			scanMatches = append(scanMatches, h.matches...)
		}
		if v.MatchCount == 0 {
			continue
		}
		res.Matched++
		if res.Matched > offset && len(res.Sessions) < limit {
			if fromIndex > 0 {
				if dbm, err := m.lx.lines(ctx, v.ID, text, from, to, 5); err == nil {
					scanMatches = append(dbm, scanMatches...)
				}
			}
			sort.SliceStable(scanMatches, func(a, b int) bool {
				ta, tb := scanMatches[a].Time, scanMatches[b].Time
				return ta != nil && tb != nil && ta.Before(*tb)
			})
			if len(scanMatches) > 5 {
				scanMatches = scanMatches[:5]
			}
			v.Matches = scanMatches
			v.addLogSize(candParts[i])
			res.Sessions = append(res.Sessions, v)
		}
	}
	if res.Sessions == nil {
		res.Sessions = []ArchiveView{}
	}
	res.Elapsed = time.Since(start).Milliseconds()
	return res, nil
}

func (v *ArchiveView) addLogSize(parts []string) {
	v.LogFiles = len(parts)
	for _, p := range parts {
		if size, _, err := partStat(p); err == nil {
			v.LogBytes += size
		}
	}
}

func lastTime(a *ArchiveEntry) time.Time {
	if a.ExitedAt != nil {
		return *a.ExitedAt
	}
	return a.LastSeen
}

// ---------------------------------------------------------------------
// HTTP

func (a *API) searchArchive(w http.ResponseWriter, r *http.Request) {
	qv := r.URL.Query()
	q := ArchiveQuery{Q: qv.Get("q"), Host: qv.Get("host"), From: qv.Get("from"), To: qv.Get("to"), Text: qv.Get("text")}
	q.Limit, _ = strconv.Atoi(qv.Get("limit"))
	q.Offset, _ = strconv.Atoi(qv.Get("offset"))
	res, err := a.m.SearchArchive(q, callerOf(r))
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, res)
}

func (a *API) archiveEntry(w http.ResponseWriter, r *http.Request) *ArchiveEntry {
	e := a.m.archived(r.PathValue("id"))
	if e == nil {
		writeErr(w, 404, fmt.Errorf("no archived session %q", r.PathValue("id")))
		return nil
	}
	return e
}

func (a *API) archiveLog(w http.ResponseWriter, r *http.Request) {
	e := a.archiveEntry(w, r)
	if e == nil {
		return
	}
	if c := callerOf(r); !c.IsUser() && !e.AgentControl {
		writeErr(w, 403, &AccessError{"this archived session was the user's and agents were not allowed to use it"})
		return
	}
	parts := e.logParts()
	if len(parts) == 0 {
		writeErr(w, 404, errors.New("no log files left for this session"))
		return
	}
	from, to, err := timeRange(r)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	var b strings.Builder
	writeParts(&b, parts, from, to)
	name := fmt.Sprintf("%s_%s", e.ID, logHostName(e.Host))
	if r.URL.Query().Get("format") == "raw" {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.raw.log"`)
		w.Write([]byte(b.String()))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if r.URL.Query().Get("inline") != "1" {
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.txt"`)
	}
	w.Write([]byte(CleanText([]byte(b.String()))))
}

func (a *API) patchArchive(w http.ResponseWriter, r *http.Request) {
	e := a.archiveEntry(w, r)
	if e == nil {
		return
	}
	var body struct {
		AgentControl *bool   `json:"agent_control"`
		Name         *string `json:"name"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, 400, err)
		return
	}
	if !callerOf(r).IsUser() {
		writeErr(w, 403, errors.New("only the user can change archived sessions"))
		return
	}
	a.m.arch.mu.Lock()
	if body.AgentControl != nil {
		e.AgentControl = *body.AgentControl
	}
	if body.Name != nil {
		e.Name = *body.Name
	}
	c := *e
	a.m.arch.mu.Unlock()
	writeArchiveEntry(&c)
	if s, err := a.m.Get(c.ID); err == nil && !s.View().Online {
		s.mu.Lock()
		s.AgentControl, s.Name = c.AgentControl, c.Name
		s.mu.Unlock()
	}
	writeJSON(w, 200, map[string]any{"ok": true, "session": c})
}

func (a *API) deleteArchive(w http.ResponseWriter, r *http.Request) {
	e := a.archiveEntry(w, r)
	if e == nil {
		return
	}
	if !callerOf(r).IsUser() {
		writeErr(w, 403, errors.New("only the user can delete archived sessions"))
		return
	}
	if s, err := a.m.Get(e.ID); err == nil {
		if s.View().Online {
			writeErr(w, 409, errors.New("the session is live; close it first"))
			return
		}
		a.m.Remove(s)
	}
	removed := 0
	if r.URL.Query().Get("logs") == "1" {
		var zipped []string
		for _, p := range e.logParts() {
			if _, _, ok := splitZipPart(p); ok {
				zipped = append(zipped, p)
			} else if removePart(p) == nil {
				removed++
			}
		}
		removed += removeZipped(zipped)
		a.m.lx.deleteSession(e.ID)
	}
	a.m.arch.mu.Lock()
	delete(a.m.arch.entries, e.ID)
	a.m.arch.mu.Unlock()
	os.Remove(filepath.Join(archiveDir(), safeName(e.ID)+".json"))
	a.m.logf("archive: deleted %s (%d log files)", e.ID, removed)
	writeJSON(w, 200, map[string]any{"ok": true, "log_files_removed": removed})
}
