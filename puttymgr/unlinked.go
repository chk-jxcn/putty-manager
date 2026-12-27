package main

// Finds PuTTY windows that are not linked to the manager (started from
// another putty.exe, started while no manager could be reached, ...).
// Such windows get no rz/sz handling and agents cannot see them, so the
// web UI points them out.

import (
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

var (
	procEnumWindows                = user32.NewProc("EnumWindows")
	procGetClassNameW              = user32.NewProc("GetClassNameW")
	procGetWindowTextW             = user32.NewProc("GetWindowTextW")
	procGetWindowThreadProcessId   = user32.NewProc("GetWindowThreadProcessId")
	procIsWindowVisible            = user32.NewProc("IsWindowVisible")
	procOpenProcess                = kernel32.NewProc("OpenProcess")
	procQueryFullProcessImageNameW = kernel32.NewProc("QueryFullProcessImageNameW")
	procCloseHandle                = kernel32.NewProc("CloseHandle")
)

// The EnumWindows callback is created once: Go never frees callbacks and
// a process can only have about 2000, so one per call would eventually
// crash the manager. enumMu serializes the calls that share it.
var (
	enumMu   sync.Mutex
	enumOut  []uintptr
	enumProc = syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
		enumOut = append(enumOut, hwnd)
		return 1
	})
)

// topWindows returns the handles of all top-level windows.
func topWindows() []uintptr {
	enumMu.Lock()
	defer enumMu.Unlock()
	enumOut = nil
	procEnumWindows.Call(enumProc, 0)
	out := enumOut
	enumOut = nil
	return out
}

type UnlinkedWindow struct {
	PID     int    `json:"pid"`
	HWND    uint64 `json:"hwnd"`
	Title   string `json:"title"`
	Exe     string `json:"exe"`
	Current bool   `json:"current_build"` // started from the configured putty.exe
}

func processExe(pid uint32) string {
	const queryLimited = 0x1000
	h, _, _ := procOpenProcess.Call(queryLimited, 0, uintptr(pid))
	if h == 0 {
		return ""
	}
	defer procCloseHandle.Call(h)
	buf := make([]uint16, 1024)
	n := uint32(len(buf))
	if r, _, _ := procQueryFullProcessImageNameW.Call(h, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n))); r == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:n])
}

func (m *Manager) UnlinkedWindows() []UnlinkedWindow {
	linked := map[int]bool{}
	for _, v := range m.List() {
		if v.Online {
			linked[v.PID] = true
		}
	}
	var out []UnlinkedWindow
	for _, hwnd := range topWindows() {
		cls := make([]uint16, 64)
		procGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&cls[0])), uintptr(len(cls)))
		if syscall.UTF16ToString(cls) != "PuTTY" {
			continue
		}
		if v, _, _ := procIsWindowVisible.Call(hwnd); v == 0 {
			continue
		}
		var pid uint32
		procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
		if linked[int(pid)] {
			continue
		}
		title := make([]uint16, 512)
		procGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&title[0])), uintptr(len(title)))
		exe := processExe(pid)
		out = append(out, UnlinkedWindow{PID: int(pid), HWND: uint64(hwnd), Title: syscall.UTF16ToString(title), Exe: exe,
			Current: exe != "" && strings.EqualFold(filepath.Clean(exe), filepath.Clean(m.conf().PuttyPath))})
	}
	return out
}

func (a *API) unlinked(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"windows": a.m.UnlinkedWindows()})
}
