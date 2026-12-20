package main

// File transfers (ZMODEM, see zmodem.go): detection in the session
// output, interactive rz/sz typed by the user, and uploads/downloads
// requested through the API / MCP / CLI / web UI.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// handleOutput routes remote output: to a running transfer, or to the
// output buffer/log after checking for the start of a ZMODEM transfer.
func (s *Session) handleOutput(d []byte) {
	s.mu.Lock()
	before := s.outTotal
	s.outTotal += int64(len(d))
	if z := s.zm; z != nil {
		z.feed(d)
		s.mu.Unlock()
		return
	}
	if s.mgr.conf().ZmodemEnabled || s.zmPending != nil {
		probe := append(append([]byte(nil), s.zmTail...), d...)
		if i, kind := zmDetect(probe); i >= 0 {
			cut := i - len(s.zmTail)
			if cut > 0 {
				s.appendOutputLocked(d[:cut])
			}
			var req *zmRequest
			if p := s.zmPending; p != nil && p.kind == kind {
				req = p
				s.zmPending = nil
			}
			z := newTransfer(s, kind, req)
			z.startOff = before - int64(len(s.zmTail)) + int64(i)
			z.feed(probe[i:])
			s.zm = z
			s.zmTail = nil
			s.mu.Unlock()
			if req != nil {
				close(req.started)
			}
			go s.mgr.runTransfer(z)
			return
		}
		if len(probe) > 8 {
			probe = probe[len(probe)-8:]
		}
		s.zmTail = probe
	}
	s.appendOutputLocked(d)
	s.mu.Unlock()
	s.mgr.outputEvent(s)
}

// defaultDownloadDir is <install>\download when running from <install>\bin,
// else the user's Downloads folder.
func defaultDownloadDir() string { return filepath.Join(installDir(), "download") }

