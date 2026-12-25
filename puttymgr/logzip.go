package main

// Monthly log archives.
//
// Finished log parts (rotated files, .log or .log.gz, with their time
// index .idx) of past months are merged into one zip per month and log
// directory: <log dir>\archive\logs-YYYY-MM.zip, entries named like the
// files were. Nothing is deleted any more; the zips are kept forever.
//
// A part inside a zip is addressed as "<zip path>|<entry name>" ("|"
// cannot occur in Windows file names). Everything that reads parts
// (viewing, downloading, searching, indexing) goes through openPart /
// partStat / readIdx, which handle both kinds.

import (
	"archive/zip"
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

const zipSep = "|"

var zipNameRe = regexp.MustCompile(`^logs-(\d{4})-(\d{2})\.zip$`)

// zipMu: readers hold it shared while a zip is open; merging and
// deleting hold it exclusively only to swap the finished file in.
var zipMu sync.RWMutex

func zipDir(logDir string) string { return filepath.Join(logDir, "archive") }

func splitZipPart(p string) (zipPath, entry string, ok bool) {
	return strings.Cut(p, zipSep)
}

// partKey names a part independently of where it is (loose or zipped)
// and of compression: "<base>.<seq>.log".
func partKey(p string) string {
	if _, e, ok := splitZipPart(p); ok {
		p = e
	}
	return strings.TrimSuffix(filepath.Base(p), ".gz")
}

// ---------------------------------------------------------------------
// Catalogue of zipped parts, per log directory

type zipPartRef struct {
	seq  int
	path string // zip|entry
}

type zipCatalog struct {
	scanned time.Time
	sig     string                  // zip names, sizes and times
	byBase  map[string][]zipPartRef // set base -> parts
	entries map[string]*zip.File    // not kept open; only for sizes/times
}

var (
	zipCatMu sync.Mutex
	zipCats  = map[string]*zipCatalog{}
)

func zipDirSig(dir string) (string, []string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return "", nil
	}
	var b strings.Builder
	var zips []string
	for _, e := range ents {
		if e.IsDir() || !zipNameRe.MatchString(e.Name()) {
			continue
		}
		if st, err := e.Info(); err == nil {
			fmt.Fprintf(&b, "%s %d %d;", e.Name(), st.Size(), st.ModTime().UnixNano())
			zips = append(zips, filepath.Join(dir, e.Name()))
		}
	}
	return b.String(), zips
}

// catalog returns the zipped parts of a log directory, re-reading the
// zips' directories when they changed (checked at most every 2 s).
func catalog(logDir string) *zipCatalog {
	key := strings.ToLower(filepath.Clean(logDir))
	zipCatMu.Lock()
	defer zipCatMu.Unlock()
	c := zipCats[key]
	if c != nil && time.Since(c.scanned) < 2*time.Second {
		return c
	}
	sig, zips := zipDirSig(zipDir(logDir))
	if c != nil && c.sig == sig {
		c.scanned = time.Now()
		return c
	}
	c = &zipCatalog{scanned: time.Now(), sig: sig, byBase: map[string][]zipPartRef{}, entries: map[string]*zip.File{}}
	zipMu.RLock()
	for _, z := range zips {
		r, err := zip.OpenReader(z)
		if err != nil {
			continue
		}
		for _, f := range r.File {
			p := z + zipSep + f.Name
			c.entries[p] = f
			m := logNameRe.FindStringSubmatch(f.Name)
			if m == nil || m[2] == "" {
				continue
			}
			n, _ := strconv.Atoi(m[2])
			c.byBase[m[1]] = append(c.byBase[m[1]], zipPartRef{n, p})
		}
		r.Close()
	}
	zipMu.RUnlock()
	zipCats[key] = c
	return c
}

func forgetCatalog(logDir string) {
	zipCatMu.Lock()
	delete(zipCats, strings.ToLower(filepath.Clean(logDir)))
	zipCatMu.Unlock()
}

// ---------------------------------------------------------------------
// Reading parts

type multiCloser struct {
	io.Reader
	closers []io.Closer
	unlock  func()
}

func (m *multiCloser) Close() error {
	for i := len(m.closers) - 1; i >= 0; i-- {
		m.closers[i].Close()
	}
	if m.unlock != nil {
		m.unlock()
	}
	return nil
}

