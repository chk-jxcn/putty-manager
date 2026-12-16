package main

// ZMODEM file transfer over a PuTTY session, compatible with lrzsz rz/sz.
//
// The manager sees every byte the remote sends (PuTTY forwards output to
// it), so it spots a ZMODEM start in any session:
//   - "**\x18B00" (ZRQINIT): the remote runs sz -> we receive (download)
//   - "**\x18B01" (ZRINIT):  the remote runs rz -> we send (upload)
// PuTTY is then put in capture mode (the terminal does not draw the
// binary stream), the transfer runs here, and bytes go back through the
// "zsend" link command, which writes straight to the connection.

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	zPAD   = '*'
	zDLE   = 0x18
	zBIN   = 'A'
	zHEX   = 'B'
	zBIN32 = 'C'

	zRQINIT  = 0
	zRINIT   = 1
	zSINIT   = 2
	zACK     = 3
	zFILE    = 4
	zSKIP    = 5
	zNAK     = 6
	zABORT   = 7
	zFIN     = 8
	zRPOS    = 9
	zDATA    = 10
	zEOF     = 11
	zFERR    = 12
	zCRC     = 13
	zCOMPL   = 15
	zCAN     = 16
	zCOMMAND = 18

	zCRCE = 'h' // CRC next, frame ends, header follows
	zCRCG = 'i' // CRC next, frame continues
	zCRCQ = 'j' // CRC next, frame continues, ZACK expected
	zCRCW = 'k' // CRC next, ZACK expected, frame ends
	zRUB0 = 'l'
	zRUB1 = 'm'

	canFDX  = 0x01
	canOVIO = 0x02
	canFC32 = 0x20
	escCTL  = 0x40

	zSubLen   = 1024       // data subpacket size
	zWindow   = 1 << 20   // bytes sent before waiting for an ACK
	zFlushAt  = 128 << 10 // zsend chunk (fewer round trips to PuTTY)
	zMaxQueue = 2 << 20    // PuTTY send backlog before we wait
)

var (
	errZTimeout      = errors.New("timed out waiting for the remote side")
	errZCancel       = errors.New("cancelled")
	errZRemoteCancel = errors.New("cancelled by the remote side")
	errZCRC          = errors.New("CRC error")
)

type zHeader struct {
	typ   byte
	d     [4]byte
	crc32 bool // came as a ZBIN32 header (subpackets use CRC-32)
}

func (h zHeader) pos() int64 {
	return int64(h.d[0]) | int64(h.d[1])<<8 | int64(h.d[2])<<16 | int64(h.d[3])<<24
}

func posHeader(t byte, p int64) zHeader {
	return zHeader{typ: t, d: [4]byte{byte(p), byte(p >> 8), byte(p >> 16), byte(p >> 24)}}
}

