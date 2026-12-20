package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var errOffline = errors.New("session is offline (PuTTY window has exited or disconnected)")

// Session is one PuTTY window known to the manager.
type Session struct {
	mgr *Manager

	inputGate chan struct{} // one reviewed agent input at a time (review.go)

	mu          sync.Mutex
	ID          string
	Name        string
	LaunchID    string
	Launched    bool // started via the manager API
	PID         int
	HWND        uint64
	Exe         string
	Proto       string
	Host        string
	Port        int
	User        string
	Title       string
	State       string
	StateMsg    string
	Cols, Rows  int
	Desktop     int
	Version     string
	Online      bool
	CreatedAt   time.Time
	ConnectedAt time.Time
	ExitedAt    time.Time
	LastOutput  time.Time
	LastInputAt time.Time
	Prompt      *PromptInfo

	// output: buf holds bytes [base, base+len(buf))
	buf       []byte
	base      int64
	lastInput int64 // output offset at the time of the last API input
	log       sessionLog

	// reconnect support: how the session was launched (password
	// removed) and, if remember_passwords is on, the password (memory
	// only, never serialised).
	launchReq *LaunchRequest
	secret    string

	// agent access (see access.go)
	AgentControl bool
	denied       map[string]bool // agent key -> denied by the user
	consent      *consentWait    // dialog currently shown in PuTTY

	prevBytes int64 // output of earlier runs (session restored from the archive)

	// file transfers (zmodem.go / transfer.go)
	zm        *zmTransfer // running transfer
	zmTail    []byte      // end of the last output chunk (split start sequences)
	zmPending *zmRequest  // API request waiting for its transfer to start
	outTotal  int64       // bytes received on the current link (PuTTY counts too)

	notify chan struct{} // closed & replaced on every change

	// link
	conn    net.Conn
	wmu     sync.Mutex
	reqID   int64
	pending map[int64]chan json.RawMessage
}

type PromptInfo struct {
	Name    string       `json:"name"`
	Prompts []PromptItem `json:"prompts"`
	At      time.Time    `json:"at"`
}
type PromptItem struct {
	Text string `json:"text"`
	Echo bool   `json:"echo"`
}

// SessionView is the JSON shape returned by the API.
type SessionView struct {
	ID          string      `json:"id"`
	Name        string      `json:"name,omitempty"`
	Online      bool        `json:"online"`
	State       string      `json:"state"`
	StateMsg    string      `json:"state_msg,omitempty"`
	Proto       string      `json:"proto"`
	Host        string      `json:"host"`
	Port        int         `json:"port"`
	User        string      `json:"user,omitempty"`
	Title       string      `json:"title"`
	Cols        int         `json:"cols"`
	Rows        int         `json:"rows"`
	Desktop     int         `json:"desktop"`
	PID         int         `json:"pid"`
	HWND        uint64      `json:"hwnd"`
	Launched    bool        `json:"launched_by_manager"`
	AgentCtl    bool        `json:"agent_control"`         // agents may use this session without asking
	Asking      bool        `json:"asking_user,omitempty"` // an access dialog is open in PuTTY
	Reviewers   []string    `json:"reviewers,omitempty"`   // agents reviewing agent input here
	CreatedAt   time.Time   `json:"created_at"`
	ConnectedAt *time.Time  `json:"connected_at,omitempty"`
	ExitedAt    *time.Time  `json:"exited_at,omitempty"`
	LastOutput  *time.Time  `json:"last_output_at,omitempty"`
	OutputBytes int64       `json:"output_bytes"`
	LogFile     string      `json:"log_file"`
	Prompt      *PromptInfo `json:"pending_prompt,omitempty"`
}

func tptr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func (s *Session) View() SessionView {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := SessionView{
		ID: s.ID, Name: s.Name, Online: s.Online, State: s.State,
		StateMsg: s.StateMsg, Proto: s.Proto, Host: s.Host, Port: s.Port,
		User: s.User, Title: s.Title, Cols: s.Cols, Rows: s.Rows,
		Desktop: s.Desktop, PID: s.PID, HWND: s.HWND, Launched: s.Launched,
		CreatedAt: s.CreatedAt, ConnectedAt: tptr(s.ConnectedAt),
		ExitedAt: tptr(s.ExitedAt), LastOutput: tptr(s.LastOutput),
		OutputBytes: s.base + int64(len(s.buf)), LogFile: s.logFileLocked(), AgentCtl: s.AgentControl, Asking: s.consent != nil,
	}
	if s.State == "auth" {
		v.Prompt = s.Prompt
	}
	if s.mgr != nil {
		v.Reviewers = s.mgr.reviewerNames(s.ID)
	}
	return v
}