// openPart returns the decompressed contents of a part (loose or zipped).
func openPart(p string) (io.ReadCloser, error) {
	zp, entry, inZip := splitZipPart(p)
	mc := &multiCloser{}
	if inZip {
		zipMu.RLock()
		mc.unlock = zipMu.RUnlock
		zr, err := zip.OpenReader(zp)
		if err != nil {
			mc.Close()
			return nil, err
		}
		mc.closers = append(mc.closers, zr)
		var f *zip.File
		for _, x := range zr.File {
			if x.Name == entry {
				f = x
				break
			}
		}
		if f == nil {
			mc.Close()
			return nil, os.ErrNotExist
		}
		rc, err := f.Open()
		if err != nil {
			mc.Close()
			return nil, err
		}
		mc.closers = append(mc.closers, rc)
		mc.Reader = rc
	} else {
		f, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		mc.closers = append(mc.closers, f)
		mc.Reader = f
	}
	if strings.HasSuffix(p, ".gz") {
		gz, err := gzip.NewReader(mc.Reader)
		if err != nil {
			mc.Close()
			return nil, err
		}
		mc.closers = append(mc.closers, gz)
		mc.Reader = gz
	}
	return mc, nil
}

// partStat: size on disk (compressed) and when the part was last written.
func partStat(p string) (int64, time.Time, error) {
	zp, _, inZip := splitZipPart(p)
	if !inZip {
		st, err := os.Stat(p)
		if err != nil {
			return 0, time.Time{}, err
		}
		return st.Size(), st.ModTime(), nil
	}
	f := catalog(filepath.Dir(filepath.Dir(zp))).entries[p]
	if f == nil {
		return 0, time.Time{}, os.ErrNotExist
	}
	return int64(f.CompressedSize64), f.Modified, nil
}

// idxReader opens the time index of a part.
func idxReader(part string) (io.ReadCloser, error) {
	if zp, entry, ok := splitZipPart(part); ok {
		return openPart(zp + zipSep + idxFor(entry))
	}
	return os.Open(idxFor(part))
}

// zippedParts lists the parts of a set that are in zips, by sequence.
func zippedParts(dir, base string) []zipPartRef {
	refs := append([]zipPartRef(nil), catalog(dir).byBase[base]...)
	sort.Slice(refs, func(i, j int) bool { return refs[i].seq < refs[j].seq })
	return refs
}

// ---------------------------------------------------------------------
// Merging

func monthStart(t time.Time) time.Time {
	y, m, _ := t.Date()
	return time.Date(y, m, 1, 0, 0, 0, 0, t.Location())
}

// mergeOldLogs moves finished parts of past months in logDir into the
// monthly zips. Returns the number of parts moved.
func (m *Manager) mergeOldLogs(logDir string) int {
	cfg := m.conf()
	ents, err := os.ReadDir(logDir)
	if err != nil {
		return 0
	}
	names := map[string]bool{}
	for _, e := range ents {
		names[e.Name()] = true
	}
	active := m.activeLogPaths()
	cut := monthStart(time.Now())
	byMonth := map[string][]string{} // "2026-12" -> part file names
	for _, e := range ents {
		mm := logNameRe.FindStringSubmatch(e.Name())
		if e.IsDir() || mm == nil || mm[2] == "" {
			continue // only rotated parts; active files are not finished
		}
		p := filepath.Join(logDir, e.Name())
		if active[strings.ToLower(filepath.Clean(p))] {
			continue
		}
		if mm[3] == "" && (cfg.LogCompress || names[e.Name()+".gz"] || names[e.Name()+".gz.tmp"]) {
			continue // about to be compressed: take the .gz later
		}
		st, err := e.Info()
		if err != nil || !st.ModTime().Before(cut) {
			continue
		}
		mon := st.ModTime().Format("2006-01")
		byMonth[mon] = append(byMonth[mon], e.Name())
	}
	moved := 0
	for mon, parts := range byMonth {
		n, err := mergeIntoZip(logDir, mon, parts)
		if err != nil {
			m.logf("log archive %s: %v", mon, err)
		}
		moved += n
	}
	if moved > 0 {
		forgetCatalog(logDir)
		m.logf("log archive: merged %d finished log file(s) into monthly zips", moved)
	}
	return moved
}