func crc16(crc uint16, b []byte) uint16 {
	for _, c := range b {
		crc ^= uint16(c) << 8
		for i := 0; i < 8; i++ {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// zmDetect finds the start of a ZMODEM session in output. kind is
// "download" (remote sz sent ZRQINIT) or "upload" (remote rz sent ZRINIT).
func zmDetect(b []byte) (int, string) {
	for off := 0; ; {
		i := strings.Index(string(b[off:]), "*\x18B0")
		if i < 0 || off+i+4 >= len(b) {
			return -1, ""
		}
		i += off
		switch b[i+4] {
		case '0':
			return i, "download"
		case '1':
			return i, "upload"
		}
		off = i + 1
	}
}

// ---------------------------------------------------------------------
// Transfer state

type TransferFile struct {
	Name    string `json:"name"`
	Path    string `json:"path,omitempty"` // local path (download) or source (upload)
	Bytes   int64  `json:"bytes"`
	Skipped bool   `json:"skipped,omitempty"`
}

type TransferResult struct {
	Session   string         `json:"session"`
	Kind      string         `json:"kind"` // upload | download
	Files     []TransferFile `json:"files"`
	Bytes     int64          `json:"bytes"`
	ElapsedMS int64          `json:"elapsed_ms"`
	Error     string         `json:"error,omitempty"`
	Dir       string         `json:"dir,omitempty"` // download directory
}

type TransferProgress struct {
	Session string `json:"session"`
	Kind    string `json:"kind"`
	File    string `json:"file"`
	Done    int64  `json:"done"`
	Total   int64  `json:"total"`
	Finished bool  `json:"finished,omitempty"`
	Error   string `json:"error,omitempty"`
	Message string `json:"message,omitempty"`
}

// zmRequest is an upload/download asked for through the API: the
// command is typed into the shell and the transfer it starts picks this
// request up.
type zmRequest struct {
	kind    string
	files   []string // upload: local files
	dir     string   // download: local directory
	started chan struct{}
	done    chan *TransferResult
}

type zmTransfer struct {
	s    *Session
	kind string
	req  *zmRequest

	mu    sync.Mutex
	queue [][]byte
	buf   []byte
	sig   chan struct{}

	cancel     chan struct{}
	cancelOnce sync.Once

	startOff int64 // link offset of the first byte fed
	fed      int64 // bytes fed so far

	out      []byte
	lastSent byte
	escCtl   bool
	crc32    bool

	file     string
	done     int64
	total    int64
	lastShow time.Time
}

func newTransfer(s *Session, kind string, req *zmRequest) *zmTransfer {
	return &zmTransfer{s: s, kind: kind, req: req, sig: make(chan struct{}, 1), cancel: make(chan struct{}),
		escCtl: s.Proto == "telnet" || s.Proto == "rlogin"}
}

// feed queues bytes from the remote (called with s.mu held).
func (z *zmTransfer) feed(d []byte) {
	z.mu.Lock()
	z.queue = append(z.queue, append([]byte(nil), d...))
	z.fed += int64(len(d))
	z.mu.Unlock()
	select {
	case z.sig <- struct{}{}:
	default:
	}
}

func (z *zmTransfer) Cancel() { z.cancelOnce.Do(func() { close(z.cancel) }) }

// drain returns unconsumed bytes (they belong to the terminal again).
func (z *zmTransfer) drain() []byte {
	z.mu.Lock()
	defer z.mu.Unlock()
	out := append([]byte(nil), z.buf...)
	for _, q := range z.queue {
		out = append(out, q...)
	}
	z.buf, z.queue = nil, nil
	return out
}

func (z *zmTransfer) readByte(to time.Duration) (byte, error) {
	for {
		if len(z.buf) > 0 {
			c := z.buf[0]
			z.buf = z.buf[1:]
			return c, nil
		}
		z.mu.Lock()
		if len(z.queue) > 0 {
			z.buf = z.queue[0]
			z.queue = z.queue[1:]
			z.mu.Unlock()
			continue
		}
		z.mu.Unlock()
		t := time.NewTimer(to)
		select {
		case <-z.sig:
			t.Stop()
		case <-t.C:
			return 0, errZTimeout
		case <-z.cancel:
			t.Stop()
			return 0, errZCancel
		}
	}
}

func isFlow(c byte) bool { return c == 0x11 || c == 0x13 || c == 0x91 || c == 0x93 }

// zdlRead reads one ZDLE-decoded byte; end is true for a frame-end marker.
func (z *zmTransfer) zdlRead(to time.Duration) (byte, bool, error) {
	for {
		c, err := z.readByte(to)
		if err != nil {
			return 0, false, err
		}
		if c != zDLE {
			if isFlow(c) {
				continue
			}
			return c, false, nil
		}
		cans := 1
		for {
			c, err = z.readByte(to)
			if err != nil {
				return 0, false, err
			}
			if c == zDLE {
				if cans++; cans >= 5 {
					return 0, false, errZRemoteCancel
				}
				continue
			}
			if isFlow(c) {
				continue
			}
			break
		}
		switch c {
		case zCRCE, zCRCG, zCRCQ, zCRCW:
			return c, true, nil
		case zRUB0:
			return 0x7f, false, nil
		case zRUB1:
			return 0xff, false, nil
		}
		if c&0x60 == 0x40 {
			return c ^ 0x40, false, nil
		}
		return 0, false, fmt.Errorf("bad ZDLE escape 0x%02x", c)
	}
}

func hexVal(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

func (z *zmTransfer) readHeader(to time.Duration) (zHeader, error) {
	cans := 0
	for {
		c, err := z.readByte(to)
		if err != nil {
			return zHeader{}, err
		}
		if c == zDLE {
			if cans++; cans >= 5 {
				return zHeader{}, errZRemoteCancel
			}
			continue
		}
		cans = 0
		if c != zPAD {
			continue
		}
		for c == zPAD {
			if c, err = z.readByte(to); err != nil {
				return zHeader{}, err
			}
		}
		if c != zDLE {
			continue
		}
		if c, err = z.readByte(to); err != nil {
			return zHeader{}, err
		}
		var h zHeader
		var ok bool
		switch c {
		case zHEX:
			h, ok, err = z.readHexHeader(to)
		case zBIN:
			h, ok, err = z.readBinHeader(false, to)
		case zBIN32:
			h, ok, err = z.readBinHeader(true, to)
		default:
			continue
		}
		if err != nil {
			return zHeader{}, err
		}
		if ok {
			return h, nil
		}
	}
}

func (z *zmTransfer) readHexHeader(to time.Duration) (zHeader, bool, error) {
	var raw [7]byte
	for i := range raw {
		var hv [2]byte
		for j := 0; j < 2; j++ {
			c, err := z.readByte(to)
			if err != nil {
				return zHeader{}, false, err
			}
			v, ok := hexVal(c)
			if !ok {
				return zHeader{}, false, nil
			}
			hv[j] = v
		}
		raw[i] = hv[0]<<4 | hv[1]
	}
	if crc16(0, raw[:5]) != uint16(raw[5])<<8|uint16(raw[6]) {
		return zHeader{}, false, nil
	}
	h := zHeader{typ: raw[0]}
	copy(h.d[:], raw[1:5])
	z.eatHexTrailer()
	return h, true, nil
}

// eatHexTrailer consumes the CR, LF (0x0a or 0x8a) and optional XON that
// follow a hex header, so they never reach the terminal afterwards. The
// XON is only taken if it is already there (no waiting for it).
func (z *zmTransfer) eatHexTrailer() {
	for i, want := range [][2]byte{{0x0d, 0x8d}, {0x0a, 0x8a}} {
		c, err := z.readByte(50 * time.Millisecond)
		if err != nil {
			return
		}
		if c != want[0] && c != want[1] {
			z.unread(c)
			if i == 0 {
				return
			}
			break
		}
	}
	if c, ok := z.tryByte(); ok && c != 0x11 {
		z.unread(c)
	}
}

func (z *zmTransfer) unread(c byte) { z.buf = append([]byte{c}, z.buf...) }

// tryByte returns a byte only if one is already buffered.
func (z *zmTransfer) tryByte() (byte, bool) {
	if len(z.buf) == 0 {
		z.mu.Lock()
		if len(z.queue) > 0 {
			z.buf = z.queue[0]
			z.queue = z.queue[1:]
		}
		z.mu.Unlock()
	}
	if len(z.buf) == 0 {
		return 0, false
	}
	c := z.buf[0]
	z.buf = z.buf[1:]
	return c, true
}

func (z *zmTransfer) readBinHeader(c32 bool, to time.Duration) (zHeader, bool, error) {
	n := 7
	if c32 {
		n = 9
	}
	raw := make([]byte, n)
	for i := range raw {
		c, end, err := z.zdlRead(to)
		if err != nil {
			return zHeader{}, false, err
		}
		if end {
			return zHeader{}, false, nil
		}
		raw[i] = c
	}
	if c32 {
		want := uint32(raw[5]) | uint32(raw[6])<<8 | uint32(raw[7])<<16 | uint32(raw[8])<<24
		if crc32.ChecksumIEEE(raw[:5]) != want {
			return zHeader{}, false, nil
		}
	} else if crc16(0, raw[:5]) != uint16(raw[5])<<8|uint16(raw[6]) {
		return zHeader{}, false, nil
	}
	h := zHeader{typ: raw[0], crc32: c32}
	copy(h.d[:], raw[1:5])
	return h, true, nil
}

// readSubpacket reads a data subpacket and its CRC.
func (z *zmTransfer) readSubpacket(c32 bool, to time.Duration) ([]byte, byte, error) {
	data := make([]byte, 0, zSubLen)
	for {
		c, end, err := z.zdlRead(to)
		if err != nil {
			return nil, 0, err
		}
		if !end {
			if len(data) >= 8192 {
				return nil, 0, errors.New("subpacket too long")
			}
			data = append(data, c)
			continue
		}
		n := 2
		if c32 {
			n = 4
		}
		var cb [4]byte
		for i := 0; i < n; i++ {
			b, e, err := z.zdlRead(to)
			if err != nil {
				return nil, 0, err
			}
			if e {
				return nil, 0, errZCRC
			}
			cb[i] = b
		}
		if c32 {
			want := uint32(cb[0]) | uint32(cb[1])<<8 | uint32(cb[2])<<16 | uint32(cb[3])<<24
			if crc32.ChecksumIEEE(append(data, c)) != want {
				return nil, 0, errZCRC
			}
		} else if crc16(crc16(0, data), []byte{c}) != uint16(cb[0])<<8|uint16(cb[1]) {
			return nil, 0, errZCRC
		}
		return data, c, nil
	}
}

// ---------------------------------------------------------------------
// Sending

func (z *zmTransfer) esc(c byte) {
	switch {
	case c == zDLE || c == 0x10 || c == 0x90 || isFlow(c):
		z.out = append(z.out, zDLE, c^0x40)
	case (c == 0x0d || c == 0x8d) && z.lastSent&0x7f == '@':
		z.out = append(z.out, zDLE, c^0x40)
	case z.escCtl && c == 0x7f:
		z.out = append(z.out, zDLE, zRUB0)
	case z.escCtl && c == 0xff:
		z.out = append(z.out, zDLE, zRUB1)
	case z.escCtl && c&0x60 == 0:
		z.out = append(z.out, zDLE, c^0x40)
	default:
		z.out = append(z.out, c)
	}
	z.lastSent = c
}

func (z *zmTransfer) sendHexHeader(h zHeader) error {
	raw := []byte{h.typ, h.d[0], h.d[1], h.d[2], h.d[3]}
	crc := crc16(0, raw)
	raw = append(raw, byte(crc>>8), byte(crc))
	z.out = append(z.out, zPAD, zPAD, zDLE, zHEX)
	const hx = "0123456789abcdef"
	for _, b := range raw {
		z.out = append(z.out, hx[b>>4], hx[b&15])
	}
	z.out = append(z.out, '\r', 0x8a)
	if h.typ != zFIN && h.typ != zACK {
		z.out = append(z.out, 0x11)
	}
	z.lastSent = 0x11
	return z.flush()
}

func (z *zmTransfer) sendBinHeader(h zHeader) {
	raw := []byte{h.typ, h.d[0], h.d[1], h.d[2], h.d[3]}
	if z.crc32 {
		z.out = append(z.out, zPAD, zDLE, zBIN32)
		c := crc32.ChecksumIEEE(raw)
		raw = append(raw, byte(c), byte(c>>8), byte(c>>16), byte(c>>24))
	} else {
		z.out = append(z.out, zPAD, zDLE, zBIN)
		c := crc16(0, raw)
		raw = append(raw, byte(c>>8), byte(c))
	}
	for _, b := range raw {
		z.esc(b)
	}
}

func (z *zmTransfer) sendSubpacket(data []byte, end byte) error {
	for _, b := range data {
		z.esc(b)
	}
	z.out = append(z.out, zDLE, end)
	var crc []byte
	if z.crc32 {
		c := crc32.ChecksumIEEE(append(append([]byte(nil), data...), end))
		crc = []byte{byte(c), byte(c >> 8), byte(c >> 16), byte(c >> 24)}
	} else {
		c := crc16(crc16(0, data), []byte{end})
		crc = []byte{byte(c >> 8), byte(c)}
	}
	for _, b := range crc {
		z.esc(b)
	}
	if end == zCRCW {
		z.out = append(z.out, 0x11)
	}
	if len(z.out) >= zFlushAt {
		return z.flush()
	}
	return nil
}

// flush hands queued bytes to PuTTY, waiting while its send buffer is full.
func (z *zmTransfer) flush() error {
	for len(z.out) > 0 {
		n := len(z.out)
		if n > zFlushAt {
			n = zFlushAt
		}
		backlog, err := z.zsend(z.out[:n])
		if err != nil {
			return err
		}
		z.out = z.out[n:]
		for backlog > zMaxQueue {
			select {
			case <-z.cancel:
				return errZCancel
			case <-time.After(30 * time.Millisecond):
			}
			if backlog, err = z.zsend(nil); err != nil {
				return err
			}
		}
	}
	z.out = z.out[:0]
	return nil
}

func (z *zmTransfer) zsend(b []byte) (int, error) {
	raw, err := z.s.Request(30*time.Second, "zsend", string(b))
	if err != nil {
		return 0, err
	}
	var r struct {
		Backlog int `json:"backlog"`
	}
	json.Unmarshal(raw, &r)
	return r.Backlog, nil
}

// sendCancel tells the remote side to give up (8 CAN, 10 backspaces),
// then waits for it to go quiet and keeps only what came after its last
// protocol bytes (normally the shell prompt), so no protocol fragments
// reach the terminal.
func (z *zmTransfer) sendCancel() {
	z.out = z.out[:0]
	z.zsend([]byte("\x18\x18\x18\x18\x18\x18\x18\x18\x08\x08\x08\x08\x08\x08\x08\x08\x08\x08"))
	var got []byte
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		b, ok := z.waitBytes(400 * time.Millisecond)
		if !ok {
			break
		}
		got = append(got, b...)
	}
	last := -1
	for i, c := range got {
		if c == zDLE {
			last = i
		}
	}
	if last >= 0 {
		rest := got[last+1:]
		// Skip what a hex header leaves after its ZDLE ("B" + hex digits),
		// then its CR/LF/XON. Stop at anything else: that is new output
		// (e.g. a prompt starting with an escape sequence).
		j := 0
		for j < len(rest) && j < 16 {
			c := rest[j]
			if !(c == 'B' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				break
			}
			j++
		}
		for j < len(rest) {
			if c := rest[j]; c == '\r' || c == '\n' || c == 0x8a || c == 0x8d || c == 0x11 {
				j++
				continue
			}
			break
		}
		got = rest[j:]
	}
	clean := make([]byte, 0, len(got))
	for _, c := range got {
		if c != 0x8a && c != 0x8d && c != 0x11 && c != 0x13 && c != zDLE {
			clean = append(clean, c)
		}
	}
	z.mu.Lock()
	z.buf = append(append([]byte(nil), clean...), z.buf...)
	z.mu.Unlock()
}

// waitBytes takes everything buffered, waiting up to idle for more
// (ignores cancellation; used while settling after a cancel).
func (z *zmTransfer) waitBytes(idle time.Duration) ([]byte, bool) {
	for {
		z.mu.Lock()
		out := z.buf
		for _, q := range z.queue {
			out = append(out, q...)
		}
		z.buf, z.queue = nil, nil
		z.mu.Unlock()
		if len(out) > 0 {
			return out, true
		}
		t := time.NewTimer(idle)
		select {
		case <-z.sig:
			t.Stop()
		case <-t.C:
			return nil, false
		}
	}
}

// ---------------------------------------------------------------------
// Progress

func fmtBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func (z *zmTransfer) progress(force bool) {
	if !force && time.Since(z.lastShow) < 300*time.Millisecond {
		return
	}
	z.lastShow = time.Now()
	pct := ""
	if z.total > 0 {
		pct = fmt.Sprintf("  %d%%", z.done*100/z.total)
	}
	verb := "receiving"
	if z.kind == "upload" {
		verb = "sending"
	}
	z.display(fmt.Sprintf("\r\x1b[K[ZMODEM] %s %s  %s / %s%s", verb, z.file, fmtBytes(z.done), fmtBytes(z.total), pct))
	z.s.mgr.broadcast(Event{Type: "transfer", Data: TransferProgress{Session: z.s.ID, Kind: z.kind, File: z.file, Done: z.done, Total: z.total}})
}

func (z *zmTransfer) display(text string) {
	z.s.Request(3*time.Second, "display", text)
}

// ---------------------------------------------------------------------
// Receiving (remote sz)

var reservedNames = map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true}

// safeFileName keeps only the base name and characters valid on Windows,
// so a remote sender can never write outside the target directory.
func safeFileName(name string) string {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || strings.ContainsRune(`<>:"|?*`, r) {
			return '_'
		}
		return r
	}, name)
	name = strings.Trim(name, ". ")
	if name == "" {
		name = "download"
	}
	stem := strings.ToUpper(strings.TrimSuffix(name, filepath.Ext(name)))
	if reservedNames[stem] || (len(stem) == 4 && (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) && stem[3] >= '0' && stem[3] <= '9') {
		name = "_" + name
	}
	return name
}

