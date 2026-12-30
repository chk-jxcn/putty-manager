package main

// System tray icon for the manager (plain Win32 through syscall, no
// dependencies). Left click opens the web UI, right click shows a menu.

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	user32  = syscall.NewLazyDLL("user32.dll")
	shell32 = syscall.NewLazyDLL("shell32.dll")
	advapi  = syscall.NewLazyDLL("advapi32.dll")

	procRegisterClassExW       = user32.NewProc("RegisterClassExW")
	procCreateWindowExW        = user32.NewProc("CreateWindowExW")
	procDefWindowProcW         = user32.NewProc("DefWindowProcW")
	procGetMessageW            = user32.NewProc("GetMessageW")
	procTranslateMessage       = user32.NewProc("TranslateMessage")
	procDispatchMessageW       = user32.NewProc("DispatchMessageW")
	procPostMessageW           = user32.NewProc("PostMessageW")
	procRegisterWindowMessageW = user32.NewProc("RegisterWindowMessageW")
	procCreatePopupMenu        = user32.NewProc("CreatePopupMenu")
	procAppendMenuW            = user32.NewProc("AppendMenuW")
	procSetMenuDefaultItem     = user32.NewProc("SetMenuDefaultItem")
	procTrackPopupMenu         = user32.NewProc("TrackPopupMenu")
	procDestroyMenu            = user32.NewProc("DestroyMenu")
	procGetCursorPos           = user32.NewProc("GetCursorPos")
	procSetForegroundWindow    = user32.NewProc("SetForegroundWindow")
	procLoadIconW              = user32.NewProc("LoadIconW")
	procOpenClipboard          = user32.NewProc("OpenClipboard")
	procEmptyClipboard         = user32.NewProc("EmptyClipboard")
	procSetClipboardData       = user32.NewProc("SetClipboardData")
	procCloseClipboard         = user32.NewProc("CloseClipboard")

	procShellNotifyIconW = shell32.NewProc("Shell_NotifyIconW")
	procExtractIconExW   = shell32.NewProc("ExtractIconExW")
	procShellExecuteW    = shell32.NewProc("ShellExecuteW")

	procGlobalAlloc           = kernel32.NewProc("GlobalAlloc")
	procGlobalLock            = kernel32.NewProc("GlobalLock")
	procGlobalUnlock          = kernel32.NewProc("GlobalUnlock")
	procGetModuleHandleW      = kernel32.NewProc("GetModuleHandleW")
	procGetConsoleProcessList = kernel32.NewProc("GetConsoleProcessList")
	procFreeConsole           = kernel32.NewProc("FreeConsole")
	procSetStdHandle          = kernel32.NewProc("SetStdHandle")

	procRegSetValueExW = advapi.NewProc("RegSetValueExW")
	procRegDeleteValue = advapi.NewProc("RegDeleteValueW")
)

const (
	wmCommand       = 0x0111
	wmNull          = 0x0000
	wmLButtonUp     = 0x0202
	wmLButtonDblClk = 0x0203
	wmRButtonUp     = 0x0205
	wmApp           = 0x8000
	wmTrayCallback  = wmApp + 1
	wmTrayRefresh   = wmApp + 2

	nimAdd    = 0
	nimModify = 1
	nimDelete = 2

	nifMessage = 0x01
	nifIcon    = 0x02
	nifTip     = 0x04
	nifInfo    = 0x10

	niifInfo    = 0x01
	niifNoSound = 0x10

	mfString    = 0x0000
	mfGrayed    = 0x0001
	mfChecked   = 0x0008
	mfPopup     = 0x0010
	mfSeparator = 0x0800

	tpmRightButton = 0x0002
	tpmReturnCmd   = 0x0100
	tpmNoNotify    = 0x0080

	runKey      = `Software\Microsoft\Windows\CurrentVersion\Run`
	runValue    = "PuTTYManager"
	maxSessMenu = 40
)

