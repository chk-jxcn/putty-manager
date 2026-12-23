package main

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// The web UI's single live connection. Browsers allow only six HTTP/1.1
// connections per site, shared by all tabs, and every SSE stream holds one
// for as long as the tab is open; WebSockets are not counted in that limit.
// So the page gets everything it needs pushed (session list, desktops,
// manager events and the screen of the session it is showing) over one
// WebSocket, and its six connections stay free for requests.
//
//	server -> page: {"e": "<event>", "d": <data>}  (events as in /api/events
//	                and /api/sessions/{id}/stream; screen events carry "id")
//	page -> server: {"watch": "<session id>"}      ("" = no screen)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

type wsConn struct {
	c  net.Conn
	br *bufio.Reader
	mu sync.Mutex // one frame at a time
}

func (c *wsConn) frame(op byte, payload []byte) error {
	hdr := make([]byte, 0, 10)
	hdr = append(hdr, 0x80|op)
	switch n := len(payload); {
	case n < 126:
		hdr = append(hdr, byte(n))
	case n < 1<<16:
		hdr = append(hdr, 126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// a page that stopped reading must not hold the manager's goroutines
	c.c.SetWriteDeadline(time.Now().Add(20 * time.Second))
	if _, err := c.c.Write(hdr); err != nil {
		return err
	}
	_, err := c.c.Write(payload)
	return err
}

// read returns the next text message; it answers pings and reports a close
// (or anything this endpoint does not speak) as an error.
func (c *wsConn) read() ([]byte, error) {
	var msg []byte
	for {
		var h [2]byte
		if _, err := io.ReadFull(c.br, h[:]); err != nil {
			return nil, err
		}
		fin, op := h[0]&0x80 != 0, h[0]&0x0f
		if h[1]&0x80 == 0 {
			return nil, errors.New("websocket: unmasked client frame")
		}
		n := uint64(h[1] & 0x7f)
		switch n {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(c.br, b[:]); err != nil {
				return nil, err
			}
			n = uint64(binary.BigEndian.Uint16(b[:]))
		case 127:
			var b [8]byte
			if _, err := io.ReadFull(c.br, b[:]); err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(b[:])
		}
		if n > 1<<16 || uint64(len(msg))+n > 1<<16 {
			return nil, errors.New("websocket: message too large")
		}
		var mask [4]byte
		if _, err := io.ReadFull(c.br, mask[:]); err != nil {
			return nil, err
		}
		p := make([]byte, n)
		if _, err := io.ReadFull(c.br, p); err != nil {
			return nil, err
		}
		for i := range p {
			p[i] ^= mask[i&3]
		}
		switch op {
		case 0x8:
			return nil, io.EOF
		case 0x9:
			if err := c.frame(0xA, p); err != nil {
				return nil, err
			}
		case 0xA:
		case 0x0, 0x1:
			msg = append(msg, p...)
			if fin {
				return msg, nil
			}
		default:
			return nil, errors.New("websocket: unsupported frame")
		}
	}
}

// sameOrigin rejects pages of other sites: a WebSocket is not covered by
// the browser's same-origin rule, so the server has to check.
func sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true // not a browser
	}
	u, err := url.Parse(o)
	return err == nil && strings.EqualFold(u.Host, r.Host)
}

func (a *API) ws(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Sec-WebSocket-Key")
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || key == "" {
		writeErr(w, 400, errors.New("this endpoint is a WebSocket"))
		return
	}
	if !sameOrigin(r) {
		writeErr(w, 403, errors.New("cross-site WebSocket refused"))
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		writeErr(w, 500, errors.New("streaming unsupported"))
		return
	}
	conn, brw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	conn.SetDeadline(time.Time{})
	sum := sha1.Sum([]byte(key + wsGUID))
	io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+
		base64.StdEncoding.EncodeToString(sum[:])+"\r\n\r\n")
	c := &wsConn{c: conn, br: brw.Reader}

	// After Hijack the request context no longer follows the connection.
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	defer cancel()
	push := func(event string, v any) error {
		b, _ := json.Marshal(map[string]any{"e": event, "d": v})
		err := c.frame(0x1, b)
		if err != nil {
			cancel()
		}
		return err
	}
	go a.pushEvents(ctx, push, func() error {
		err := c.frame(0x9, nil)
		if err != nil {
			cancel()
		}
		return err
	})

	caller := callerOf(r)
	var stopScreen context.CancelFunc
	defer func() {
		if stopScreen != nil {
			stopScreen()
		}
	}()
	for {
		msg, err := c.read()
		if err != nil {
			return
		}
		var m struct {
			Watch *string `json:"watch"`
		}
		if json.Unmarshal(msg, &m) != nil || m.Watch == nil {
			continue
		}
		if stopScreen != nil {
			stopScreen()
			stopScreen = nil
		}
		id := *m.Watch
		if id == "" {
			continue
		}
		sctx, stop := context.WithCancel(ctx)
		stopScreen = stop
		go func() {
			s, err := a.m.Get(id)
			if err == nil {
				err = a.m.Authorize(sctx, s, caller, "stream")
			}
			if err != nil {
				if sctx.Err() == nil {
					push("error", map[string]string{"id": id, "error": err.Error()})
				}
				return
			}
			a.pushScreen(sctx, s, func(event string, v any) error {
				if sctx.Err() != nil {
					return sctx.Err() // the page moved on to another session
				}
				return push(event, map[string]any{"id": id, "v": v})
			})
		}()
	}
}