// mergeIntoZip adds the parts (file names in logDir, plus their .idx) to
// logs-<mon>.zip by writing a new zip next to it and swapping it in,
// then removes the loose files.
func mergeIntoZip(logDir, mon string, parts []string) (int, error) {
	zd := zipDir(logDir)
	if err := os.MkdirAll(zd, 0o700); err != nil {
		return 0, err
	}
	zpath := filepath.Join(zd, "logs-"+mon+".zip")
	tmp := zpath + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	fail := func(err error) (int, error) {
		out.Close()
		os.Remove(tmp)
		return 0, err
	}
	zw := zip.NewWriter(out)
	have := map[string]bool{}
	zipMu.RLock()
	if zr, err := zip.OpenReader(zpath); err == nil {
		for _, f := range zr.File {
			have[f.Name] = true
			w, err := zw.CreateRaw(&f.FileHeader)
			if err == nil {
				var r io.Reader
				if r, err = f.OpenRaw(); err == nil {
					_, err = io.Copy(w, r)
				}
			}
			if err != nil {
				zr.Close()
				zipMu.RUnlock()
				return fail(err)
			}
		}
		zr.Close()
	} else if !os.IsNotExist(err) {
		zipMu.RUnlock()
		return fail(err)
	}
	zipMu.RUnlock()

	var added []string
	for _, name := range parts {
		if have[name] {
			continue // already archived (should not happen): keep the loose file
		}
		files := []string{name}
		if idx := idxFor(name); fileExists(filepath.Join(logDir, idx)) && !have[idx] {
			files = append(files, idx)
		}
		for _, fn := range files {
			if err := addFileToZip(zw, filepath.Join(logDir, fn), fn); err != nil {
				return fail(err)
			}
		}
		added = append(added, files...)
	}
	if len(added) == 0 {
		return fail(nil)
	}
	if err := zw.Close(); err != nil {
		return fail(err)
	}
	if err := out.Sync(); err != nil {
		return fail(err)
	}
	out.Close()
	// Check what was written before anything is removed.
	if zr, err := zip.OpenReader(tmp); err != nil {
		os.Remove(tmp)
		return 0, err
	} else {
		n := len(zr.File)
		zr.Close()
		if n != len(have)+len(added) {
			os.Remove(tmp)
			return 0, fmt.Errorf("new zip has %d entries, expected %d", n, len(have)+len(added))
		}
	}
	zipMu.Lock()
	err = os.Rename(tmp, zpath)
	zipMu.Unlock()
	if err != nil {
		os.Remove(tmp)
		return 0, err
	}
	n := 0
	for _, fn := range added {
		os.Remove(filepath.Join(logDir, fn))
		if !strings.HasSuffix(fn, ".idx") {
			n++
		}
	}
	return n, nil
}

func addFileToZip(zw *zip.Writer, path, name string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	h, err := zip.FileInfoHeader(st)
	if err != nil {
		return err
	}
	h.Name = name
	h.Method = zip.Deflate
	if strings.HasSuffix(name, ".gz") {
		h.Method = zip.Store // already compressed
	}
	w, err := zw.CreateHeader(h)
	if err != nil {
		return err
	}
	_, err = io.Copy(w, f)
	return err
}

// removeZipped deletes parts (zip|entry paths, with their .idx) from
// their zips. Returns how many parts were removed.
func removeZipped(paths []string) int {
	byZip := map[string]map[string]bool{}
	for _, p := range paths {
		zp, entry, ok := splitZipPart(p)
		if !ok {
			continue
		}
		if byZip[zp] == nil {
			byZip[zp] = map[string]bool{}
		}
		byZip[zp][entry] = true
		byZip[zp][idxFor(entry)] = true
	}
	removed := 0
	for zp, drop := range byZip {
		n, err := rewriteZipWithout(zp, drop)
		if err == nil {
			removed += n
			forgetCatalog(filepath.Dir(filepath.Dir(zp)))
		}
	}
	return removed
}

func rewriteZipWithout(zpath string, drop map[string]bool) (int, error) {
	tmp := zpath + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	zw := zip.NewWriter(out)
	kept, removed := 0, 0
	zipMu.RLock()
	zr, err := zip.OpenReader(zpath)
	if err == nil {
		for _, f := range zr.File {
			if drop[f.Name] {
				if !strings.HasSuffix(f.Name, ".idx") {
					removed++
				}
				continue
			}
			w, e := zw.CreateRaw(&f.FileHeader)
			if e == nil {
				var r io.Reader
				if r, e = f.OpenRaw(); e == nil {
					_, e = io.Copy(w, r)
				}
			}
			if e != nil {
				err = e
				break
			}
			kept++
		}
		zr.Close()
	}
	zipMu.RUnlock()
	if err == nil {
		err = zw.Close()
	}
	out.Close()
	if err != nil {
		os.Remove(tmp)
		return 0, err
	}
	zipMu.Lock()
	if kept == 0 {
		os.Remove(tmp)
		err = os.Remove(zpath)
	} else {
		err = os.Rename(tmp, zpath)
	}
	zipMu.Unlock()
	if err != nil {
		os.Remove(tmp)
		return 0, err
	}
	return removed, nil
}

// zipStats: number and total size of the monthly zips in logDir.
func zipStats(logDir string) (int, int64) {
	_, zips := zipDirSig(zipDir(logDir))
	var total int64
	for _, z := range zips {
		if st, err := os.Stat(z); err == nil {
			total += st.Size()
		}
	}
	return len(zips), total
}