const (
	idOpenWeb = 1 + iota
	idNewPutty
	idCopyToken
	idCopyMCP
	idCopyURL
	idOpenConfigDir
	idEditConfig
	idOpenLogs
	idAutostart
	idQuit
	idSessionBase = 1000
)

type notifyIconData struct {
	CbSize           uint32
	HWnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UVersion         uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         [16]byte
	HBalloonIcon     uintptr
}

type wndClassEx struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type point struct{ X, Y int32 }

type winMsg struct {
	HWnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      point
	_       uint32
}

type trayState struct {
	m              *Manager
	base           string // http://127.0.0.1:8765
	hwnd           uintptr
	icon           uintptr
	taskbarCreated uint32
	menuSessions   []string // session ids by menu position

	mu      sync.Mutex
	added   bool
	nid     notifyIconData
	removed bool
}

var tray *trayState

func setW(dst []uint16, s string) {
	u, _ := syscall.UTF16FromString(s)
	if len(u) > len(dst) {
		u = u[:len(dst)]
		u[len(u)-1] = 0
	}
	for i := range dst {
		dst[i] = 0
	}
	copy(dst, u)
}

func wstr(s string) *uint16 {
	p, _ := syscall.UTF16PtrFromString(s)
	return p
}

// startTray creates the tray icon on its own OS thread. notify shows a
// one-time "running in the background" balloon.
func startTray(m *Manager, base string, notify bool) {
	t := &trayState{m: m, base: base}
	tray = t
	ready := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		if err := t.create(); err != nil {
			log.Printf("tray: %v", err)
			close(ready)
			return
		}
		close(ready)
		if notify {
			t.balloon("PuTTY Manager is running in the background",
				"Click the tray icon to open the web UI; right-click for more options.")
		}
		go t.watch()
		t.loop()
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
	}
}

func (t *trayState) create() error {
	hinst, _, _ := procGetModuleHandleW.Call(0)
	cls := wstr("PuTTYManagerTray")
	wc := wndClassEx{
		LpfnWndProc:   syscall.NewCallback(t.wndProc),
		HInstance:     hinst,
		LpszClassName: cls,
	}
	wc.CbSize = uint32(unsafe.Sizeof(wc))
	if r, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		return fmt.Errorf("RegisterClassEx: %v", err)
	}
	// A hidden top-level window (never shown): unlike a message-only
	// window it receives the TaskbarCreated broadcast after Explorer
	// restarts, so the icon can be re-added.
	h, _, err := procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(cls)),
		uintptr(unsafe.Pointer(wstr("PuTTY Manager"))), 0, 0, 0, 0, 0, 0, 0, hinst, 0)
	if h == 0 {
		return fmt.Errorf("CreateWindowEx: %v", err)
	}
	t.hwnd = h
	tc, _, _ := procRegisterWindowMessageW.Call(uintptr(unsafe.Pointer(wstr("TaskbarCreated"))))
	t.taskbarCreated = uint32(tc)
	t.icon = loadTrayIcon(t.m.conf().PuttyPath)
	return t.add()
}

func loadTrayIcon(putty string) uintptr {
	if putty == "" {
		putty = guessPuttyPath()
	}
	if putty != "" {
		var large, small uintptr
		procExtractIconExW.Call(uintptr(unsafe.Pointer(wstr(putty))), 0,
			uintptr(unsafe.Pointer(&large)), uintptr(unsafe.Pointer(&small)), 1)
		if small != 0 {
			return small
		}
		if large != 0 {
			return large
		}
	}
	h, _, _ := procLoadIconW.Call(0, 32512) // IDI_APPLICATION
	return h
}

