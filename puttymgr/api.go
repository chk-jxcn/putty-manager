package main

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

//go:embed web
var webFS embed.FS

//go:embed AGENTS.md
var agentDoc string

type API struct {
	m      *Manager
	caller *Caller // MCP: the calling agent
	tool   string  // MCP: the tool being called
	ctx    context.Context // MCP: the request (ends if the agent disconnects)
}

func (a *API) Routes() http.Handler {
	mux := http.NewServeMux()
	sub, _ := fs.Sub(webFS, "web")
	mux.Handle("GET /", http.FileServer(http.FS(sub)))
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "service": "puttymgr", "version": version})
	})
	mux.HandleFunc("GET /api/docs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		io.WriteString(w, agentDoc)
	})

	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			role := a.role(r)
			if role == "" {
				writeErr(w, 401, errors.New("missing or invalid token (use 'Authorization: Bearer <token>')"))
				return
			}
			c := a.callerFor(r, role)
			if !reviewerMayUseHTTP(r) && a.m.IsReviewer(c) {
				writeErr(w, 403, errReviewerReadOnly())
				return
			}
			h(w, withCaller(r, c))
		}
	}
	mux.HandleFunc("GET /api/sessions", auth(a.listSessions))
	mux.HandleFunc("POST /api/sessions", auth(a.launch))
	mux.HandleFunc("GET /api/sessions/{id}", auth(a.getSession))
	mux.HandleFunc("PATCH /api/sessions/{id}", auth(a.patchSession))
	mux.HandleFunc("DELETE /api/sessions/{id}", auth(a.closeSession))
	mux.HandleFunc("POST /api/sessions/{id}/input", auth(a.input))
	mux.HandleFunc("GET /api/sessions/{id}/screen", auth(a.screen))
	mux.HandleFunc("GET /api/sessions/{id}/output", auth(a.output))
	mux.HandleFunc("GET /api/sessions/{id}/log", auth(a.downloadLog))
	mux.HandleFunc("POST /api/sessions/{id}/save", auth(a.saveOutput))
	mux.HandleFunc("POST /api/sessions/{id}/wait", auth(a.wait))
	mux.HandleFunc("POST /api/sessions/{id}/exec", auth(a.exec))
	mux.HandleFunc("POST /api/sessions/{id}/window", auth(a.window))
	mux.HandleFunc("POST /api/sessions/{id}/request_access", auth(a.requestAccess))
	mux.HandleFunc("POST /api/reviewers", auth(a.startReviewer))
	mux.HandleFunc("GET /api/reviewers", auth(a.listReviewers))
	mux.HandleFunc("DELETE /api/reviewers/{rid}", auth(a.stopReviewer))
	mux.HandleFunc("GET /api/reviewers/{rid}/next", auth(a.nextReview))
	mux.HandleFunc("POST /api/reviews/{vid}", auth(a.submitReview))
	mux.HandleFunc("POST /api/reviews/{vid}/human", auth(a.humanReview))
	mux.HandleFunc("GET /api/commands", auth(a.commandHistory))
	mux.HandleFunc("POST /api/sessions/{id}/resize", auth(a.resize))
	mux.HandleFunc("GET /api/sessions/{id}/stream", auth(a.stream))
	mux.HandleFunc("GET /api/desktops", auth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"desktops": ListDesktops()})
	}))
	mux.HandleFunc("GET /api/saved-sessions", auth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"saved_sessions": ListSavedSessions()})
	}))
	mux.HandleFunc("GET /api/events", auth(a.events))
	mux.HandleFunc("GET /api/ws", auth(a.ws))
	mux.HandleFunc("POST /mcp", auth(a.mcp))
	mux.HandleFunc("POST /api/sessions/{id}/reconnect", auth(a.reconnect))
	mux.HandleFunc("POST /api/sessions/{id}/disconnect", auth(a.disconnect))
	mux.HandleFunc("GET /api/settings", auth(a.getSettings))
	mux.HandleFunc("PATCH /api/settings", auth(a.patchSettings))
	mux.HandleFunc("POST /api/settings", auth(a.patchSettings))
	mux.HandleFunc("POST /api/settings/regenerate-token", auth(a.regenerateToken))
	mux.HandleFunc("POST /api/settings/regenerate-web-token", auth(a.regenerateWebToken))
	mux.HandleFunc("POST /api/sessions/{id}/upload", auth(a.upload))
	mux.HandleFunc("POST /api/sessions/{id}/download", auth(a.download))
	mux.HandleFunc("GET /api/downloads/{name}", auth(a.serveDownload))
	mux.HandleFunc("GET /api/archive", auth(a.searchArchive))
	mux.HandleFunc("GET /api/archive/{id}/log", auth(a.archiveLog))
	mux.HandleFunc("PATCH /api/archive/{id}", auth(a.patchArchive))
	mux.HandleFunc("DELETE /api/archive/{id}", auth(a.deleteArchive))
	mux.HandleFunc("GET /api/unlinked", auth(a.unlinked))
	mux.HandleFunc("GET /api/whoami", auth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, callerOf(r))
	}))
	mux.HandleFunc("GET /api/logs/stats", auth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, a.m.LogStats())
	}))
	mux.HandleFunc("POST /api/restart", auth(func(w http.ResponseWriter, r *http.Request) {
		if err := restartManager(a.m); err != nil {
			writeErr(w, 500, err)
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	}))
	mux.HandleFunc("POST /api/shutdown", auth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true})
		go func() {
			time.Sleep(200 * time.Millisecond)
			exitManager(a.m, 0)
		}()
	}))
	mux.HandleFunc("GET /mcp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", "POST")
		writeErr(w, 405, errors.New("this MCP endpoint only supports POST (no server-initiated stream)"))
	})
	return logRequests(mux)
}

func logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r)
	})
}

// role returns "user" for the web token, "agent" for the API token, or
// "" if neither matches.
func (a *API) role(r *http.Request) string {
	tok := ""
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		tok = strings.TrimSpace(h[7:])
	} else if h := r.Header.Get("X-Token"); h != "" {
		tok = h
	} else {
		tok = r.URL.Query().Get("token")
	}
	if tok == "" {
		return ""
	}
	cfg := a.m.conf()
	if subtle.ConstantTimeCompare([]byte(tok), []byte(cfg.WebToken)) == 1 {
		return "user"
	}
	if subtle.ConstantTimeCompare([]byte(tok), []byte(cfg.Token)) == 1 {
		return "agent"
	}
	return ""
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]any{"ok": false, "error": err.Error()})
}

func readJSON(r *http.Request, v any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func (a *API) session(w http.ResponseWriter, r *http.Request) *Session {
	s, err := a.m.Get(r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, err)
		return nil
	}
	return s
}

func statusFor(err error) int {
	var ae *AccessError
	if errors.As(err, &ae) {
		return 403
	}
	var re *ReviewError
	if errors.As(err, &re) {
		return 403
	}
	if errors.Is(err, errOffline) {
		return 409
	}
	return 400
}

func (a *API) listSessions(w http.ResponseWriter, r *http.Request) {
	list := a.m.List()
	// Exited sessions are in the archive (/api/archive); ?all=1 also
	// returns those still held in memory.
	if r.URL.Query().Get("all") != "1" {
		out := list[:0]
		for _, v := range list {
			if v.Online {
				out = append(out, v)
			}
		}
		list = out
	}
	writeJSON(w, 200, map[string]any{"sessions": list})
}

func (a *API) getSession(w http.ResponseWriter, r *http.Request) {
	s := a.session(w, r)
	if s == nil {
		return
	}
	resp := map[string]any{"session": s.View(), "log_files": s.LogParts()}
	if s.View().Online {
		if raw, err := s.Request(3*time.Second, "win", "info"); err == nil {
			var wi struct {
				Window map[string]any `json:"window"`
			}
			json.Unmarshal(raw, &wi)
			resp["window"] = wi.Window
		}
	}
	writeJSON(w, 200, resp)
}