// uniquePath returns dir\name, or "name (1).ext" etc. if it exists.
func uniquePath(dir, name string) string {
	p := filepath.Join(dir, name)
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; fileExists(p); i++ {
		p = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, i, ext))
	}
	return p
}

func (z *zmTransfer) receive(dir string) ([]TransferFile, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	flags := byte(canFDX | canOVIO | canFC32)
	if z.escCtl {
		flags |= escCTL
	}
	zrinit := zHeader{typ: zRINIT}
	zrinit.d[3] = flags
	if err := z.sendHexHeader(zrinit); err != nil {
		return nil, err
	}
	var files []TransferFile
	tries := 0
	for {
		h, err := z.readHeader(10 * time.Second)
		if err == errZTimeout {
			if tries++; tries > 6 {
				return files, err
			}
			z.sendHexHeader(zrinit)
			continue
		}
		if err != nil {
			return files, err
		}
		tries = 0
		switch h.typ {
		case zRQINIT:
			z.sendHexHeader(zrinit)
		case zSINIT:
			z.readSubpacket(h.crc32, 10*time.Second)
			z.sendHexHeader(zHeader{typ: zACK})
		case zFILE:
			info, _, err := z.readSubpacket(h.crc32, 10*time.Second)
			if err != nil {
				z.sendHexHeader(zHeader{typ: zNAK})
				continue
			}
			name := string(info)
			var size int64 = -1
			if i := strings.IndexByte(name, 0); i >= 0 {
				rest := strings.Fields(strings.TrimRight(name[i+1:], "\x00"))
				name = name[:i]
				if len(rest) > 0 {
					size, _ = strconv.ParseInt(rest[0], 10, 64)
				}
			}
			path := uniquePath(dir, safeFileName(name))
			f, err := os.Create(path)
			if err != nil {
				z.sendHexHeader(zHeader{typ: zSKIP})
				continue
			}
			z.file, z.done, z.total = filepath.Base(path), 0, size
			n, err := z.recvFileData(f)
			f.Close()
			if err != nil {
				os.Remove(path)
				return files, err
			}
			z.progress(true)
			files = append(files, TransferFile{Name: filepath.Base(path), Path: path, Bytes: n})
			z.sendHexHeader(zrinit)
		case zFIN:
			z.sendHexHeader(zHeader{typ: zFIN})
			// the sender ends with "OO"
			for i := 0; i < 2; i++ {
				if c, err := z.readByte(500 * time.Millisecond); err != nil || c != 'O' {
					if err == nil {
						z.unread(c)
					}
					break
				}
			}
			return files, nil
		case zCOMMAND:
			// Never run commands sent by the remote side.
			z.readSubpacket(h.crc32, 10*time.Second)
			z.sendHexHeader(posHeader(zCOMPL, 1))
		case zABORT, zFERR, zCAN:
			return files, errZRemoteCancel
		}
	}
}

