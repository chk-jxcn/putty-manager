package main

// Full-text index of the session logs (SQLite FTS5, trigram tokenizer:
// any piece of text of 3+ characters is found, case-insensitively).
//
// The databases hold the log lines only: <log dir>\index\logs-YYYY-MM.db
// (or logs-YYYY.db, setting log_index_period), each with
//   lines(text, session, ts)  cleaned, non-empty log lines, in blocks of
//                             consecutive lines (up to 4 KB) written in
//                             the same time-index step, so ts is as
//                             precise as for a single line
//   parts(key, session)       the log parts whose lines are in it
// A search finds the blocks with the index and counts the lines in them
// the way a scan of the log would.
// A part is indexed once it is finished (rotated or its session ended),
// in one transaction, into the database of the period it started in.
// The index is only an accelerator: the manager runs without it, and a
// search scans every part that is not (yet) indexed, so results are the
// same either way. Deleting the index files just makes it rebuild.

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

var (
	shardNameRe = regexp.MustCompile(`^logs-(\d{4})(?:-(\d{2}))?\.db$`)
	partSessRe  = regexp.MustCompile(`^\d{8}-\d{6}_(s\d+)_`)
	errNoLogIdx = errors.New("log index not available")
	ftsMaxLine  = 4000 // bytes kept of one line
	ftsMaxBlock = 4096 // bytes of lines per row
	ftsMinQuery = 3    // shorter searches scan the logs (no trigrams)
)

type ftsShard struct {
	name       string
	start, end time.Time
	db         *sql.DB
}

type logIndex struct {
	mu     sync.Mutex
	dir    string
	shards map[string]*ftsShard
	done   map[string]string // part key -> shard name
	broken string            // why the index is not used (empty = fine)
	kick   chan struct{}
}

func newLogIndex() *logIndex {
	return &logIndex{shards: map[string]*ftsShard{}, done: map[string]string{}, kick: make(chan struct{}, 1)}
}

func (x *logIndex) poke() {
	select {
	case x.kick <- struct{}{}:
	default:
	}
}

func shardPeriod(name string) (time.Time, time.Time, bool) {
	m := shardNameRe.FindStringSubmatch(name)
	if m == nil {
		return time.Time{}, time.Time{}, false
	}
	var y, mo int
	fmt.Sscan(m[1], &y)
	if m[2] == "" {
		s := time.Date(y, 1, 1, 0, 0, 0, 0, time.Local)
		return s, s.AddDate(1, 0, 0), true
	}
	fmt.Sscan(m[2], &mo)
	s := time.Date(y, time.Month(mo), 1, 0, 0, 0, 0, time.Local)
	return s, s.AddDate(0, 1, 0), true
}

func shardNameFor(t time.Time, period string) string {
	if period == "year" {
		return t.Format("logs-2006.db")
	}
	return t.Format("logs-2006-01.db")
}

func openShard(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+
		"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(10000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	for _, q := range []string{
		`CREATE VIRTUAL TABLE IF NOT EXISTS lines USING fts5(text, session UNINDEXED, ts UNINDEXED, tokenize='trigram')`,
		`CREATE TABLE IF NOT EXISTS parts(key TEXT PRIMARY KEY, session TEXT NOT NULL, lines INTEGER NOT NULL)`,
	} {
		if _, err := db.Exec(q); err != nil {
			db.Close()
			return nil, err
		}
	}
	return db, nil
}

// open (re)opens the databases in dir, loading which parts they hold.
// Called by the indexer; a failure leaves the index unused.
func (x *logIndex) open(dir string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.dir == dir && x.broken == "" {
		return
	}
	for _, s := range x.shards {
		s.db.Close()
	}
	x.shards, x.done, x.dir, x.broken = map[string]*ftsShard{}, map[string]string{}, dir, ""
	if err := os.MkdirAll(dir, 0o700); err != nil {
		x.broken = err.Error()
		return
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if _, _, ok := shardPeriod(e.Name()); ok {
			if err := x.openShardLocked(e.Name()); err != nil {
				x.broken = fmt.Sprintf("%s: %v", e.Name(), err)
				return
			}
		}
	}
}

func (x *logIndex) openShardLocked(name string) error {
	if x.shards[name] != nil {
		return nil
	}
	start, end, _ := shardPeriod(name)
	db, err := openShard(filepath.Join(x.dir, name))
	if err != nil {
		return err
	}
	rows, err := db.Query(`SELECT key FROM parts`)
	if err != nil {
		db.Close()
		return err
	}
	for rows.Next() {
		var k string
		if rows.Scan(&k) == nil {
			x.done[k] = name
		}
	}
	rows.Close()
	x.shards[name] = &ftsShard{name: name, start: start, end: end, db: db}
	return nil
}

func (x *logIndex) usable() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.dir != "" && x.broken == ""
}

func (x *logIndex) isDone(key string) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	_, ok := x.done[key]
	return ok
}

// ---------------------------------------------------------------------
// Indexing