func (t *trayState) add() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.nid = notifyIconData{}
	t.nid.CbSize = uint32(unsafe.Sizeof(t.nid))
	t.nid.HWnd = t.hwnd
	t.nid.UID = 1
	t.nid.UFlags = nifMessage | nifIcon | nifTip
	t.nid.UCallbackMessage = wmTrayCallback
	t.nid.HIcon = t.icon
	setW(t.nid.SzTip[:], t.tipText())
	if r, _, err := procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&t.nid))); r == 0 {
		return fmt.Errorf("Shell_NotifyIcon: %v", err)
	}
	t.added = true
	return nil
}

func (t *trayState) tipText() string {
	online, total := 0, 0
	for _, s := range t.m.List() {
		total++
		if s.Online {
			online++
		}
	}
	return fmt.Sprintf("PuTTY Manager\n%d online session(s) (%d total)\n%s", online, total, t.base)
}

func (t *trayState) refreshTip() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.added || t.removed {
		return
	}
	t.nid.UFlags = nifTip
	setW(t.nid.SzTip[:], t.tipText())
	procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&t.nid)))
}

func (t *trayState) balloon(title, text string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.added || t.removed {
		return
	}
	t.nid.UFlags = nifInfo
	setW(t.nid.SzInfoTitle[:], title)
	setW(t.nid.SzInfo[:], text)
	t.nid.DwInfoFlags = niifInfo | niifNoSound
	procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&t.nid)))
	setW(t.nid.SzInfo[:], "")
}

// remove deletes the icon (called on exit so no ghost icon is left).
func (t *trayState) remove() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.added && !t.removed {
		t.nid.UFlags = 0
		procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&t.nid)))
	}
	t.removed = true
}

func (t *trayState) refreshAsync() {
	if t.hwnd != 0 {
		procPostMessageW.Call(t.hwnd, wmTrayRefresh, 0, 0)
	}
}

// watch keeps the tooltip's session count current.
func (t *trayState) watch() {
	ch := t.m.Subscribe()
	for ev := range ch {
		if ev.Type == "sessions" {
			procPostMessageW.Call(t.hwnd, wmTrayRefresh, 0, 0)
		}
	}
}