func (a *API) patchSession(w http.ResponseWriter, r *http.Request) {
	s := a.session(w, r)
	if s == nil {
		return
	}
	var body struct {
		Name         *string `json:"name"`
		AgentControl *bool   `json:"agent_control"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, 400, err)
		return
	}
	if body.AgentControl != nil {
		if !callerOf(r).IsUser() {
			writeErr(w, 403, errors.New("only the user can change agent control (web UI)"))
			return
		}
		if err := a.m.SetAgentControl(s, *body.AgentControl); err != nil {
			writeErr(w, statusFor(err), err)
			return
		}
	}
	if body.Name != nil {
		if err := a.m.Authorize(r.Context(), s, callerOf(r), "rename"); err != nil {
			writeErr(w, 403, err)
			return
		}
		s.mu.Lock()
		s.Name = *body.Name
		s.changed()
		s.mu.Unlock()
		a.m.listChanged()
		a.m.archiveSession(s)
	}
	writeJSON(w, 200, map[string]any{"session": s.View()})
}

func (a *API) closeSession(w http.ResponseWriter, r *http.Request) {
	s := a.gated(w, r, "closeSession")
	if s == nil {
		return
	}
	v := s.View()
	if v.Online {
		if _, err := s.Request(3*time.Second, "close"); err != nil && r.URL.Query().Get("force") != "1" {
			writeErr(w, statusFor(err), err)
			return
		}
		if r.URL.Query().Get("force") == "1" {
			if p, err := os.FindProcess(v.PID); err == nil {
				p.Kill()
			}
		}
	}
	if !v.Online || r.URL.Query().Get("remove") == "1" {
		a.m.Remove(s)
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (a *API) launch(w http.ResponseWriter, r *http.Request) {
	var req LaunchRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	if !callerOf(r).IsUser() {
		on := true
		req.AgentControl = &on
	}
	req.Caller, req.Ctx = callerOf(r), r.Context()
	res, err := a.m.Launch(req)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, res)
}

type inputBody struct {
	InputItem
	Seq []InputItem `json:"seq"`
}

func (a *API) input(w http.ResponseWriter, r *http.Request) {
	s := a.gated(w, r, "input")
	if s == nil {
		return
	}
	var body inputBody
	if err := readJSON(r, &body); err != nil {
		writeErr(w, 400, err)
		return
	}
	items := body.Seq
	single := body.InputItem
	if single.Text != "" || single.Line != "" || len(single.Keys) > 0 || single.Key != "" ||
		single.Paste != "" || single.Raw != "" {
		items = append([]InputItem{single}, items...)
	}
	if len(items) == 0 {
		writeErr(w, 400, errors.New("nothing to send: use text, line, keys, key, paste, raw or seq"))
		return
	}
	res, err := a.m.InputGated(r.Context(), s, callerOf(r), items)
	if err != nil {
		writeErr(w, statusFor(err), err)
		return
	}
	writeJSON(w, 200, res)
}

func (a *API) screen(w http.ResponseWriter, r *http.Request) {
	s := a.gated(w, r, "screen")
	if s == nil {
		return
	}
	q := r.URL.Query()
	sb, _ := strconv.Atoi(q.Get("scrollback"))
	attrs := q.Get("attrs") == "1"
	scr, err := s.Snapshot(sb, attrs)
	if err != nil {
		writeErr(w, statusFor(err), err)
		return
	}
	if q.Get("format") == "text" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, scr.Text()+"\n")
		return
	}
	writeJSON(w, 200, map[string]any{
		"text": scr.Text(), "screen": scr,
	})
}

func (a *API) output(w http.ResponseWriter, r *http.Request) {
	s := a.gated(w, r, "output")
	if s == nil {
		return
	}
	q := r.URL.Query()
	var since int64
	switch q.Get("since") {
	case "", "0":
		since = 0
	case "last_input":
		since = s.LastInputOffset()
	default:
		v, err := strconv.ParseInt(q.Get("since"), 10, 64)
		if err != nil {
			writeErr(w, 400, errors.New("since must be an integer offset, a negative number (last N bytes) or 'last_input'"))
			return
		}
		since = v
	}
	data, start, end := s.OutputSince(since)
	truncated := false
	if mx, _ := strconv.Atoi(q.Get("max_bytes")); mx > 0 && len(data) > mx {
		// keep the tail; the caller can page backwards with since
		data = data[len(data)-mx:]
		start = end - int64(mx)
		truncated = true
	}
	format := q.Get("format")
	resp := map[string]any{"since": start, "next": end, "truncated": truncated}
	if since > 0 && start > since {
		resp["note"] = "requested offset is no longer in memory; use /log for the full saved output"
	}
	switch format {
	case "raw":
		resp["data_b64"] = base64.StdEncoding.EncodeToString(data)
	case "ansi":
		resp["data"] = string(data)
	default:
		resp["text"] = CleanText(data)
	}
	writeJSON(w, 200, resp)
}

func (a *API) downloadLog(w http.ResponseWriter, r *http.Request) {
	s := a.gated(w, r, "downloadLog")
	if s == nil {
		return
	}
	v := s.View()
	name := fmt.Sprintf("%s_%s", v.ID, logHostName(v.Host))
	from, to, err := timeRange(r)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	if r.URL.Query().Get("format") == "raw" {
		if len(s.LogParts()) == 0 {
			writeErr(w, 404, errors.New("no log for this session (logging disabled or no output yet)"))
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.raw.log"`)
		s.WriteLogRange(w, from, to)
		return
	}
	var buf strings.Builder
	err = s.WriteLogRange(&buf, from, to)
	data := []byte(buf.String())
	if err != nil {
		writeErr(w, 404, errors.New("no log for this session (logging disabled or no output yet)"))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if r.URL.Query().Get("inline") != "1" {
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.txt"`)
	}
	io.WriteString(w, CleanText(data))
}