func (z *zmTransfer) recvFileData(f io.Writer) (int64, error) {
	var pos int64
	z.sendHexHeader(posHeader(zRPOS, 0))
	retries := 0
	for {
		h, err := z.readHeader(20 * time.Second)
		if err == errZTimeout {
			if retries++; retries > 6 {
				return pos, err
			}
			z.sendHexHeader(posHeader(zRPOS, pos))
			continue
		}
		if err != nil {
			return pos, err
		}
		switch h.typ {
		case zDATA:
			if h.pos() != pos {
				z.sendHexHeader(posHeader(zRPOS, pos))
				continue
			}
		data:
			for {
				d, end, err := z.readSubpacket(h.crc32, 20*time.Second)
				if err != nil {
					if err == errZCancel || err == errZRemoteCancel {
						return pos, err
					}
					retries++
					if retries > 20 {
						return pos, err
					}
					z.sendHexHeader(posHeader(zRPOS, pos))
					break data
				}
				if _, err := f.Write(d); err != nil {
					return pos, err
				}
				pos += int64(len(d))
				z.done = pos
				z.progress(false)
				switch end {
				case zCRCW:
					z.sendHexHeader(posHeader(zACK, pos))
					break data
				case zCRCQ:
					z.sendHexHeader(posHeader(zACK, pos))
				case zCRCE:
					break data
				}
			}
		case zEOF:
			if h.pos() == pos {
				return pos, nil
			}
		case zFILE:
			z.readSubpacket(h.crc32, 10*time.Second)
			z.sendHexHeader(posHeader(zRPOS, pos))
		case zNAK:
			z.sendHexHeader(posHeader(zRPOS, pos))
		case zFIN, zABORT, zCAN, zFERR:
			return pos, errZRemoteCancel
		}
	}
}

