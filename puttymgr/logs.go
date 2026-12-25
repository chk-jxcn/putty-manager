package main

// Session output logs with size/daily rotation, gzip compression and
// retention. File naming (dots in the host are replaced, so names parse
// unambiguously):
//
//	20261215-170405_s14_192-168-92-33.log         active file
//	20261215-170405_s14_192-168-92-33.001.log.gz  rotated part 1 (compressed)
//	20261215-170405_s14_192-168-92-33.002.log     rotated part 2 (compression pending / disabled)
//
// A session may write several such sets (after a log_dir change or a
// manager restart); reading concatenates all parts in order.

import (
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type logSet struct {
	dir, base string
	nextSeq   int
}

type sessionLog struct {
	sets   []*logSet
	cur    *logSet
	f      *os.File
	path   string
	size   int64
	opened time.Time

	idx    *os.File // time index of the active file (see logindex.go)
	idxT   time.Time
	idxOff int64
}

var logNameRe = regexp.MustCompile(`^(\d{8}-\d{6}_s\d+_[A-Za-z0-9_-]*)(?:\.(\d+))?\.log(\.gz)?$`)

func logHostName(s string) string {
	return strings.ReplaceAll(safeName(s), ".", "-")
}

// logWriteLocked appends output to the session log (s.mu held).
func (s *Session) logWriteLocked(d []byte) {
	cfg := s.mgr.conf()
	if !cfg.LogEnabled {
		if s.log.f != nil {
			s.logRotateLocked()
		}
		return
	}
	if s.log.f != nil {
		limit := int64(cfg.LogRotateMB) << 20
		now := time.Now()
		switch {
		case limit > 0 && s.log.size > 0 && s.log.size+int64(len(d)) > limit:
			s.logRotateLocked()
		case cfg.LogRotateDaily && !sameDay(s.log.opened, now):
			s.logRotateLocked()
		case s.log.cur != nil && !samePath(s.log.cur.dir, cfg.LogDir):
			s.logRotateLocked()
		case cfg.LogSessionMaxMB > 0 && s.log.size >= int64(cfg.LogSessionMaxMB)<<19:
			// the active file may not grow beyond half the session cap
			s.logRotateLocked()
		}
	}
	if s.log.f == nil && !s.logOpenLocked(cfg) {
		return
	}
	s.logIdxLocked()
	n, _ := s.log.f.Write(d)
	s.log.size += int64(n)
}

func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

func samePath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

func (s *Session) logOpenLocked(cfg *Config) bool {
	if s.log.cur == nil || !samePath(s.log.cur.dir, cfg.LogDir) {
		os.MkdirAll(cfg.LogDir, 0o700)
		base := fmt.Sprintf("%s_%s_%s", time.Now().Format("20060102-150405"), s.ID, logHostName(s.Host))
		set := &logSet{dir: cfg.LogDir, base: base, nextSeq: 1}
		s.log.sets = append(s.log.sets, set)
		s.log.cur = set
	}
	set := s.log.cur
	path := filepath.Join(set.dir, set.base+".log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		s.mgr.logf("log open %s: %v", path, err)
		return false
	}
	st, _ := f.Stat()
	s.log.f, s.log.path, s.log.opened = f, path, time.Now()
	s.log.size = 0
	if st != nil {
		s.log.size = st.Size()
	}
	s.log.idx, _ = os.OpenFile(path+".idx", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	s.log.idxT, s.log.idxOff = time.Time{}, 0
	return true
}

// logRotateLocked closes the active file and turns it into the next
// numbered part (compressed in the background if enabled). The next
// write opens a fresh active file.
func (s *Session) logRotateLocked() {
	if s.log.f == nil {
		return
	}
	s.log.f.Close()
	s.log.f = nil
	if s.log.idx != nil {
		s.log.idx.Close()
		s.log.idx = nil
	}
	path, set, size := s.log.path, s.log.cur, s.log.size
	s.log.size = 0
	if size == 0 {
		os.Remove(path)
		os.Remove(path + ".idx")
		return
	}
	part := filepath.Join(set.dir, fmt.Sprintf("%s.%03d.log", set.base, set.nextSeq))
	set.nextSeq++
	if err := os.Rename(path, part); err != nil {
		s.mgr.logf("log rotate %s: %v", path, err)
		return
	}
	os.Rename(path+".idx", part+".idx")
	cfg := s.mgr.conf()
	keep := cfg.LogKeepFiles
	compress := cfg.LogCompress
	capBytes := int64(cfg.LogSessionMaxMB) << 20
	dir, base := set.dir, set.base
	sets := s.logSetRefsLocked()
	active := filepath.Join(dir, base+".log")
	id := s.ID
	go func() {
		if compress {
			gzipFile(part)
		}
		s.mgr.lx.poke()
		if keep > 0 {
			enforceKeep(dir, base, keep)
		}
		if n := enforceSessionCap(sets, active, capBytes); n > 0 {
			s.mgr.logf("session %s: log over %d MB, removed %d old part(s)", id, capBytes>>20, n)
		}
		s.mgr.logCleanupSoon()
	}()
}

// logPartsLocked lists the session's log files in write order.
func (s *Session) logPartsLocked() []string {
	var out []string
	for _, set := range s.log.sets {
		out = append(out, setParts(set.dir, set.base)...)
		if active := filepath.Join(set.dir, set.base+".log"); fileExists(active) {
			out = append(out, active)
		}
	}
	return out
}

func (s *Session) LogParts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.logPartsLocked()
}

// setParts returns the rotated parts of one set ordered by sequence:
// loose files and those merged into the monthly zips (logzip.go).
func setParts(dir, base string) []string {
	return mergeZipped(dir, base, looseParts(dir, base))
}

// mergeZipped adds a set's zipped parts to its loose ones, by sequence.
func mergeZipped(dir, base string, loose []string) []string {
	zipped := zippedParts(dir, base)
	if len(zipped) == 0 {
		return loose
	}
	bySeq := map[int]string{}
	for _, z := range zipped {
		bySeq[z.seq] = z.path
	}
	for _, p := range loose { // a loose copy wins (mid-merge)
		if m := logNameRe.FindStringSubmatch(filepath.Base(p)); m != nil {
			n, _ := strconv.Atoi(m[2])
			bySeq[n] = p
		}
	}
	seqs := make([]int, 0, len(bySeq))
	for n := range bySeq {
		seqs = append(seqs, n)
	}
	sort.Ints(seqs)
	out := make([]string, 0, len(seqs))
	for _, n := range seqs {
		out = append(out, bySeq[n])
	}
	return out
}

// looseParts returns the rotated parts of one set that are loose files,
// ordered by sequence, preferring the .gz when both exist
// (mid-compression).
func looseParts(dir, base string) []string {
	ents, _ := os.ReadDir(dir)
	return loosePartsIn(ents, dir, base)
}

func loosePartsIn(ents []os.DirEntry, dir, base string) []string {
	bySeq := map[int]string{}
	for _, e := range ents {
		m := logNameRe.FindStringSubmatch(e.Name())
		if m == nil || m[1] != base || m[2] == "" {
			continue
		}
		n, _ := strconv.Atoi(m[2])
		if prev, ok := bySeq[n]; ok && strings.HasSuffix(prev, ".gz") {
			continue
		}
		bySeq[n] = filepath.Join(dir, e.Name())
	}
	seqs := make([]int, 0, len(bySeq))
	for n := range bySeq {
		seqs = append(seqs, n)
	}
	sort.Ints(seqs)
	out := make([]string, 0, len(seqs))
	for _, n := range seqs {
		out = append(out, bySeq[n])
	}
	return out
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// WriteLog streams the whole session log (all parts, decompressed).
func (s *Session) WriteLog(w io.Writer) error {
	return s.WriteLogRange(w, time.Time{}, time.Time{})
}

// WriteLogRange writes what was logged within [from, to] (zero = open).
func (s *Session) WriteLogRange(w io.Writer, from, to time.Time) error {
	s.mu.Lock()
	if s.log.f != nil {
		s.log.f.Sync()
	}
	parts := s.logPartsLocked()
	s.mu.Unlock()
	if len(parts) == 0 {
		return os.ErrNotExist
	}
	return writeParts(w, parts, from, to)
}

func (s *Session) ReadLog() ([]byte, error) {
	var b strings.Builder
	if err := s.WriteLog(&b); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}

func copyLogFile(w io.Writer, p string) error {
	r, err := openPart(p)
	if err != nil {
		return err
	}
	defer r.Close()
	_, err = io.Copy(w, r)
	return err
}

var gzipSem = make(chan struct{}, 2)

// gzipFile compresses path to path.gz (keeping the modification time)
// and removes the original.
func gzipFile(path string) error {
	gzipSem <- struct{}{}
	defer func() { <-gzipSem }()
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	tmp := path + ".gz.tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		in.Close()
		return err
	}
	gz, _ := gzip.NewWriterLevel(out, gzip.BestCompression)
	gz.Name = filepath.Base(path)
	gz.ModTime = st.ModTime()
	_, err = io.Copy(gz, in)
	in.Close()
	if err == nil {
		err = gz.Close()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path+".gz"); err != nil {
		os.Remove(tmp)
		return err
	}
	os.Chtimes(path+".gz", st.ModTime(), st.ModTime())
	return os.Remove(path)
}

// enforceKeep deletes the oldest loose rotated parts of a set beyond
// keep (merged ones are kept for good).
func enforceKeep(dir, base string, keep int) {
	parts := looseParts(dir, base)
	for len(parts) > keep {
		removePart(parts[0])
		parts = parts[1:]
	}
}

// ---------------------------------------------------------------------
// Manager-wide maintenance

func (m *Manager) activeLogPaths() map[string]bool {
	out := map[string]bool{}
	for _, s := range m.allSessions() {
		s.mu.Lock()
		if s.log.f != nil {
			out[strings.ToLower(filepath.Clean(s.log.path))] = true
		}
		s.mu.Unlock()
	}
	return out
}

// compressLeftovers turns active files left behind by a previous
// manager run into compressed parts. Called before any PuTTY registers.
func (m *Manager) compressLeftovers() {
	cfg := m.conf()
	ents, err := os.ReadDir(cfg.LogDir)
	if err != nil {
		return
	}
	for _, e := range ents {
		mm := logNameRe.FindStringSubmatch(e.Name())
		if mm == nil || mm[2] != "" || mm[3] != "" {
			continue
		}
		path := filepath.Join(cfg.LogDir, e.Name())
		if st, err := e.Info(); err == nil && st.Size() == 0 {
			os.Remove(path)
			continue
		}
		next := 1
		if parts := setParts(cfg.LogDir, mm[1]); len(parts) > 0 {
			if pm := logNameRe.FindStringSubmatch(filepath.Base(parts[len(parts)-1])); pm != nil {
				n, _ := strconv.Atoi(pm[2])
				next = n + 1
			}
		}
		part := filepath.Join(cfg.LogDir, fmt.Sprintf("%s.%03d.log", mm[1], next))
		if os.Rename(path, part) == nil {
			os.Rename(path+".idx", part+".idx")
			if cfg.LogCompress {
				go gzipFile(part)
			}
		}
	}
	// Uncompressed parts whose compression was interrupted.
	if cfg.LogCompress {
		for _, e := range ents {
			mm := logNameRe.FindStringSubmatch(e.Name())
			if mm != nil && mm[2] != "" && mm[3] == "" {
				go gzipFile(filepath.Join(cfg.LogDir, e.Name()))
			}
		}
	}
}

var cleanupMu sync.Mutex
var cleanupTimer *time.Timer

func (m *Manager) logCleanupSoon() {
	cleanupMu.Lock()
	defer cleanupMu.Unlock()
	if cleanupTimer == nil {
		cleanupTimer = time.AfterFunc(5*time.Second, func() {
			cleanupMu.Lock()
			cleanupTimer = nil
			cleanupMu.Unlock()
			m.logCleanup()
		})
	}
}

type logFileInfo struct {
	path string
	size int64
	mod  time.Time
}

// logCleanup removes time index files whose log part is gone. Logs
// themselves are never deleted by age or total size: finished ones are
// merged into the monthly zips (logzip.go) and kept.
func (m *Manager) logCleanup() {
	cfg := m.conf()
	ents, err := os.ReadDir(cfg.LogDir)
	if err != nil {
		return
	}
	for _, e := range ents {
		n := e.Name()
		if !strings.HasSuffix(n, ".idx") {
			continue
		}
		base := filepath.Join(cfg.LogDir, strings.TrimSuffix(n, ".idx"))
		if !fileExists(base) && !fileExists(base+".gz") && !fileExists(base+".gz.tmp") {
			if st, err := e.Info(); err == nil && time.Since(st.ModTime()) > time.Hour {
				os.Remove(base + ".idx")
			}
		}
	}
}

// logJanitor runs daily rotation for idle sessions and periodic cleanup.
func (m *Manager) logJanitor() {
	m.compressLeftovers()
	m.logCleanup()
	go func() {
		time.Sleep(time.Minute) // let leftovers be compressed first
		m.mergeOldLogs(m.conf().LogDir)
	}()
	tick := time.NewTicker(time.Minute)
	n := 0
	for range tick.C {
		cfg := m.conf()
		if cfg.LogRotateDaily {
			now := time.Now()
			for _, s := range m.allSessions() {
				s.mu.Lock()
				if s.log.f != nil && !sameDay(s.log.opened, now) {
					s.logRotateLocked()
				}
				s.mu.Unlock()
			}
		}
		if n++; n%60 == 0 {
			m.logCleanup()
			if m.mergeOldLogs(cfg.LogDir) > 0 {
				m.lx.poke()
			}
		}
	}
}

// LogStats summarises the log directory (for the settings page).
func (m *Manager) LogStats() map[string]any {
	cfg := m.conf()
	ents, _ := os.ReadDir(cfg.LogDir)
	var total int64
	files, gz := 0, 0
	for _, e := range ents {
		mm := logNameRe.FindStringSubmatch(e.Name())
		if e.IsDir() || mm == nil {
			continue
		}
		if st, err := e.Info(); err == nil {
			total += st.Size()
			files++
			if mm[3] != "" {
				gz++
			}
		}
	}
	zips, zbytes := zipStats(cfg.LogDir)
	return map[string]any{"dir": cfg.LogDir, "files": files, "compressed": gz, "bytes": total,
		"archives": zips, "archive_bytes": zbytes, "index": m.lx.stats()}
}