func (a *API) saveOutput(w http.ResponseWriter, r *http.Request) {
	s := a.gated(w, r, "saveOutput")
	if s == nil {
		return
	}
	var body struct {
		Path   string `json:"path"`
		Format string `json:"format"` // text (default) | raw
		Since  int64  `json:"since"`
		Append bool   `json:"append"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, 400, err)
		return
	}
	res, err := saveSessionOutputEx(a.m, s, body.Path, body.Format, body.Since, body.Append)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, res)
}

func saveSessionOutput(m *Manager, s *Session, path, format string) (map[string]any, error) {
	return saveSessionOutputEx(m, s, path, format, 0, false)
}

func saveSessionOutputEx(m *Manager, s *Session, path, format string, since int64, appendMode bool) (map[string]any, error) {
	v := s.View()
	var data []byte
	if since > 0 {
		data, _, _ = s.OutputSince(since)
	} else {
		var err error
		data, err = s.ReadLog()
		if err != nil || len(data) == 0 {
			data, _, _ = s.OutputSince(0)
		}
	}
	if format != "raw" {
		data = []byte(CleanText(data))
	}
	if path == "" {
		dir := filepath.Join(m.conf().LogDir, "saved")
		os.MkdirAll(dir, 0o700)
		ext := ".txt"
		if format == "raw" {
			ext = ".raw.log"
		}
		path = filepath.Join(dir, fmt.Sprintf("%s_%s_%s%s", time.Now().Format("20060102-150405"), v.ID, safeName(v.Host), ext))
	}
	if dir := filepath.Dir(path); dir != "" {
		os.MkdirAll(dir, 0o755)
	}
	flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if appendMode {
		flags = os.O_CREATE | os.O_WRONLY | os.O_APPEND
	}
	f, err := os.OpenFile(path, flags, 0o644)
	if err != nil {
		return nil, err
	}
	n, err := f.Write(data)
	f.Close()
	if err != nil {
		return nil, err
	}
	abs, _ := filepath.Abs(path)
	return map[string]any{"ok": true, "path": abs, "bytes": n}, nil
}

func (a *API) wait(w http.ResponseWriter, r *http.Request) {
	s := a.gated(w, r, "wait")
	if s == nil {
		return
	}
	var o WaitOptions
	if err := readJSON(r, &o); err != nil {
		writeErr(w, 400, err)
		return
	}
	res, err := s.Wait(o)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, res)
}

func (a *API) exec(w http.ResponseWriter, r *http.Request) {
	s := a.gated(w, r, "exec")
	if s == nil {
		return
	}
	var o ExecOptions
	if err := readJSON(r, &o); err != nil {
		writeErr(w, 400, err)
		return
	}
	res, err := a.m.ExecGated(r.Context(), s, callerOf(r), o)
	if err != nil {
		writeErr(w, statusFor(err), err)
		return
	}
	writeJSON(w, 200, res)
}

func (a *API) window(w http.ResponseWriter, r *http.Request) {
	s := a.gated(w, r, "window")
	if s == nil {
		return
	}
	var body struct {
		Action  string `json:"action"`
		Desktop int    `json:"desktop"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, 400, err)
		return
	}
	if body.Action == "" {
		body.Action = "info"
	}
	args := []string{body.Action}
	if body.Action == "desktop" {
		args = append(args, strconv.Itoa(body.Desktop))
	}
	raw, err := s.Request(10*time.Second, "win", args...)
	if err != nil {
		writeErr(w, statusFor(err), err)
		return
	}
	var wi struct {
		Window map[string]any `json:"window"`
	}
	json.Unmarshal(raw, &wi)
	if d, ok := wi.Window["desktop"].(float64); ok {
		s.mu.Lock()
		s.Desktop = int(d)
		s.changed()
		s.mu.Unlock()
		a.m.listChanged()
	}
	writeJSON(w, 200, map[string]any{"ok": true, "window": wi.Window})
}