// indexPart adds one finished part to the database of its start period.
func (x *logIndex) indexPart(p, period string) error {
	key := partKey(p)
	m := partSessRe.FindStringSubmatch(key)
	if m == nil {
		return fmt.Errorf("%s: no session id in the name", key)
	}
	session := m[1]
	idx := readIdx(p)
	_, mod, err := partStat(p)
	if err != nil {
		return err
	}
	start := mod
	if len(idx) > 0 {
		start = idx[0].t
	}
	name := shardNameFor(start, period)
	x.mu.Lock()
	if x.broken != "" {
		x.mu.Unlock()
		return errNoLogIdx
	}
	if _, ok := x.done[key]; ok {
		x.mu.Unlock()
		return nil
	}
	if err := x.openShardLocked(name); err != nil {
		x.broken = err.Error()
		x.mu.Unlock()
		return err
	}
	db := x.shards[name].db
	x.mu.Unlock()

	rc, err := openPart(p)
	if err != nil {
		return err
	}
	defer rc.Close()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ins, err := tx.Prepare(`INSERT INTO lines(text, session, ts) VALUES(?, ?, ?)`)
	if err != nil {
		return err
	}
	defer ins.Close()
	br := bufio.NewReaderSize(rc, 256<<10)
	var off int64
	n := 0
	var block strings.Builder
	blockTS := int64(-1)
	flush := func() error {
		if block.Len() == 0 {
			return nil
		}
		_, err := ins.Exec(block.String(), session, blockTS)
		block.Reset()
		return err
	}
	for {
		raw, rerr := br.ReadSlice('\n')
		if rerr == bufio.ErrBufferFull {
			// an enormous line: index it in pieces
		} else if rerr != nil && rerr != io.EOF {
			return rerr
		}
		lineOff := off
		off += int64(len(raw))
		if text := ftsLine(raw); text != "" {
			ts := mod.UnixMilli()
			if t := timeAt(idx, lineOff); t != nil {
				ts = t.UnixMilli()
			}
			if ts != blockTS || block.Len()+len(text) >= ftsMaxBlock {
				if err := flush(); err != nil {
					return err
				}
				blockTS = ts
			}
			if block.Len() > 0 {
				block.WriteByte('\n')
			}
			block.WriteString(text)
			n++
		}
		if rerr == io.EOF {
			break
		}
	}
	if err := flush(); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO parts(key, session, lines) VALUES(?, ?, ?)`, key, session, n); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	x.mu.Lock()
	x.done[key] = name
	x.mu.Unlock()
	return nil
}

// ftsLine cleans one raw log line (escape codes, CR overwrites) for the
// index; "" when nothing is left.
func ftsLine(raw []byte) string {
	s := strings.TrimSpace(CleanText(raw))
	if len(s) > ftsMaxLine {
		s = s[:ftsMaxLine]
		for !utf8.ValidString(s) && len(s) > 0 {
			s = s[:len(s)-1]
		}
	}
	return s
}

// finishedParts lists every finished part the manager knows about
// (archived and live sessions), newest first.
func (m *Manager) finishedParts() []string {
	var sets []logSetRef
	m.arch.mu.Lock()
	for _, a := range m.arch.entries {
		sets = append(sets, a.LogSets...)
	}
	m.arch.mu.Unlock()
	for _, s := range m.allSessions() {
		s.mu.Lock()
		sets = append(sets, s.logSetRefsLocked()...)
		s.mu.Unlock()
	}
	seen := map[string]bool{}
	var out []string
	for _, r := range sets {
		for _, p := range setParts(r.Dir, r.Base) {
			k := partKey(p)
			if !seen[k] {
				seen[k] = true
				out = append(out, p)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return partKey(out[i]) > partKey(out[j]) })
	return out
}

// logIndexer keeps the index up to date: at start (back-filling
// everything not yet indexed), after rotations, and every few minutes.
func (m *Manager) logIndexer() {
	x := m.lx
	lastErr := ""
	for {
		cfg := m.conf()
		x.open(filepath.Join(cfg.LogDir, "index"))
		if x.usable() {
			n, failed := 0, 0
			for _, p := range m.finishedParts() {
				if x.isDone(partKey(p)) {
					continue
				}
				if err := x.indexPart(p, cfg.LogIndexPeriod); err != nil {
					if errors.Is(err, errNoLogIdx) {
						break
					}
					if !os.IsNotExist(err) {
						failed++
						if e := err.Error(); e != lastErr {
							lastErr = e
							m.logf("log index: %s: %v", partKey(p), err)
						}
					}
					continue
				}
				n++
			}
			if n > 0 {
				m.logf("log index: added %d log file(s)", n)
				x.tidy()
			}
		} else if b := x.status(); b != lastErr {
			lastErr = b
			m.logf("log index not used (searches scan the logs): %s", b)
		}
		select {
		case <-x.kick:
			time.Sleep(2 * time.Second) // let a rotation's compression finish
		case <-time.After(5 * time.Minute):
		}
	}
}

// tidy folds the write-ahead logs into the databases and merges the
// index segments of databases whose period is over (they rarely change
// again), which keeps them compact.
func (x *logIndex) tidy() {
	x.mu.Lock()
	shards := make([]*ftsShard, 0, len(x.shards))
	for _, s := range x.shards {
		shards = append(shards, s)
	}
	x.mu.Unlock()
	now := time.Now()
	for _, s := range shards {
		if s.end.Before(now) {
			s.db.Exec(`INSERT INTO lines(lines) VALUES('optimize')`)
		}
		s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	}
}

func (x *logIndex) status() string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.broken
}

// ---------------------------------------------------------------------
// Searching

type ftsHits struct {
	count   int
	matches []ArchiveMatch
}

func (x *logIndex) shardsFor(from, to time.Time) []*ftsShard {
	x.mu.Lock()
	defer x.mu.Unlock()
	var out []*ftsShard
	for _, s := range x.shards {
		// A part's lines are in the database of the period it started
		// in, so a range can reach back one period.
		if !to.IsZero() && s.start.After(to) {
			continue
		}
		if !from.IsZero() && s.end.Before(from.AddDate(0, -1, 0)) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// ftsUsable: whether the index can answer a search for q (the trigram
// index needs at least 3 characters).
func ftsUsable(q string) bool { return utf8.RuneCountInString(q) >= ftsMinQuery }

func ftsCond(q string, from, to time.Time) (string, []any) {
	cond := `lines MATCH ?`
	args := []any{`"` + strings.ReplaceAll(q, `"`, `""`) + `"`}
	if !from.IsZero() {
		cond += ` AND ts >= ?`
		args = append(args, from.UnixMilli())
	}
	if !to.IsZero() {
		cond += ` AND ts <= ?`
		args = append(args, to.UnixMilli())
	}
	return cond, args
}