func (m *Manager) runTransfer(z *zmTransfer) {
	s := z.s
	start := time.Now()
	res := &TransferResult{Session: s.ID, Kind: z.kind}
	m.logf("session %s: ZMODEM %s started", s.ID, z.kind)

	var err error
	if _, cerr := s.Request(5*time.Second, "capture", "on"); cerr != nil {
		// Report what really happened (e.g. a PuTTY window started from an
		// older putty.exe that has no transfer support).
		err = fmt.Errorf("this PuTTY window cannot do file transfers (%v); open a new window with the current putty.exe", cerr)
	}
	switch z.kind {
	case "download":
		if err != nil {
			break
		}
		dir := m.conf().DownloadDir
		if z.req != nil && z.req.dir != "" {
			dir = z.req.dir
		}
		res.Dir = dir
		res.Files, err = z.receive(dir)
	case "upload":
		if err != nil {
			break
		}
		var files []string
		if z.req != nil {
			files = z.req.files
		} else {
			// rz typed in the terminal: let the user pick the files.
			z.display("\r\n[ZMODEM] the remote side is ready to receive: choose the files in the dialog...")
			raw, perr := s.Request(10*time.Minute, "pickfiles", "Upload to "+s.Host+" (rz)")
			if perr != nil {
				err = fmt.Errorf("could not open the file chooser in PuTTY: %v", perr)
			} else {
				var r struct {
					Files []string `json:"files"`
				}
				json.Unmarshal(raw, &r)
				files = r.Files
				if len(files) == 0 {
					err = errors.New("no files chosen")
				}
			}
		}
		if err == nil {
			res.Files, err = z.send(files)
		}
	}
	if err != nil {
		z.sendCancel()
		res.Error = err.Error()
	}
	for _, f := range res.Files {
		res.Bytes += f.Bytes
	}
	res.ElapsedMS = time.Since(start).Milliseconds()

	// Summary in the terminal, then give the terminal back.
	var note string
	verb := map[string]string{"download": "received", "upload": "sent"}[z.kind]
	cancelled := err == errZCancel || (err != nil && err.Error() == "no files chosen")
	switch {
	case cancelled && len(res.Files) == 0:
		note = fmt.Sprintf("[ZMODEM] %s cancelled (%s)", z.kind, res.Error)
	case err != nil && len(res.Files) == 0:
		note = fmt.Sprintf("[ZMODEM] %s failed: %s", z.kind, res.Error)
	case err != nil:
		note = fmt.Sprintf("[ZMODEM] %s %d file(s), then failed: %s", verb, len(res.Files), res.Error)
	default:
		names := make([]string, 0, len(res.Files))
		for _, f := range res.Files {
			names = append(names, f.Name)
		}
		note = fmt.Sprintf("[ZMODEM] %s %d file(s), %s in %.1fs: %s", verb, len(res.Files), fmtBytes(res.Bytes),
			float64(res.ElapsedMS)/1000, strings.Join(names, ", "))
		if z.kind == "download" {
			note += "  ->  " + res.Dir
		}
	}
	z.display("\r\x1b[K" + note + "\r\n")

	// Hand the stream back: everything after the last byte the transfer
	// consumed (e.g. the shell prompt) is normal output again. PuTTY hid
	// it while capturing; "capture off <offset>" makes it show exactly
	// those bytes.
	s.mu.Lock()
	s.zm = nil
	left := z.drain()
	upto := z.startOff + z.fed - int64(len(left))
	s.appendOutputLocked([]byte("\r\n" + note + "\r\n"))
	if len(left) > 0 {
		s.appendOutputLocked(left)
	}
	s.mu.Unlock()
	s.mgr.outputEvent(s)
	s.Request(5*time.Second, "capture", "off", strconv.FormatInt(upto, 10))

	m.logf("session %s: %s", s.ID, note)
	m.broadcast(Event{Type: "transfer", Data: TransferProgress{Session: s.ID, Kind: z.kind, Finished: true, Error: res.Error, Message: note}})
	if z.req != nil {
		z.req.done <- res
	}
	if tray != nil && z.req == nil {
		tray.balloon("File transfer "+map[bool]string{true: "failed", false: "finished"}[err != nil], note)
	}
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// startTransfer types cmd into the shell and waits for the transfer it
// starts, then for its end.
func (m *Manager) startTransfer(s *Session, req *zmRequest, cmd string, timeout time.Duration) (*TransferResult, error) {
	s.mu.Lock()
	switch {
	case !s.Online || s.conn == nil:
		s.mu.Unlock()
		return nil, errOffline
	case s.State == "closed" || s.State == "error":
		s.mu.Unlock()
		return nil, errors.New("the session is disconnected; reconnect it first")
	case s.zm != nil || s.zmPending != nil:
		s.mu.Unlock()
		return nil, errors.New("a file transfer is already running in this session")
	}
	s.zmPending = req
	s.mu.Unlock()

	since, err := s.SendInput([]InputItem{{Line: cmd}})
	if err != nil {
		s.mu.Lock()
		s.zmPending = nil
		s.mu.Unlock()
		return nil, err
	}
	select {
	case <-req.started:
	case <-time.After(15 * time.Second):
		s.mu.Lock()
		if s.zmPending == req {
			s.zmPending = nil
		}
		s.mu.Unlock()
		out, _, _ := s.OutputSince(since)
		tail := strings.TrimSpace(CleanText(out))
		if len(tail) > 400 {
			tail = tail[len(tail)-400:]
		}
		name := strings.Fields(cmd)[0]
		if strings.HasPrefix(cmd, "(") {
			name = "rz"
		}
		return nil, fmt.Errorf("%s did not start a ZMODEM transfer (is lrzsz installed on the remote host?). Output: %s", name, tail)
	}
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	select {
	case res := <-req.done:
		if res.Error != "" {
			return res, errors.New(res.Error)
		}
		return res, nil
	case <-time.After(timeout):
		s.mu.Lock()
		z := s.zm
		s.mu.Unlock()
		if z != nil {
			z.Cancel()
		}
		return nil, fmt.Errorf("transfer did not finish within %v", timeout)
	}
}

// Upload sends local files to the remote host (runs "rz" there).
func (m *Manager) Upload(s *Session, paths []string, remoteDir string, overwrite bool, timeout time.Duration) (*TransferResult, error) {
	if len(paths) == 0 {
		return nil, errors.New("no files to upload")
	}
	var abs []string
	for _, p := range paths {
		a, err := filepath.Abs(p)
		if err != nil {
			return nil, err
		}
		st, err := os.Stat(a)
		if err != nil {
			return nil, err
		}
		if !st.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", p)
		}
		abs = append(abs, a)
	}
	cmd := "rz -b"
	if overwrite {
		cmd += " -y"
	} else {
		cmd += " -E"
	}
	if remoteDir != "" {
		cmd = "(cd " + shQuote(remoteDir) + " && " + cmd + ")"
	}
	req := &zmRequest{kind: "upload", files: abs, started: make(chan struct{}), done: make(chan *TransferResult, 1)}
	return m.startTransfer(s, req, cmd, timeout)
}

