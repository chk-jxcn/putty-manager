package main

import (
	"encoding/binary"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"
)

func regOpen(path string) (syscall.Handle, error) {
	var k syscall.Handle
	p, _ := syscall.UTF16PtrFromString(path)
	err := syscall.RegOpenKeyEx(syscall.HKEY_CURRENT_USER, p, 0, syscall.KEY_READ, &k)
	return k, err
}

func regValue(k syscall.Handle, name string) ([]byte, uint32, error) {
	n, _ := syscall.UTF16PtrFromString(name)
	var typ, size uint32
	if err := syscall.RegQueryValueEx(k, n, nil, &typ, nil, &size); err != nil {
		return nil, 0, err
	}
	if size == 0 {
		return []byte{}, typ, nil
	}
	buf := make([]byte, size)
	if err := syscall.RegQueryValueEx(k, n, nil, &typ, &buf[0], &size); err != nil {
		return nil, 0, err
	}
	return buf[:size], typ, nil
}

func regString(k syscall.Handle, name string) string {
	b, typ, err := regValue(k, name)
	if err != nil || (typ != syscall.REG_SZ && typ != syscall.REG_EXPAND_SZ) || len(b) < 2 {
		return ""
	}
	u := unsafe.Slice((*uint16)(unsafe.Pointer(&b[0])), len(b)/2)
	for len(u) > 0 && u[len(u)-1] == 0 {
		u = u[:len(u)-1]
	}
	return string(utf16.Decode(u))
}

func regDWORD(k syscall.Handle, name string) (uint32, bool) {
	b, typ, err := regValue(k, name)
	if err != nil || typ != syscall.REG_DWORD || len(b) < 4 {
		return 0, false
	}
	return binary.LittleEndian.Uint32(b), true
}

func regSubkeys(k syscall.Handle) []string {
	var out []string
	for i := uint32(0); ; i++ {
		buf := make([]uint16, 512)
		n := uint32(len(buf))
		if err := syscall.RegEnumKeyEx(k, i, &buf[0], &n, nil, nil, nil, nil); err != nil {
			break
		}
		out = append(out, syscall.UTF16ToString(buf[:n]))
	}
	return out
}

func guidString(b []byte) string {
	if len(b) < 16 {
		return ""
	}
	return strings.ToUpper(fmt.Sprintf("{%08X-%04X-%04X-%02X%02X-%02X%02X%02X%02X%02X%02X}",
		binary.LittleEndian.Uint32(b[0:4]), binary.LittleEndian.Uint16(b[4:6]),
		binary.LittleEndian.Uint16(b[6:8]), b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15]))
}

type Desktop struct {
	Index   int    `json:"index"` // 1-based, as shown in Task View
	ID      string `json:"id"`
	Name    string `json:"name"`
	Current bool   `json:"current"`
}

const vdKey = `Software\Microsoft\Windows\CurrentVersion\Explorer\VirtualDesktops`

func currentDesktopID() string {
	if k, err := regOpen(vdKey); err == nil {
		b, _, err := regValue(k, "CurrentVirtualDesktop")
		syscall.RegCloseKey(k)
		if err == nil && len(b) == 16 {
			return guidString(b)
		}
	}
	var sess uint32
	pid := uint32(syscall.Getpid())
	procProcessIdToSessionId.Call(uintptr(pid), uintptr(unsafe.Pointer(&sess)))
	path := fmt.Sprintf(`Software\Microsoft\Windows\CurrentVersion\Explorer\SessionInfo\%d\VirtualDesktops`, sess)
	if k, err := regOpen(path); err == nil {
		b, _, err := regValue(k, "CurrentVirtualDesktop")
		syscall.RegCloseKey(k)
		if err == nil && len(b) == 16 {
			return guidString(b)
		}
	}
	return ""
}

var (
	kernel32                 = syscall.NewLazyDLL("kernel32.dll")
	procProcessIdToSessionId = kernel32.NewProc("ProcessIdToSessionId")
)

func ListDesktops() []Desktop {
	cur := currentDesktopID()
	var out []Desktop
	k, err := regOpen(vdKey)
	if err == nil {
		b, _, err := regValue(k, "VirtualDesktopIDs")
		syscall.RegCloseKey(k)
		if err == nil {
			for i := 0; i+16 <= len(b); i += 16 {
				id := guidString(b[i : i+16])
				d := Desktop{Index: i/16 + 1, ID: id, Current: id == cur}
				if dk, err := regOpen(vdKey + `\Desktops\` + id); err == nil {
					d.Name = regString(dk, "Name")
					syscall.RegCloseKey(dk)
				}
				if d.Name == "" {
					d.Name = fmt.Sprintf("Desktop %d", d.Index)
				}
				out = append(out, d)
			}
		}
	}
	if len(out) == 0 {
		out = append(out, Desktop{Index: 1, ID: cur, Name: "Desktop 1", Current: true})
	}
	return out
}

// ---------------------------------------------------------------------
// PuTTY saved sessions

type SavedSession struct {
	Name     string `json:"name"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Protocol string `json:"protocol"`
	User     string `json:"user,omitempty"`
}

const puttySessionsKey = `Software\SimonTatham\PuTTY\Sessions`

func unescapePuttyName(s string) string {
	if u, err := url.PathUnescape(s); err == nil {
		return u
	}
	return s
}

func escapePuttyName(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '\\' || c == '*' || c == '?' || c == '%' || c < ' ' || c > '~' || c == '/' {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func readSavedSession(k syscall.Handle, name string) SavedSession {
	ss := SavedSession{Name: name}
	ss.Host = regString(k, "HostName")
	ss.Protocol = regString(k, "Protocol")
	ss.User = regString(k, "UserName")
	if p, ok := regDWORD(k, "PortNumber"); ok {
		ss.Port = int(p)
	}
	if ss.Protocol == "serial" {
		ss.Host = regString(k, "SerialLine")
	}
	return ss
}

func ListSavedSessions() []SavedSession {
	k, err := regOpen(puttySessionsKey)
	if err != nil {
		return []SavedSession{}
	}
	defer syscall.RegCloseKey(k)
	out := []SavedSession{}
	for _, sub := range regSubkeys(k) {
		sk, err := regOpen(puttySessionsKey + `\` + sub)
		if err != nil {
			continue
		}
		out = append(out, readSavedSession(sk, unescapePuttyName(sub)))
		syscall.RegCloseKey(sk)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out
}

func GetSavedSession(name string) (SavedSession, bool) {
	k, err := regOpen(puttySessionsKey + `\` + escapePuttyName(name))
	if err != nil {
		return SavedSession{}, false
	}
	defer syscall.RegCloseKey(k)
	return readSavedSession(k, name), true
}