// blockLines returns the lines of a block containing ql (ASCII
// case-insensitive, like scanPart).
func blockLines(block string, ql []byte, max int, each func(line string)) int {
	n := 0
	for _, line := range strings.Split(block, "\n") {
		if bytes.Contains(asciiLower([]byte(line)), ql) {
			if n < max {
				each(line)
			}
			n++
		}
	}
	return n
}

// counts returns the number of indexed lines containing q per session.
func (x *logIndex) counts(ctx context.Context, q string, from, to time.Time) (map[string]int, error) {
	cond, args := ftsCond(q, from, to)
	ql := asciiLower([]byte(q))
	out := map[string]int{}
	for _, s := range x.shardsFor(from, to) {
		rows, err := s.db.QueryContext(ctx, `SELECT session, text FROM lines WHERE `+cond, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, text string
			if rows.Scan(&id, &text) == nil {
				out[id] += blockLines(text, ql, 0, nil)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	for id, n := range out {
		if n == 0 {
			delete(out, id)
		}
	}
	return out, nil
}

// lines returns the first max indexed lines of one session containing q.
func (x *logIndex) lines(ctx context.Context, session, q string, from, to time.Time, max int) ([]ArchiveMatch, error) {
	cond, args := ftsCond(q, from, to)
	args = append(args, session)
	ql := asciiLower([]byte(q))
	var out []ArchiveMatch
	for _, s := range x.shardsFor(from, to) {
		rows, err := s.db.QueryContext(ctx, `SELECT ts, text FROM lines WHERE `+cond+` AND session = ? ORDER BY ts`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() && len(out) < max {
			var ts int64
			var text string
			if rows.Scan(&ts, &text) != nil {
				continue
			}
			t := time.UnixMilli(ts)
			blockLines(text, ql, max-len(out), func(line string) {
				if len(line) > 200 {
					line = line[:200] + "..."
				}
				out = append(out, ArchiveMatch{Line: line, Time: &t})
			})
		}
		rows.Close()
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.Before(*out[j].Time) })
	if len(out) > max {
		out = out[:max]
	}
	return out, nil
}

// deleteSession removes a session's lines from every database.
func (x *logIndex) deleteSession(id string) {
	x.mu.Lock()
	shards := make([]*ftsShard, 0, len(x.shards))
	for _, s := range x.shards {
		shards = append(shards, s)
	}
	x.mu.Unlock()
	for _, s := range shards {
		s.db.Exec(`DELETE FROM lines WHERE session = ?`, id)
		rows, err := s.db.Query(`SELECT key FROM parts WHERE session = ?`, id)
		if err == nil {
			var keys []string
			for rows.Next() {
				var k string
				if rows.Scan(&k) == nil {
					keys = append(keys, k)
				}
			}
			rows.Close()
			x.mu.Lock()
			for _, k := range keys {
				delete(x.done, k)
			}
			x.mu.Unlock()
		}
		s.db.Exec(`DELETE FROM parts WHERE session = ?`, id)
	}
}

// stats: databases, total size, indexed parts.
func (x *logIndex) stats() map[string]any {
	x.mu.Lock()
	defer x.mu.Unlock()
	var size int64
	for name := range x.shards {
		for _, suf := range []string{"", "-wal"} {
			if st, err := os.Stat(filepath.Join(x.dir, name+suf)); err == nil {
				size += st.Size()
			}
		}
	}
	out := map[string]any{"databases": len(x.shards), "bytes": size, "indexed_files": len(x.done)}
	if x.broken != "" {
		out["error"] = x.broken
	}
	return out
}