// Download fetches remote files (runs "sz" there) into localDir.
func (m *Manager) Download(s *Session, remote []string, localDir string, timeout time.Duration) (*TransferResult, error) {
	if len(remote) == 0 {
		return nil, errors.New("no remote files given")
	}
	if localDir == "" {
		localDir = m.conf().DownloadDir
	}
	localDir, _ = filepath.Abs(localDir)
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		return nil, err
	}
	parts := []string{"sz -b"}
	for _, r := range remote {
		parts = append(parts, shQuote(r))
	}
	req := &zmRequest{kind: "download", dir: localDir, started: make(chan struct{}), done: make(chan *TransferResult, 1)}
	return m.startTransfer(s, req, strings.Join(parts, " "), timeout)
}

// ---------------------------------------------------------------------
// HTTP

func (a *API) upload(w http.ResponseWriter, r *http.Request) {
	s := a.gated(w, r, "upload")
	if s == nil {
		return
	}
	var body struct {
		LocalPaths []string `json:"local_paths"`
		RemoteDir  string   `json:"remote_dir"`
		Overwrite  *bool    `json:"overwrite"`
		TimeoutMS  int      `json:"timeout_ms"`
	}
	var tmp string
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		// web UI: the files come with the request
		paths, dir, err := saveUploads(r)
		if dir != "" {
			tmp = dir
			defer os.RemoveAll(tmp)
		}
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		body.LocalPaths = paths
		body.RemoteDir = r.FormValue("remote_dir")
		if v := r.FormValue("overwrite"); v != "" {
			b := v == "true" || v == "1"
			body.Overwrite = &b
		}
	} else if err := readJSON(r, &body); err != nil {
		writeErr(w, 400, err)
		return
	}
	overwrite := body.Overwrite == nil || *body.Overwrite
	var res *TransferResult
	_, err := a.m.Gate(r.Context(), s, callerOf(r), "upload", uploadText(body.LocalPaths, body.RemoteDir), false,
		func() (any, error) {
			var err error
			res, err = a.m.Upload(s, body.LocalPaths, body.RemoteDir, overwrite, time.Duration(body.TimeoutMS)*time.Millisecond)
			return res, err
		})
	if err != nil {
		writeJSON(w, 400, map[string]any{"ok": false, "error": err.Error(), "result": res})
		return
	}
	if tmp != "" {
		for i := range res.Files {
			res.Files[i].Path = "" // temporary copy, already deleted
		}
	}
	writeJSON(w, 200, res)
}

func saveUploads(r *http.Request) ([]string, string, error) {
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		return nil, "", err
	}
	fhs := r.MultipartForm.File["files"]
	if len(fhs) == 0 {
		return nil, "", errors.New("no files in the request (field 'files')")
	}
	dir := filepath.Join(configDir(), "tmp", "upload-"+randHex(6))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, "", err
	}
	var paths []string
	for _, fh := range fhs {
		p := filepath.Join(dir, safeFileName(fh.Filename))
		if err := copyUpload(fh, p); err != nil {
			return nil, dir, err
		}
		paths = append(paths, p)
	}
	return paths, dir, nil
}

func copyUpload(fh *multipart.FileHeader, dst string) error {
	src, err := fh.Open()
	if err != nil {
		return err
	}
	defer src.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, src)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

func (a *API) download(w http.ResponseWriter, r *http.Request) {
	s := a.gated(w, r, "download")
	if s == nil {
		return
	}
	var body struct {
		RemotePaths []string `json:"remote_paths"`
		LocalDir    string   `json:"local_dir"`
		TimeoutMS   int      `json:"timeout_ms"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, 400, err)
		return
	}
	var res *TransferResult
	_, err := a.m.Gate(r.Context(), s, callerOf(r), "download", downloadText(body.RemotePaths), false,
		func() (any, error) {
			var err error
			res, err = a.m.Download(s, body.RemotePaths, body.LocalDir, time.Duration(body.TimeoutMS)*time.Millisecond)
			return res, err
		})
	if err != nil {
		writeJSON(w, 400, map[string]any{"ok": false, "error": err.Error(), "result": res})
		return
	}
	writeJSON(w, 200, res)
}

// serveDownload lets the web UI fetch a file from the download directory.
func (a *API) serveDownload(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" || name != filepath.Base(name) || strings.ContainsAny(name, `/\`) {
		writeErr(w, 400, errors.New("bad file name"))
		return
	}
	p := filepath.Join(a.m.conf().DownloadDir, name)
	if !fileExists(p) {
		writeErr(w, 404, errors.New("no such file in the download directory"))
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="`+strings.ReplaceAll(name, `"`, "_")+`"`)
	http.ServeFile(w, r, p)
}