func (t *trayState) loop() {
	var msg winMsg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(r) <= 0 {
			return
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

func (t *trayState) wndProc(hwnd, msg, wparam, lparam uintptr) uintptr {
	switch uint32(msg) {
	case wmTrayCallback:
		switch uint32(lparam) & 0xffff {
		case wmLButtonUp:
			go t.openWeb("")
		case wmRButtonUp:
			t.showMenu()
		}
		return 0
	case wmTrayRefresh:
		t.refreshTip()
		return 0
	}
	if t.taskbarCreated != 0 && uint32(msg) == t.taskbarCreated {
		t.mu.Lock()
		t.added = false
		t.mu.Unlock()
		t.add()
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wparam, lparam)
	return r
}

func appendMenu(menu uintptr, flags uint32, id uintptr, text string) {
	var p uintptr
	if text != "" {
		p = uintptr(unsafe.Pointer(wstr(text)))
	}
	procAppendMenuW.Call(menu, uintptr(flags), id, p)
}

func (t *trayState) showMenu() {
	menu, _, _ := procCreatePopupMenu.Call()
	defer procDestroyMenu.Call(menu)

	list := t.m.List()
	sort.SliceStable(list, func(i, j int) bool { return list[i].Online && !list[j].Online })
	online := 0
	for _, s := range list {
		if s.Online {
			online++
		}
	}
	appendMenu(menu, mfString|mfGrayed, 0, fmt.Sprintf("PuTTY Manager %s - %d online", version, online))
	appendMenu(menu, mfSeparator, 0, "")
	appendMenu(menu, mfString, idOpenWeb, "Open web UI")
	procSetMenuDefaultItem.Call(menu, idOpenWeb, 0)

	// Sessions submenu: click opens the web UI on that session.
	sub, _, _ := procCreatePopupMenu.Call()
	t.menuSessions = t.menuSessions[:0]
	for _, s := range list {
		if len(t.menuSessions) >= maxSessMenu {
			break
		}
		label := s.ID
		if s.Name != "" {
			label += "  " + s.Name
		}
		host := s.Host
		if host == "" {
			host = s.Title
		}
		label += "  ·  " + host
		if s.Desktop > 0 {
			label += fmt.Sprintf("  ·  desktop %d", s.Desktop)
		}
		label += "  ·  " + stateLabel(s.State)
		flags := uint32(mfString)
		if !s.Online {
			flags |= mfGrayed
		}
		appendMenu(sub, flags, uintptr(idSessionBase+len(t.menuSessions)), strings.ReplaceAll(label, "&", "&&"))
		t.menuSessions = append(t.menuSessions, s.ID)
	}
	if len(t.menuSessions) == 0 {
		appendMenu(sub, mfString|mfGrayed, 0, "(no sessions)")
	}
	appendMenu(menu, mfPopup, sub, "Sessions")
	appendMenu(menu, mfString, idNewPutty, "New PuTTY window...")
	appendMenu(menu, mfSeparator, 0, "")
	appendMenu(menu, mfString, idCopyToken, "Copy API token")
	appendMenu(menu, mfString, idCopyMCP, "Copy MCP setup command (claude mcp add ...)")
	appendMenu(menu, mfString, idCopyURL, "Copy PuTTY Manager URL (for PuTTY settings)")
	appendMenu(menu, mfSeparator, 0, "")
	appendMenu(menu, mfString, idEditConfig, "Edit config.json")
	appendMenu(menu, mfString, idOpenConfigDir, "Open config folder")
	appendMenu(menu, mfString, idOpenLogs, "Open log folder")
	auto := uint32(mfString)
	if autostartEnabled() {
		auto |= mfChecked
	}
	appendMenu(menu, auto, idAutostart, "Start with Windows")
	appendMenu(menu, mfSeparator, 0, "")
	appendMenu(menu, mfString, idQuit, "Quit manager (PuTTY windows stay open)")

	var pt point
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	// Required so the menu closes when the user clicks elsewhere. This
	// only happens in response to the user's own click on the icon.
	procSetForegroundWindow.Call(t.hwnd)
	cmd, _, _ := procTrackPopupMenu.Call(menu, tpmRightButton|tpmReturnCmd|tpmNoNotify,
		uintptr(pt.X), uintptr(pt.Y), 0, t.hwnd, 0)
	procPostMessageW.Call(t.hwnd, wmNull, 0, 0)
	t.command(int(cmd))
}

func stateLabel(s string) string {
	switch s {
	case "connected":
		return "connected"
	case "connecting":
		return "connecting"
	case "auth":
		return "waiting for login"
	case "hostkey":
		return "host key prompt"
	case "error":
		return "error"
	case "closed":
		return "disconnected"
	case "exited":
		return "window closed"
	}
	return s
}

func (t *trayState) command(id int) {
	switch {
	case id == 0:
	case id == idOpenWeb:
		go t.openWeb("")
	case id >= idSessionBase && id-idSessionBase < len(t.menuSessions):
		go t.openWeb(t.menuSessions[id-idSessionBase])
	case id == idNewPutty:
		putty := t.m.conf().PuttyPath
		if putty == "" {
			putty = guessPuttyPath()
		}
		if putty == "" {
			t.balloon("putty.exe not found", "Set putty_path in Settings or config.json.")
			return
		}
		if _, err := startDetached(putty, nil); err != nil {
			t.balloon("Could not start PuTTY", err.Error())
		}
	case id == idCopyToken:
		if setClipboard(t.hwnd, t.m.conf().Token) {
			t.balloon("API token copied", "Use it as: Authorization: Bearer <token>")
		}
	case id == idCopyMCP:
		s := fmt.Sprintf(`claude mcp add --transport http puttymgr %s/mcp --header "Authorization: Bearer %s"`, t.base, t.m.conf().Token)
		if setClipboard(t.hwnd, s) {
			t.balloon("MCP setup command copied", "Paste it into a terminal to add the manager to Claude Code.")
		}
	case id == idCopyURL:
		if setClipboard(t.hwnd, t.m.LinkURL()) {
			t.balloon("PuTTY Manager URL copied", "Paste it into PuTTY: Connection > PuTTY Manager URL, then save the session.")
		}
	case id == idEditConfig:
		shellOpen("notepad.exe", filepath.Join(configDir(), "config.json"))
	case id == idOpenConfigDir:
		shellOpen(configDir(), "")
	case id == idOpenLogs:
		dir := t.m.conf().LogDir
		if dir == "" {
			dir = filepath.Join(configDir(), "logs")
		}
		shellOpen(dir, "")
	case id == idAutostart:
		on := !autostartEnabled()
		if err := setAutostart(on); err != nil {
			t.balloon("Could not change autostart", err.Error())
		} else if on {
			t.balloon("Start with Windows: on", "The manager will start in the background when you log on.")
		} else {
			t.balloon("Start with Windows: off", "")
		}
	case id == idQuit:
		go exitManager(t.m, 0)
	}
}

func (t *trayState) openWeb(sessionID string) {
	u := t.base + "/?token=" + t.m.conf().WebToken
	if sessionID != "" {
		u += "#" + sessionID
	}
	shellOpen(u, "")
}

func shellOpen(target, params string) {
	var p uintptr
	if params != "" {
		p = uintptr(unsafe.Pointer(wstr(params)))
	}
	procShellExecuteW.Call(0, uintptr(unsafe.Pointer(wstr("open"))),
		uintptr(unsafe.Pointer(wstr(target))), p, 0, 1 /* SW_SHOWNORMAL */)
}

func setClipboard(hwnd uintptr, s string) bool {
	u, _ := syscall.UTF16FromString(s)
	if r, _, _ := procOpenClipboard.Call(hwnd); r == 0 {
		return false
	}
	defer procCloseClipboard.Call()
	procEmptyClipboard.Call()
	h, _, _ := procGlobalAlloc.Call(0x0002 /* GMEM_MOVEABLE */, uintptr(len(u)*2))
	if h == 0 {
		return false
	}
	p, _, _ := procGlobalLock.Call(h)
	if p == 0 {
		return false
	}
	copy(unsafe.Slice((*uint16)(unsafe.Pointer(p)), len(u)), u)
	procGlobalUnlock.Call(h)
	r, _, _ := procSetClipboardData.Call(13 /* CF_UNICODETEXT */, h)
	return r != 0
}

// ---------------------------------------------------------------------
// Autostart (HKCU Run key)

func autostartCommand() string {
	exe, _ := os.Executable()
	if configDirFlag != "" {
		return fmt.Sprintf(`"%s" --config "%s" start --boot`, exe, configDirFlag)
	}
	return fmt.Sprintf(`"%s" start --boot`, exe)
}

func autostartEnabled() bool {
	k, err := regOpen(runKey)
	if err != nil {
		return false
	}
	defer syscall.RegCloseKey(k)
	return regString(k, runValue) != ""
}

func setAutostart(on bool) error {
	var k syscall.Handle
	if err := syscall.RegOpenKeyEx(syscall.HKEY_CURRENT_USER, wstr(runKey), 0,
		syscall.KEY_SET_VALUE|syscall.KEY_QUERY_VALUE, &k); err != nil {
		return err
	}
	defer syscall.RegCloseKey(k)
	if !on {
		r, _, _ := procRegDeleteValue.Call(uintptr(k), uintptr(unsafe.Pointer(wstr(runValue))))
		if r != 0 && r != 2 { // 2 = not found
			return syscall.Errno(r)
		}
		return nil
	}
	u, _ := syscall.UTF16FromString(autostartCommand())
	r, _, _ := procRegSetValueExW.Call(uintptr(k), uintptr(unsafe.Pointer(wstr(runValue))), 0,
		syscall.REG_SZ, uintptr(unsafe.Pointer(&u[0])), uintptr(len(u)*2))
	if r != 0 {
		return syscall.Errno(r)
	}
	return nil
}

// ---------------------------------------------------------------------
// Process helpers

// ownsConsole reports whether this process is alone on its console,
// i.e. it was double-clicked (or started from the Run key) rather than
// run from a terminal.
func ownsConsole() bool {
	var buf [4]uint32
	n, _, _ := procGetConsoleProcessList.Call(uintptr(unsafe.Pointer(&buf[0])), 4)
	return n == 1
}

// goBackground drops the console window (if this process owns it) and
// sends all output to manager.log.
func goBackground() {
	if ownsConsole() {
		procFreeConsole.Call()
	}
	path := filepath.Join(configDir(), "manager.log")
	if st, err := os.Stat(path); err == nil && st.Size() > 5<<20 {
		os.Rename(path, path+".1")
	}
	if f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		os.Stdout, os.Stderr = f, f
		log.SetOutput(f)
	}
}

// captureCrashes appends the stack trace of a fatal panic or runtime
// error (e.g. concurrent map access) to <config>\crash.log, whatever
// stderr is connected to. In the background (no console) the process's
// stderr itself goes to crash.log: the runtime prints some details, such
// as the Windows error code of a failed call, only to stderr before the
// fatal error, and they would be lost otherwise.
var crashFile *os.File

func captureCrashes(background bool) {
	path := filepath.Join(configDir(), "crash.log")
	os.MkdirAll(configDir(), 0o700)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		log.Printf("crash log: %v", err)
		return
	}
	fmt.Fprintf(f, "=== %s manager started (pid %d)\n", time.Now().Format("2006-01-02 15:04:05"), os.Getpid())
	if background {
		const stdErrorHandle = ^uintptr(11) // STD_ERROR_HANDLE (-12)
		r, _, err := procSetStdHandle.Call(stdErrorHandle, f.Fd())
		if r != 0 {
			crashFile = f // the runtime writes to it until the process ends
			return
		}
		log.Printf("crash log: SetStdHandle: %v", err)
	}
	if err := debug.SetCrashOutput(f, debug.CrashOptions{}); err != nil {
		log.Printf("crash log: %v", err)
	}
	f.Close() // SetCrashOutput keeps its own duplicate
}

