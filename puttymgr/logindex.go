package main

// Log time index, per-session size cap and fast log search.
//
// Time index: next to every log part there is a small text file
// "<part>.idx" (for "x.001.log.gz" it is "x.001.log.idx") with lines
// "<unix ms> <byte offset>", written every 10 s or 64 KB of output.
// It maps times to positions so a log can be read for a time range and
// search hits get a timestamp (precision: one index step).

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	idxEvery      = 10 * time.Second
	idxEveryBytes = 64 << 10
)

type idxEntry struct {
	t   time.Time
	off int64
}

// idxFor returns the index file of a log part (compressed or not).
func idxFor(part string) string { return strings.TrimSuffix(part, ".gz") + ".idx" }

func removePart(p string) error {
	if _, _, ok := splitZipPart(p); ok {
		return errors.New("part is in a monthly zip")
	}
	err := os.Remove(p)
	os.Remove(idxFor(p))
	return err
}

func readIdx(part string) []idxEntry {
	f, err := idxReader(part)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []idxEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		a, b, ok := strings.Cut(sc.Text(), " ")
		if !ok {
			continue
		}
		ms, err1 := strconv.ParseInt(a, 10, 64)
		off, err2 := strconv.ParseInt(b, 10, 64)
		if err1 == nil && err2 == nil {
			out = append(out, idxEntry{time.UnixMilli(ms), off})
		}
	}
	return out
}

// timeAt returns when the byte at off was written (nil if unknown).
func timeAt(idx []idxEntry, off int64) *time.Time {
	if len(idx) == 0 {
		return nil
	}
	i := sort.Search(len(idx), func(i int) bool { return idx[i].off > off }) - 1
	if i < 0 {
		i = 0
	}
	t := idx[i].t
	return &t
}

// logIdxLocked records the time of the output about to be written.
func (s *Session) logIdxLocked() {
	if s.log.idx == nil {
		return
	}
	now := time.Now()
	if s.log.idxT.IsZero() || now.Sub(s.log.idxT) >= idxEvery || s.log.size-s.log.idxOff >= idxEveryBytes {
		fmt.Fprintf(s.log.idx, "%d %d\n", now.UnixMilli(), s.log.size)
		s.log.idxT, s.log.idxOff = now, s.log.size
	}
}

func readPart(p string) ([]byte, error) {
	var b bytes.Buffer
	err := copyLogFile(&b, p)
	return b.Bytes(), err
}

// sliceByTime keeps the parts of data written within [from, to]
// (zero = open end). end is when the part was last written.
func sliceByTime(data []byte, idx []idxEntry, end, from, to time.Time) []byte {
	if len(idx) == 0 {
		return data // no index (old log): cannot narrow it down
	}
	var out []byte
	for i, e := range idx {
		segEnd, offEnd := end, int64(len(data))
		if i+1 < len(idx) {
			segEnd, offEnd = idx[i+1].t, idx[i+1].off
		}
		start := e.off
		if i == 0 {
			start = 0
		}
		if (!from.IsZero() && segEnd.Before(from)) || (!to.IsZero() && e.t.After(to)) {
			continue
		}
		if start < 0 || offEnd > int64(len(data)) || start > offEnd {
			continue
		}
		out = append(out, data[start:offEnd]...)
	}
	return out
}