// ---------------------------------------------------------------------
// Sending (remote rz)

func (z *zmTransfer) waitZRINIT() (zHeader, error) {
	for tries := 0; ; tries++ {
		h, err := z.readHeader(10 * time.Second)
		if err == errZTimeout && tries < 5 {
			z.sendHexHeader(zHeader{typ: zRQINIT})
			continue
		}
		if err != nil {
			return h, err
		}
		if h.typ == zRINIT {
			return h, nil
		}
		if h.typ == zABORT || h.typ == zCAN || h.typ == zFIN {
			return h, errZRemoteCancel
		}
	}
}

func (z *zmTransfer) send(paths []string) ([]TransferFile, error) {
	h, err := z.waitZRINIT()
	if err != nil {
		return nil, err
	}
	z.crc32 = h.d[3]&canFC32 != 0
	if h.d[3]&escCTL != 0 {
		z.escCtl = true
	}
	var total int64
	for _, p := range paths {
		if st, err := os.Stat(p); err == nil {
			total += st.Size()
		}
	}
	var files []TransferFile
	left := total
	for i, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			return files, err
		}
		f, err := os.Open(p)
		if err != nil {
			return files, err
		}
		tf, err := z.sendFile(f, filepath.Base(p), st, len(paths)-i, left)
		f.Close()
		tf.Path = p
		if err != nil {
			return files, err
		}
		files = append(files, tf)
		left -= st.Size()
	}
	// finish the session
	for tries := 0; tries < 4; tries++ {
		z.sendHexHeader(zHeader{typ: zFIN})
		h, err := z.readHeader(5 * time.Second)
		if err == nil && h.typ == zFIN {
			z.out = append(z.out, 'O', 'O')
			z.flush()
			return files, nil
		}
		if err != nil && err != errZTimeout {
			return files, err
		}
	}
	return files, nil
}