func (s *Session) changed() {
	close(s.notify)
	s.notify = make(chan struct{})
}

// Wait channel: closed on the next change after this call.
func (s *Session) waitCh() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notify
}

func (s *Session) OutTotal() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.base + int64(len(s.buf))
}

func (s *Session) LastInputOffset() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastInput
}

// OutputSince returns raw output from offset since (clamped to what is
// still in memory), the actual start offset and the end offset.
func (s *Session) OutputSince(since int64) (data []byte, start, end int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	end = s.base + int64(len(s.buf))
	if since < 0 {
		since = end + since // negative: last N bytes
	}
	if since < s.base {
		since = s.base
	}
	if since > end {
		since = end
	}
	data = append([]byte(nil), s.buf[since-s.base:]...)
	return data, since, end
}

func (s *Session) appendOutput(d []byte) {
	s.mu.Lock()
	s.appendOutputLocked(d)
	s.mu.Unlock()
}

func (s *Session) appendOutputLocked(d []byte) {
	s.buf = append(s.buf, d...)
	maxMem := s.mgr.conf().OutputBufferMB << 20
	if maxMem <= 0 {
		maxMem = 8 << 20
	}
	if len(s.buf) > maxMem {
		drop := len(s.buf) - maxMem/2
		s.buf = append([]byte(nil), s.buf[drop:]...)
		s.base += int64(drop)
	}
	s.LastOutput = time.Now()
	s.logWriteLocked(d)
	s.changed()
}

// ---------------------------------------------------------------------
// Requests to PuTTY

func pctEncode(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	return b.String()
}

type puttyResp struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

// Request sends a command to the PuTTY window and waits for its reply.
func (s *Session) Request(timeout time.Duration, cmd string, args ...string) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	raw, err := s.RequestCtx(ctx, cmd, args...)
	if errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("PuTTY did not answer within %v (a modal dialog may be open in the window)", timeout)
	}
	return raw, err
}

// RequestCtx is Request that waits until ctx ends instead of a timeout.
func (s *Session) RequestCtx(ctx context.Context, cmd string, args ...string) (json.RawMessage, error) {
	s.mu.Lock()
	if !s.Online || s.conn == nil {
		s.mu.Unlock()
		return nil, errOffline
	}
	s.reqID++
	id := s.reqID
	ch := make(chan json.RawMessage, 1)
	s.pending[id] = ch
	conn := s.conn
	s.mu.Unlock()

	var line strings.Builder
	line.WriteString(strconv.FormatInt(id, 10))
	line.WriteByte(' ')
	line.WriteString(cmd)
	for _, a := range args {
		line.WriteByte(' ')
		line.WriteString(pctEncode(a))
	}
	line.WriteByte('\n')

	s.wmu.Lock()
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := conn.Write([]byte(line.String()))
	s.wmu.Unlock()
	if err != nil {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		return nil, err
	}

	select {
	case raw, ok := <-ch:
		if !ok {
			return nil, errOffline
		}
		var r puttyResp
		json.Unmarshal(raw, &r)
		if !r.OK {
			return raw, errors.New(r.Error)
		}
		return raw, nil
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}

// markInput records the output offset at the moment input is sent, so
// that later reads/waits can default to "output since my last input".
func (s *Session) markInput() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastInput = s.base + int64(len(s.buf))
	s.LastInputAt = time.Now()
	return s.lastInput
}

// InputItem is one step of an input sequence.
type InputItem struct {
	Text  string   `json:"text,omitempty"`  // typed as-is (UTF-8)
	Line  string   `json:"line,omitempty"`  // typed, followed by Enter
	Keys  []string `json:"keys,omitempty"`  // key names: Enter, Ctrl-C, Up, F5...
	Key   string   `json:"key,omitempty"`   // single key name
	Paste string   `json:"paste,omitempty"` // pasted (bracketed paste aware)
	Raw   string   `json:"raw,omitempty"`   // bytes sent without charset translation
	Sleep int      `json:"sleep_ms,omitempty"`
}