func (a *API) resize(w http.ResponseWriter, r *http.Request) {
	s := a.gated(w, r, "resize")
	if s == nil {
		return
	}
	var body struct {
		Cols int `json:"cols"`
		Rows int `json:"rows"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, 400, err)
		return
	}
	if _, err := s.Request(5*time.Second, "resize", strconv.Itoa(body.Cols), strconv.Itoa(body.Rows)); err != nil {
		writeErr(w, statusFor(err), err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// ---------------------------------------------------------------------
// Server-sent events

func sseHeaders(w http.ResponseWriter) (http.Flusher, bool) {
	f, ok := w.(http.Flusher)
	if !ok {
		return nil, false
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	return f, true
}

// A pusher delivers one named event to a web client (SSE or WebSocket).
type pusher func(event string, v any) error

// pushEvents sends the session list, desktops and manager events until ctx
// ends or the client stops taking them.
func (a *API) pushEvents(ctx context.Context, push pusher, ping func() error) {
	ch := a.m.Subscribe()
	defer a.m.Unsubscribe(ch)
	if push("sessions", a.m.List()) != nil || push("desktops", ListDesktops()) != nil {
		return
	}
	pingT := time.NewTicker(15 * time.Second)
	defer pingT.Stop()
	desk := time.NewTicker(3 * time.Second)
	defer desk.Stop()
	lastDesk := ""
	for {
		var err error
		select {
		case <-ctx.Done():
			return
		case ev := <-ch:
			err = push(ev.Type, ev.Data)
		case <-desk.C:
			d := ListDesktops()
			b, _ := json.Marshal(d)
			if string(b) != lastDesk {
				lastDesk = string(b)
				err = push("desktops", d)
			}
		case <-pingT.C:
			err = ping()
		}
		if err != nil {
			return
		}
	}
}

// pushScreen sends colour screen snapshots of one session whenever it
// changes, until ctx ends or the client stops taking them.
func (a *API) pushScreen(ctx context.Context, s *Session, push pusher) {
	minGap := 80 * time.Millisecond
	var lastJSON string
	lastPush := time.Time{}
	for {
		ch := s.waitCh()
		var err error
		if !s.View().Online {
			err = push("offline", s.View())
		} else if scr, serr := s.Snapshot(0, true); serr == nil {
			b, _ := json.Marshal(scr)
			if string(b) != lastJSON {
				lastJSON = string(b)
				err = push("screen", json.RawMessage(b))
				lastPush = time.Now()
			}
		} else {
			err = push("error", map[string]string{"error": serr.Error()})
		}
		if err != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ch:
		case <-time.After(2 * time.Second):
		}
		if gap := time.Since(lastPush); gap < minGap {
			select {
			case <-ctx.Done():
				return
			case <-time.After(minGap - gap):
			}
		}
	}
}

func ssePusher(w http.ResponseWriter, f http.Flusher) pusher {
	return func(event string, v any) error {
		data, _ := json.Marshal(v)
		_, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
		f.Flush()
		return err
	}
}

func (a *API) events(w http.ResponseWriter, r *http.Request) {
	f, ok := sseHeaders(w)
	if !ok {
		writeErr(w, 500, errors.New("streaming unsupported"))
		return
	}
	a.pushEvents(r.Context(), ssePusher(w, f), func() error {
		_, err := io.WriteString(w, ": ping\n\n")
		f.Flush()
		return err
	})
}

// stream pushes colour screen snapshots of one session whenever it changes.
func (a *API) stream(w http.ResponseWriter, r *http.Request) {
	s := a.gated(w, r, "stream")
	if s == nil {
		return
	}
	f, ok := sseHeaders(w)
	if !ok {
		return
	}
	a.pushScreen(r.Context(), s, ssePusher(w, f))
}