func (z *zmTransfer) sendFile(f *os.File, name string, st os.FileInfo, filesLeft int, bytesLeft int64) (TransferFile, error) {
	size := st.Size()
	tf := TransferFile{Name: name, Bytes: size}
	z.file, z.done, z.total = name, 0, size
	info := fmt.Sprintf("%s\x00%d %o %o 0 %d %d\x00", name, size, st.ModTime().Unix(), 0o100644, filesLeft, bytesLeft)
	hdr := zHeader{typ: zFILE}
	hdr.d[3] = 1 // ZF0 = ZCBIN: binary
	var start int64
	for tries := 0; ; tries++ {
		if tries > 6 {
			return tf, errZTimeout
		}
		z.sendBinHeader(hdr)
		if err := z.sendSubpacket([]byte(info), zCRCW); err != nil {
			return tf, err
		}
		if err := z.flush(); err != nil {
			return tf, err
		}
		h, err := z.readHeader(20 * time.Second)
		if err == errZTimeout {
			continue
		}
		if err != nil {
			return tf, err
		}
		switch h.typ {
		case zRPOS:
			start = h.pos()
		case zSKIP:
			tf.Skipped = true
			return tf, nil
		case zCRC:
			// receiver asks for the file's CRC (resume check)
			c := crc32.NewIEEE()
			io.Copy(c, f)
			f.Seek(0, io.SeekStart)
			v := c.Sum32()
			z.sendHexHeader(zHeader{typ: zCRC, d: [4]byte{byte(v), byte(v >> 8), byte(v >> 16), byte(v >> 24)}})
			continue
		case zRINIT, zNAK:
			continue
		case zABORT, zCAN, zFIN, zFERR:
			return tf, errZRemoteCancel
		default:
			continue
		}
		break
	}
	return tf, z.sendFileData(f, start, size)
}