// writeParts writes the given log parts (decompressed), optionally only
// what was written within [from, to].
func writeParts(w io.Writer, parts []string, from, to time.Time) error {
	if from.IsZero() && to.IsZero() {
		for _, p := range parts {
			if err := copyLogFile(w, p); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		return nil
	}
	for _, p := range parts {
		_, mod, err := partStat(p)
		if err != nil {
			continue
		}
		idx := readIdx(p)
		if len(idx) > 0 && ((!to.IsZero() && idx[0].t.After(to)) || (!from.IsZero() && mod.Before(from))) {
			continue
		}
		data, err := readPart(p)
		if err != nil {
			continue
		}
		if _, err := w.Write(sliceByTime(data, idx, mod, from, to)); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------
// Per-session size cap

// enforceSessionCap deletes a session's oldest rotated parts (keeping
// its very first part, which holds the login and context) until the
// session's logs on disk fit in capBytes.
func enforceSessionCap(sets []logSetRef, active string, capBytes int64) int {
	if capBytes <= 0 {
		return 0
	}
	var parts []string
	for _, r := range sets {
		parts = append(parts, looseParts(r.Dir, r.Base)...)
	}
	sizes := make([]int64, len(parts))
	var total int64
	for i, p := range parts {
		if st, err := os.Stat(p); err == nil {
			sizes[i] = st.Size()
			total += st.Size()
		}
	}
	if st, err := os.Stat(active); err == nil {
		total += st.Size()
	}
	removed := 0
	for i := 1; i < len(parts) && total > capBytes; i++ {
		if removePart(parts[i]) == nil {
			total -= sizes[i]
			removed++
		}
	}
	return removed
}

func (s *Session) logSetRefsLocked() []logSetRef {
	out := make([]logSetRef, 0, len(s.log.sets))
	for _, set := range s.log.sets {
		out = append(out, logSetRef{Dir: set.dir, Base: set.base})
	}
	return out
}

// ---------------------------------------------------------------------
// Fast search

// asciiLower lowercases A-Z only, keeping byte offsets aligned.
func asciiLower(b []byte) []byte {
	out := make([]byte, len(b))
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		out[i] = c
	}
	return out
}

type partHits struct {
	matches []ArchiveMatch
	count   int
	bytes   int64
}

// scanPart finds lines containing q (ASCII case-insensitive). The raw
// bytes are searched first; only hit lines are cleaned of escape codes
// and checked again, so most of the log is never cleaned.
func scanPart(path string, ql []byte, from, to time.Time, maxMatches int) partHits {
	var h partHits
	data, err := readPart(path)
	if err != nil {
		return h
	}
	h.bytes = int64(len(data))
	low := asciiLower(data)
	if !bytes.Contains(low, ql) {
		return h
	}
	idx := readIdx(path)
	qs := string(ql)
	for pos := 0; pos < len(low); {
		i := bytes.Index(low[pos:], ql)
		if i < 0 {
			break
		}
		i += pos
		ls := bytes.LastIndexByte(data[:i], '\n') + 1
		le := bytes.IndexByte(data[i:], '\n')
		if le < 0 {
			le = len(data)
		} else {
			le += i
		}
		pos = le + 1
		line := strings.TrimSpace(CleanText(data[ls:le]))
		if !strings.Contains(string(asciiLower([]byte(line))), qs) {
			continue // the hit was overwritten (CR) or inside an escape code
		}
		t := timeAt(idx, int64(i))
		if t != nil && ((!from.IsZero() && t.Before(from)) || (!to.IsZero() && t.After(to))) {
			continue
		}
		h.count++
		if len(h.matches) < maxMatches {
			if len(line) > 200 {
				line = line[:200] + "..."
			}
			h.matches = append(h.matches, ArchiveMatch{Line: line, Time: t})
		}
	}
	return h
}

type scanJob struct {
	session int // index into the candidate list
	part    int // order within the session
	path    string
}

// searchLogs scans the parts of the candidate sessions in parallel and
// returns per-session hits (in part order). It stops taking new parts at
// the deadline.
func searchLogs(parts [][]string, q string, from, to time.Time, deadline time.Time) (hits [][]partHits, scanned int64, partial bool) {
	ql := asciiLower([]byte(q))
	hits = make([][]partHits, len(parts))
	var jobs []scanJob
	for si, ps := range parts {
		hits[si] = make([]partHits, len(ps))
		for pi, p := range ps {
			jobs = append(jobs, scanJob{si, pi, p})
		}
	}
	workers := runtime.NumCPU()
	if workers > 8 {
		workers = 8
	}
	ch := make(chan scanJob)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range ch {
				h := scanPart(j.path, ql, from, to, 5)
				hits[j.session][j.part] = h
				mu.Lock()
				scanned += h.bytes
				mu.Unlock()
			}
		}()
	}
	for _, j := range jobs {
		if time.Now().After(deadline) {
			partial = true
			break
		}
		ch <- j
	}
	close(ch)
	wg.Wait()
	return hits, scanned, partial
}

// dirCache holds log folder listings for the duration of one request.
type dirCache map[string][]os.DirEntry

func (c dirCache) list(dir string) []os.DirEntry {
	k := strings.ToLower(filepath.Clean(dir))
	if e, ok := c[k]; ok {
		return e
	}
	e, _ := os.ReadDir(dir)
	c[k] = e
	return e
}

// partsOfCached is partsOf reading each folder once (via c).
func partsOfCached(sets []logSetRef, c dirCache) []string {
	var out []string
	for _, r := range sets {
		ents := c.list(r.Dir)
		out = append(out, mergeZipped(r.Dir, r.Base, loosePartsIn(ents, r.Dir, r.Base))...)
		active := r.Base + ".log"
		for _, e := range ents {
			if e.Name() == active {
				out = append(out, filepath.Join(r.Dir, active))
				break
			}
		}
	}
	return out
}

// partsForSearch: rotated parts plus the active file of every set.
func partsOf(sets []logSetRef) []string {
	var out []string
	for _, r := range sets {
		out = append(out, setParts(r.Dir, r.Base)...)
		if p := filepath.Join(r.Dir, r.Base+".log"); fileExists(p) {
			out = append(out, p)
		}
	}
	return out
}