// startDetached starts a program outside the manager's process group
// and (if allowed) job object, so it outlives the manager.
func startDetached(path string, args []string, extraFlags ...uint32) (*exec.Cmd, error) {
	const createBreakawayFromJob = 0x01000000
	const createNewProcessGroup = 0x00000200
	var extra uint32
	for _, f := range extraFlags {
		extra |= f
	}
	newCmd := func(flags uint32) *exec.Cmd {
		c := exec.Command(path, args...)
		c.Dir = filepath.Dir(path)
		c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags | extra}
		return c
	}
	cmd := newCmd(createBreakawayFromJob | createNewProcessGroup)
	if err := cmd.Start(); err != nil {
		// Breakaway is refused if our job forbids it; fall back.
		cmd = newCmd(createNewProcessGroup)
		if err := cmd.Start(); err != nil {
			return nil, err
		}
	}
	return cmd, nil
}

var exitOnce sync.Once

// exitManager removes the tray icon and stops the manager. PuTTY windows
// keep running and re-register when the manager starts again.
func exitManager(m *Manager, code int) {
	exitOnce.Do(func() {
		log.Printf("manager exiting")
		tray.remove()
		m.Shutdown()
		os.Exit(code)
	})
}

// managerRunning checks whether a manager answers on base.
func managerRunning(base string) bool {
	c := http.Client{Timeout: 800 * time.Millisecond}
	resp, err := c.Get(base + "/api/health")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == 200
}