func (s *Session) SendInput(items []InputItem) (int64, error) {
	s.mu.Lock()
	busy := s.zm != nil
	s.mu.Unlock()
	if busy {
		return 0, errors.New("a file transfer is running in this session; input would corrupt it")
	}
	since := s.markInput()
	for _, it := range items {
		var err error
		switch {
		case it.Text != "":
			_, err = s.Request(5*time.Second, "text", it.Text)
		case it.Line != "":
			_, err = s.Request(5*time.Second, "text", it.Line)
			if err == nil {
				_, err = s.Request(5*time.Second, "key", "Enter")
			}
		case len(it.Keys) > 0 || it.Key != "":
			keys := it.Keys
			if it.Key != "" {
				keys = append([]string{it.Key}, keys...)
			}
			_, err = s.Request(5*time.Second, "key", keys...)
		case it.Paste != "":
			_, err = s.Request(5*time.Second, "paste", it.Paste)
		case it.Raw != "":
			_, err = s.Request(5*time.Second, "raw", it.Raw)
		}
		if err != nil {
			return since, err
		}
		if it.Sleep > 0 {
			time.Sleep(time.Duration(it.Sleep) * time.Millisecond)
		}
	}
	return since, nil
}

// Screen is a terminal snapshot as produced by PuTTY.
type Screen struct {
	Cols            int            `json:"cols"`
	Rows            int            `json:"rows"`
	CX              int            `json:"cx"`
	CY              int            `json:"cy"`
	CursorVisible   bool           `json:"cursor_visible"`
	AltScreen       bool           `json:"alt_screen"`
	AppCursor       bool           `json:"app_cursor"`
	ScrollbackTotal int            `json:"scrollback_total"`
	Scrollback      int            `json:"scrollback"`
	Lines           []string       `json:"lines"`
	Runs            [][][]any      `json:"runs,omitempty"`
	Palette         []string       `json:"palette,omitempty"`
	Title           string         `json:"title"`
	State           string         `json:"state"`
	Offset          int64          `json:"output_offset"`
	Extra           map[string]any `json:"-"`
}