func (z *zmTransfer) sendFileData(f *os.File, pos, size int64) error {
	buf := make([]byte, zSubLen)
	retries := 0
	for {
		if _, err := f.Seek(pos, io.SeekStart); err != nil {
			return err
		}
		z.sendBinHeader(posHeader(zDATA, pos))
		var sent int64
		atEOF := false
		for {
			n, rerr := io.ReadFull(f, buf)
			if rerr != nil && rerr != io.ErrUnexpectedEOF && rerr != io.EOF {
				return rerr
			}
			end := byte(zCRCG)
			atEOF = pos+int64(n) >= size
			if atEOF {
				end = zCRCE
			} else if sent+int64(n) >= zWindow {
				end = zCRCW
			}
			if err := z.sendSubpacket(buf[:n], end); err != nil {
				return err
			}
			pos += int64(n)
			sent += int64(n)
			z.done = pos
			z.progress(false)
			if end != zCRCG {
				break
			}
		}
		if err := z.flush(); err != nil {
			return err
		}
		if atEOF {
			z.sendHexHeader(posHeader(zEOF, pos))
		}
		// wait for the receiver: ACK (window) / ZRINIT (file done) / ZRPOS (resend)
		for {
			h, err := z.readHeader(30 * time.Second)
			if err == errZTimeout {
				if retries++; retries > 6 {
					return err
				}
				if atEOF {
					z.sendHexHeader(posHeader(zEOF, pos))
					continue
				}
				break // resend from pos
			}
			if err != nil {
				return err
			}
			switch h.typ {
			case zACK:
				if atEOF {
					continue // late ACK; still waiting for ZRINIT
				}
			case zRINIT:
				if atEOF {
					return nil
				}
				continue
			case zRPOS:
				pos = h.pos()
				z.done = pos
			case zSKIP:
				return nil
			case zABORT, zCAN, zFIN, zFERR:
				return errZRemoteCancel
			default:
				continue
			}
			break
		}
	}
}