func (s *Session) Snapshot(scrollback int, attrs bool) (*Screen, error) {
	a := "0"
	if attrs {
		a = "1"
	}
	raw, err := s.Request(5*time.Second, "snap", strconv.Itoa(scrollback), a)
	if err != nil {
		return nil, err
	}
	var r struct {
		Screen Screen `json:"screen"`
		Title  string `json:"title"`
		State  string `json:"state"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	scr := r.Screen
	scr.Title = r.Title
	scr.State = r.State
	// The snapshot reply arrives in-order after all output that the
	// window had produced when it was taken.
	scr.Offset = s.OutTotal()
	return &scr, nil
}

// ScreenText renders the visible screen (plus scrollback) as text.
func (scr *Screen) Text() string {
	lines := scr.Lines
	end := len(lines)
	for end > 0 && strings.TrimSpace(lines[end-1]) == "" && end-1 > scr.CY+scr.Scrollback {
		end--
	}
	return strings.Join(lines[:end], "\n")
}

// ---------------------------------------------------------------------
// Waiting

type WaitOptions struct {
	Pattern   string `json:"pattern"`
	Literal   bool   `json:"literal"`    // pattern is a plain substring
	Since     *int64 `json:"since"`      // default: offset of last input
	TimeoutMS int    `json:"timeout_ms"` // default 30000
	IdleMS    int    `json:"idle_ms"`    // succeed when output is quiet this long
	Target    string `json:"target"`     // "output" (default) or "screen"
}

type WaitResult struct {
	Matched   bool     `json:"matched"`
	Reason    string   `json:"reason"` // pattern | idle | timeout | closed
	Match     string   `json:"match,omitempty"`
	Groups    []string `json:"groups,omitempty"`
	Output    string   `json:"output"`
	Next      int64    `json:"next"`
	Since     int64    `json:"since"`
	ElapsedMS int64    `json:"elapsed_ms"`
}

func compilePattern(p string, literal bool) (*regexp.Regexp, error) {
	if p == "" {
		return nil, nil
	}
	if literal {
		return regexp.Compile(regexp.QuoteMeta(p))
	}
	return regexp.Compile("(?m)" + p)
}

func (s *Session) Wait(o WaitOptions) (*WaitResult, error) {
	re, err := compilePattern(o.Pattern, o.Literal)
	if err != nil {
		return nil, fmt.Errorf("bad pattern: %w", err)
	}
	if re == nil && o.IdleMS <= 0 {
		return nil, errors.New("pattern or idle_ms is required")
	}
	timeout := time.Duration(o.TimeoutMS) * time.Millisecond
	if o.TimeoutMS <= 0 {
		timeout = 30 * time.Second
	}
	since := s.LastInputOffset()
	if o.Since != nil {
		since = *o.Since
	}
	startT := time.Now()
	deadline := startT.Add(timeout)
	res := &WaitResult{Since: since}
	lastChange := time.Now()
	lastTotal := s.OutTotal()
	for {
		ch := s.waitCh()
		data, start, end := s.OutputSince(since)
		res.Since = start
		res.Next = end
		text := CleanText(data)
		res.Output = text
		if end != lastTotal {
			lastTotal = end
			lastChange = time.Now()
		}
		if re != nil {
			hay := text
			if o.Target == "screen" {
				scr, err := s.Snapshot(0, false)
				if err == nil {
					hay = scr.Text()
				}
			}
			if m := re.FindStringSubmatch(hay); m != nil {
				res.Matched = true
				res.Reason = "pattern"
				res.Match = m[0]
				res.Groups = m[1:]
				res.ElapsedMS = time.Since(startT).Milliseconds()
				return res, nil
			}
		}
		if o.IdleMS > 0 && time.Since(lastChange) >= time.Duration(o.IdleMS)*time.Millisecond {
			res.Reason = "idle"
			res.Matched = re == nil
			res.ElapsedMS = time.Since(startT).Milliseconds()
			return res, nil
		}
		s.mu.Lock()
		online := s.Online
		s.mu.Unlock()
		if !online {
			res.Reason = "closed"
			res.ElapsedMS = time.Since(startT).Milliseconds()
			return res, nil
		}
		now := time.Now()
		if now.After(deadline) {
			res.Reason = "timeout"
			res.ElapsedMS = time.Since(startT).Milliseconds()
			return res, nil
		}
		wake := deadline.Sub(now)
		if o.IdleMS > 0 {
			idleLeft := time.Duration(o.IdleMS)*time.Millisecond - time.Since(lastChange)
			if idleLeft < wake {
				wake = idleLeft + 10*time.Millisecond
			}
		}
		if o.Target == "screen" && wake > 500*time.Millisecond {
			wake = 500 * time.Millisecond // screen may change without output (resize)
		}
		t := time.NewTimer(wake)
		select {
		case <-ch:
		case <-t.C:
		}
		t.Stop()
	}
}

// ---------------------------------------------------------------------
// Exec: type a command line and collect its output.

type ExecOptions struct {
	Command   string `json:"command"`
	Prompt    string `json:"prompt"`     // regex matching the shell prompt (last line)
	TimeoutMS int    `json:"timeout_ms"` // default 60000
	IdleMS    int    `json:"idle_ms"`    // give up waiting for a prompt after this much silence (default 10000)
	ExitCode  bool   `json:"exit_code"`  // append "; echo marker $?" (POSIX shells) to get the exit status

	// Batch: several command lines, reviewed together, run in order.
	Commands        []string `json:"commands,omitempty"`
	ContinueOnError bool     `json:"continue_on_error,omitempty"` // default: stop at a non-zero exit code, timeout or closed session
}

type BatchResult struct {
	Results   []*ExecResult `json:"results"`
	Completed int           `json:"completed"`         // commands run
	Stopped   string        `json:"stopped,omitempty"` // why the batch stopped early
}

// ExecBatch runs o.Commands one after another (see Exec).
func (s *Session) ExecBatch(o ExecOptions) (*BatchResult, error) {
	br := &BatchResult{Results: []*ExecResult{}}
	for i, c := range o.Commands {
		one := o
		one.Command, one.Commands = c, nil
		res, err := s.Exec(one)
		if err != nil {
			br.Stopped = fmt.Sprintf("command %d: %v", i+1, err)
			return br, nil
		}
		br.Results = append(br.Results, res)
		br.Completed++
		if o.ContinueOnError || i == len(o.Commands)-1 {
			continue
		}
		if res.ExitCode != nil && *res.ExitCode != 0 {
			br.Stopped = fmt.Sprintf("command %d exited with %d", i+1, *res.ExitCode)
			break
		}
		if res.Reason == "timeout" || res.Reason == "closed" {
			br.Stopped = fmt.Sprintf("command %d: %s", i+1, res.Reason)
			break
		}
	}
	return br, nil
}

type ExecResult struct {
	Output    string `json:"output"`
	Prompt    string `json:"prompt,omitempty"`
	Reason    string `json:"reason"` // prompt | marker | idle | timeout | closed
	ExitCode  *int   `json:"exit_code,omitempty"`
	Since     int64  `json:"since"`
	Next      int64  `json:"next"`
	ElapsedMS int64  `json:"elapsed_ms"`
}

const defaultPromptRe = `[$#>%][ \t]*$`

func (s *Session) Exec(o ExecOptions) (*ExecResult, error) {
	cfg := s.mgr.conf()
	promptRe := o.Prompt
	if promptRe == "" {
		promptRe = cfg.ExecPrompt
	}
	if promptRe == "" {
		promptRe = defaultPromptRe
	}
	pre, err := regexp.Compile(promptRe)
	if err != nil {
		return nil, fmt.Errorf("bad prompt regex: %w", err)
	}
	timeout := time.Duration(o.TimeoutMS) * time.Millisecond
	if o.TimeoutMS <= 0 {
		timeout = time.Duration(cfg.ExecTimeoutMS) * time.Millisecond
	}
	idle := time.Duration(o.IdleMS) * time.Millisecond
	if o.IdleMS <= 0 {
		idle = time.Duration(cfg.ExecIdleMS) * time.Millisecond
	}
	cmd := o.Command
	var marker string
	var mre *regexp.Regexp
	if o.ExitCode {
		marker = "__PMGR_" + randHex(4)
		cmd = cmd + "; echo " + marker + "_$?_"
		mre = regexp.MustCompile("(?m)^" + marker + `_(\d+)_\s*$`)
	}
	since, err := s.SendInput([]InputItem{{Line: cmd}})
	if err != nil {
		return nil, err
	}
	startT := time.Now()
	deadline := startT.Add(timeout)
	res := &ExecResult{Since: since}
	lastTotal := since
	lastChange := time.Now()
	settle := 250 * time.Millisecond
	for {
		ch := s.waitCh()
		data, start, end := s.OutputSince(since)
		res.Since, res.Next = start, end
		if end != lastTotal {
			lastTotal = end
			lastChange = time.Now()
		}
		text := CleanText(data)
		quiet := time.Since(lastChange)
		done := ""
		if mre != nil {
			if m := mre.FindStringSubmatchIndex(text); m != nil && quiet >= settle/2 {
				code, _ := strconv.Atoi(text[m[2]:m[3]])
				res.ExitCode = &code
				// cut the marker line, keep prompt detection on the rest
				rest := text[m[1]:]
				text = text[:m[0]]
				res.Prompt = strings.TrimSpace(lastLine(rest))
				done = "marker"
			}
		} else if strings.Contains(text, "\n") {
			ll := lastLine(text)
			if pre.MatchString(ll) && quiet >= settle {
				res.Prompt = ll
				text = strings.TrimSuffix(text, ll)
				done = "prompt"
			}
		}
		if done == "" && quiet >= idle && end > since {
			done = "idle"
		}
		s.mu.Lock()
		online := s.Online
		s.mu.Unlock()
		if done == "" && !online {
			done = "closed"
		}
		if done == "" && time.Now().After(deadline) {
			done = "timeout"
		}
		if done != "" {
			res.Reason = done
			res.Output = stripEcho(text, o.Command, marker)
			res.ElapsedMS = time.Since(startT).Milliseconds()
			return res, nil
		}
		wake := time.Until(deadline)
		if w := settle - quiet + 5*time.Millisecond; w > 0 && w < wake {
			wake = w
		}
		if w := idle - quiet + 5*time.Millisecond; w > 0 && w < wake {
			wake = w
		}
		t := time.NewTimer(wake)
		select {
		case <-ch:
		case <-t.C:
		}
		t.Stop()
	}
}

// stripEcho removes the echoed command line from the start of output.
func stripEcho(text, cmd, marker string) string {
	lines := strings.Split(text, "\n")
	if len(lines) > 0 {
		first := lines[0]
		if (cmd != "" && strings.Contains(first, strings.TrimSpace(cmd))) ||
			(marker != "" && strings.Contains(first, marker)) {
			lines = lines[1:]
		}
	}
	out := strings.Join(lines, "\n")
	return strings.TrimRight(out, "\n")
}

// ---------------------------------------------------------------------
// Link (PuTTY <-> manager) protocol handling

type helloMsg struct {
	T        string `json:"t"`
	Secret   string `json:"secret"`
	SID      string `json:"sid"`
	LaunchID string `json:"launch_id"`
	Name     string `json:"name"`
	PID      int    `json:"pid"`
	HWND     uint64 `json:"hwnd"`
	Port     int    `json:"port"`
	Cols     int    `json:"cols"`
	Rows     int    `json:"rows"`
	Desktop  int    `json:"desktop"`
	Exe      string `json:"exe"`
	Proto    string `json:"proto"`
	Host     string `json:"host"`
	User     string `json:"user"`
	Title    string `json:"title"`
	Version  string `json:"version"`
	State    string `json:"state"`
	StateMsg string `json:"state_msg"`
	AgentCtl bool   `json:"agentctl"`
}

type linkMsg struct {
	T       string       `json:"t"`
	ID      int64        `json:"id"`
	D       []byte       `json:"d"` // base64
	State   string       `json:"state"`
	Msg     string       `json:"msg"`
	Title   string       `json:"title"`
	Cols    int          `json:"cols"`
	Rows    int          `json:"rows"`
	Name    string       `json:"name"`
	Prompts []PromptItem `json:"prompts"`
	Desktop int          `json:"desktop"`
}

func (m *Manager) handleLink(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReaderSize(conn, 256*1024)
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	first, err := r.ReadBytes('\n')
	if err != nil {
		m.logf("link from %s dropped before hello: %v", conn.RemoteAddr(), err)
		return
	}
	var h helloMsg
	if err := json.Unmarshal(first, &h); err != nil || h.T != "hello" {
		m.logf("link from %s dropped: bad hello (%v): %.120q", conn.RemoteAddr(), err, first)
		return
	}
	if h.Secret != m.linkSecret {
		m.logf("rejected link from pid %d: bad secret", h.PID)
		return
	}
	conn.SetReadDeadline(time.Time{})

	s := m.register(&h, conn)
	m.logf("session %s registered: pid=%d %s %s@%s:%d (%s)", s.ID, h.PID, h.Proto, h.User, h.Host, h.Port, h.State)

	s.wmu.Lock()
	conn.Write([]byte("0 welcome " + pctEncode(s.ID) + "\n"))
	s.wmu.Unlock()

	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			var msg linkMsg
			if json.Unmarshal(line, &msg) == nil {
				s.handleMsg(&msg, line)
			}
		}
		if err != nil {
			break
		}
	}
	m.unregister(s, conn)
}

func (s *Session) handleMsg(msg *linkMsg, raw []byte) {
	switch msg.T {
	case "out":
		if len(msg.D) > 0 {
			s.handleOutput(msg.D)
		}
	case "zcancel":
		// a key was pressed in the PuTTY window during a transfer
		s.mu.Lock()
		z := s.zm
		s.mu.Unlock()
		if z != nil {
			z.Cancel()
		}
	case "resp":
		s.mu.Lock()
		ch := s.pending[msg.ID]
		delete(s.pending, msg.ID)
		s.mu.Unlock()
		if ch != nil {
			ch <- json.RawMessage(append([]byte(nil), raw...))
		}
	case "state":
		s.mu.Lock()
		s.State = msg.State
		s.StateMsg = msg.Msg
		if msg.State == "connected" && s.ConnectedAt.IsZero() {
			s.ConnectedAt = time.Now()
		}
		s.changed()
		s.mu.Unlock()
		s.mgr.listChanged()
	case "title":
		s.mu.Lock()
		s.Title = msg.Title
		s.changed()
		s.mu.Unlock()
		s.mgr.listChanged()
	case "humanwriting":
		s.mgr.humanWriting(s.ID)
	case "resize":
		s.mu.Lock()
		s.Cols, s.Rows = msg.Cols, msg.Rows
		s.changed()
		s.mu.Unlock()
		s.mgr.listChanged()
	case "desktop":
		s.mu.Lock()
		s.Desktop = msg.Desktop
		s.changed()
		s.mu.Unlock()
		s.mgr.listChanged()
	case "prompt":
		s.mu.Lock()
		s.Prompt = &PromptInfo{Name: msg.Name, Prompts: msg.Prompts, At: time.Now()}
		s.changed()
		s.mu.Unlock()
		s.mgr.listChanged()
	}
}

func safeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if len(out) > 40 {
		out = out[:40]
	}
	return out
}

// logFileLocked is the file currently written (or the last one).
func (s *Session) logFileLocked() string {
	if s.log.f != nil {
		return s.log.path
	}
	if n := len(s.log.sets); n > 0 {
		set := s.log.sets[n-1]
		if parts := setParts(set.dir, set.base); len(parts) > 0 {
			return parts[len(parts)-1]
		}
	}
	return ""
}
