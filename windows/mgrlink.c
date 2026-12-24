/*
 * mgrlink.c: register this PuTTY window with the PuTTY Manager and
 * execute the manager's commands (send input, snapshot the screen,
 * window control, virtual desktop placement).
 *
 * Transport: a loopback TCP connection made through PuTTY's own
 * socket layer, so everything runs on the GUI thread inside the normal
 * event loop.
 *
 *   PuTTY -> manager : one JSON object per line
 *   manager -> PuTTY : "<id> <cmd> [arg...]\n", each field %-encoded
 *
 * The manager advertises itself in %APPDATA%\PuTTYManager\link.txt
 * (port=..., secret=...). The environment variables PUTTY_MGR_PORT and
 * PUTTY_MGR_SECRET override it, and PUTTY_MGR=off disables the link.
 */

#include <stdio.h>
#include <stdarg.h>
#include <stdlib.h>
#include <ctype.h>

#include "putty.h"
#include "network.h"
#include "storage.h"
#include "mgrlink.h"
#include "putty-rc.h"

#include <commdlg.h>
#include <commctrl.h>

#define MGR_RETRY_MS 3000

static void mgr_send(strbuf *sb);

/*
 * Where to find the manager (no environment variables, no fixed paths):
 *   1. -mgr-url on the command line (windows launched by the manager),
 *   2. the "PuTTY Manager URL" setting (Connection panel, saved in the
 *      registry): pmgr://<token>@<host>:<port>,
 *   3. link.txt in ..\config next to putty.exe (the manager's default
 *      config folder when both live in <install>\bin).
 */
static wchar_t *mgr_cfgpath(const wchar_t *name)
{
    wchar_t exe[MAX_PATH];
    DWORD n = GetModuleFileNameW(NULL, exe, MAX_PATH);
    if (n == 0 || n >= MAX_PATH)
        return NULL;
    for (int k = 0; k < 2; k++) {          /* strip "putty.exe", then "bin" */
        wchar_t *sl = wcsrchr(exe, L'\\');
        if (!sl)
            return NULL;
        *sl = L'\0';
    }
    size_t len = wcslen(exe) + wcslen(name) + 10;
    wchar_t *out = snewn(len, wchar_t);
    swprintf(out, len, L"%ls\\config\\%ls", exe, name);
    return out;
}

static void mgr_dbg(const char *fmt, ...)
{
    /* debug log only while the file ..\config\link-debug exists */
    static int enabled = -1;
    if (enabled < 0) {
        wchar_t *flag = mgr_cfgpath(L"link-debug");
        enabled = flag && GetFileAttributesW(flag) != INVALID_FILE_ATTRIBUTES;
        sfree(flag);
    }
    if (!enabled)
        return;
    wchar_t name[64];
    swprintf(name, lenof(name), L"tmp\\link-%lu.log",
             (unsigned long)GetCurrentProcessId());
    wchar_t *path = mgr_cfgpath(name);
    FILE *fp = path ? _wfopen(path, L"a") : NULL;
    sfree(path);
    if (!fp)
        return;
    va_list ap;
    va_start(ap, fmt);
    fprintf(fp, "%lu ", (unsigned long)GetTickCount());
    vfprintf(fp, fmt, ap);
    fputc('\n', fp);
    va_end(ap);
    fclose(fp);
}

static struct {
    bool disabled;
    char *launch_id;
    char *name;
    char *url;                 /* -mgr-url (overrides the saved setting) */
    int desktop;               /* requested desktop (1-based), 0 = none */
    bool noactivate;
    int hostkey_policy;        /* 0 prompt, 1 accept-new, 2 accept-any */
    bool agentctl;             /* agents may read/control this window */
    bool capture;              /* ZMODEM: output goes to the manager only */
    int logged_state;          /* last link state written to the Event Log */
    uint64_t out_total;        /* bytes forwarded on this link (both sides count) */
    strbuf *swallowed;         /* output hidden by capture mode... */
    uint64_t sw_base;          /* ...starting at this link offset */
    bool displaying;           /* writing a manager status line */
    unsigned long last_zcancel;

    bool started;
    Socket *s;
    Plug plug;
    bool linked;
    strbuf *inbuf;
    char *sid;
    char state[32];
    char *state_msg;
    int last_cols, last_rows;
    unsigned long retry_when;
    bool retry_pending;
    prompts_t *last_prompts;
    size_t last_prompts_n;
} mgr = { .state = "connecting" };

/* ----------------------------------------------------------------------
 * Command line
 */
int mgr_process_param(const char *p, const char *value)
{
    if (!strcmp(p, "-mgr-off")) {
        mgr.disabled = true;
        return 1;
    }
    if (!strcmp(p, "-mgr-noactivate")) {
        mgr.noactivate = true;
        return 1;
    }
    if (!strcmp(p, "-mgr-launch") || !strcmp(p, "-mgr-desktop") ||
        !strcmp(p, "-mgr-hostkey") || !strcmp(p, "-mgr-name") ||
        !strcmp(p, "-mgr-agentctl") || !strcmp(p, "-mgr-url")) {
        if (!value)
            return -2;
        if (!strcmp(p, "-mgr-url")) {
            sfree(mgr.url);
            mgr.url = dupstr(value);
        } else if (!strcmp(p, "-mgr-agentctl")) {
            mgr.agentctl = !stricmp(value, "on");
        } else if (!strcmp(p, "-mgr-launch")) {
            sfree(mgr.launch_id);
            mgr.launch_id = dupstr(value);
        } else if (!strcmp(p, "-mgr-name")) {
            sfree(mgr.name);
            mgr.name = dupstr(value);
        } else if (!strcmp(p, "-mgr-desktop")) {
            mgr.desktop = atoi(value);
        } else {
            if (!stricmp(value, "accept-new"))
                mgr.hostkey_policy = 1;
            else if (!stricmp(value, "accept-any"))
                mgr.hostkey_policy = 2;
            else
                mgr.hostkey_policy = 0;
        }
        return 2;
    }
    return 0;
}

/* ----------------------------------------------------------------------
 * Virtual desktops (Windows 10/11)
 */
typedef struct VDMVtbl {
    HRESULT (STDMETHODCALLTYPE *QueryInterface)(void *, REFIID, void **);
    ULONG (STDMETHODCALLTYPE *AddRef)(void *);
    ULONG (STDMETHODCALLTYPE *Release)(void *);
    HRESULT (STDMETHODCALLTYPE *IsWindowOnCurrentVirtualDesktop)(
        void *, HWND, BOOL *);
    HRESULT (STDMETHODCALLTYPE *GetWindowDesktopId)(void *, HWND, GUID *);
    HRESULT (STDMETHODCALLTYPE *MoveWindowToDesktop)(void *, HWND, REFGUID);
} VDMVtbl;
typedef struct VDM { VDMVtbl *lpVtbl; } VDM;

static const GUID mgr_CLSID_VirtualDesktopManager =
{ 0xaa509086, 0x5ca9, 0x4c25, { 0x8f,0x95,0x58,0x9d,0x3c,0x07,0xb4,0x8a } };
static const GUID mgr_IID_IVirtualDesktopManager =
{ 0xa5cd92ff, 0x29be, 0x454c, { 0x8d,0x04,0xd8,0x28,0x79,0xfb,0x3f,0x1b } };
static const GUID mgr_CLSID_ImmersiveShell =
{ 0xc2f03a33, 0x21f5, 0x47fa, { 0xb4,0xbb,0x15,0x63,0x62,0xa2,0xf2,0x39 } };
static const GUID mgr_CLSID_VDMInternal =
{ 0xc5e0cdca, 0x7b6e, 0x41b2, { 0x9f,0xc4,0xd9,0x39,0x75,0xcc,0x46,0x7b } };
static const GUID mgr_IID_IServiceProvider =
{ 0x6d5140c1, 0x7436, 0x11ce, { 0x80,0x34,0x00,0xaa,0x00,0x60,0x09,0xfa } };
/* Undocumented; this is the Windows 10 (1809..22H2) variant. On other
 * builds QueryService simply fails and we report an error. */
static const GUID mgr_IID_VDMInternal_Win10 =
{ 0xf31574d6, 0xb682, 0x4cdc, { 0xbd,0x56,0x18,0x27,0x86,0x0a,0xbe,0xc6 } };

static VDM *mgr_vdm(void)
{
    static VDM *vdm = NULL;
    static bool tried = false;
    if (!tried) {
        tried = true;
        if (FAILED(CoCreateInstance(&mgr_CLSID_VirtualDesktopManager, NULL,
                                    CLSCTX_ALL, &mgr_IID_IVirtualDesktopManager,
                                    (void **)&vdm)))
            vdm = NULL;
    }
    return vdm;
}

#define VD_KEY "Software\\Microsoft\\Windows\\CurrentVersion\\Explorer\\" \
    "VirtualDesktops"

/* Returns the number of desktops; *out (caller frees) gets their GUIDs.
 * Returns 0 if the list isn't available (e.g. only one desktop ever). */
static int mgr_vd_list(GUID **out)
{
    HKEY k;
    *out = NULL;
    if (RegOpenKeyExA(HKEY_CURRENT_USER, VD_KEY, 0, KEY_READ, &k) !=
        ERROR_SUCCESS)
        return 0;
    DWORD type, size = 0;
    int n = 0;
    if (RegQueryValueExA(k, "VirtualDesktopIDs", NULL, &type, NULL,
                         &size) == ERROR_SUCCESS && size >= sizeof(GUID)) {
        GUID *g = snewn(size / sizeof(GUID) + 1, GUID);
        if (RegQueryValueExA(k, "VirtualDesktopIDs", NULL, &type,
                             (BYTE *)g, &size) == ERROR_SUCCESS) {
            n = size / sizeof(GUID);
            *out = g;
        } else {
            sfree(g);
        }
    }
    RegCloseKey(k);
    return n;
}

static bool mgr_vd_current(GUID *g)
{
    HKEY k;
    DWORD type, size = sizeof(GUID);
    bool ok = false;
    /* Windows 11 */
    if (RegOpenKeyExA(HKEY_CURRENT_USER, VD_KEY, 0, KEY_READ, &k) ==
        ERROR_SUCCESS) {
        ok = (RegQueryValueExA(k, "CurrentVirtualDesktop", NULL, &type,
                               (BYTE *)g, &size) == ERROR_SUCCESS &&
              size == sizeof(GUID));
        RegCloseKey(k);
    }
    if (!ok) {
        /* Windows 10 */
        DWORD sessid = 0;
        ProcessIdToSessionId(GetCurrentProcessId(), &sessid);
        char *key = dupprintf("Software\\Microsoft\\Windows\\CurrentVersion"
                              "\\Explorer\\SessionInfo\\%lu\\VirtualDesktops",
                              (unsigned long)sessid);
        if (RegOpenKeyExA(HKEY_CURRENT_USER, key, 0, KEY_READ, &k) ==
            ERROR_SUCCESS) {
            size = sizeof(GUID);
            ok = (RegQueryValueExA(k, "CurrentVirtualDesktop", NULL, &type,
                                   (BYTE *)g, &size) == ERROR_SUCCESS &&
                  size == sizeof(GUID));
            RegCloseKey(k);
        }
        sfree(key);
    }
    return ok;
}

/* Create one new virtual desktop (without switching to it). */
static bool mgr_vd_create(GUID *newid, char **err)
{
    void *sp = NULL, *vdmi = NULL, *vd = NULL;
    HRESULT hr = CoCreateInstance(&mgr_CLSID_ImmersiveShell, NULL,
                                  CLSCTX_LOCAL_SERVER,
                                  &mgr_IID_IServiceProvider, &sp);
    if (FAILED(hr)) {
        *err = dupprintf("ImmersiveShell unavailable (0x%08lx)",
                         (unsigned long)hr);
        return false;
    }
    void **spv = *(void ***)sp;
    hr = ((HRESULT (STDMETHODCALLTYPE *)(void *, REFGUID, REFIID, void **))
          spv[3])(sp, &mgr_CLSID_VDMInternal, &mgr_IID_VDMInternal_Win10,
                  &vdmi);
    if (FAILED(hr) || !vdmi) {
        ((ULONG (STDMETHODCALLTYPE *)(void *))spv[2])(sp);
        *err = dupprintf("cannot create virtual desktops automatically on "
                         "this Windows build; please create it manually "
                         "(Win+Ctrl+D) (0x%08lx)", (unsigned long)hr);
        return false;
    }
    void **iv = *(void ***)vdmi;
    /* vtable: 3 GetCount 4 MoveViewToDesktop 5 CanViewMoveDesktops
     * 6 GetCurrentDesktop 7 GetDesktops 8 GetAdjacentDesktop
     * 9 SwitchDesktop 10 CreateDesktopW */
    hr = ((HRESULT (STDMETHODCALLTYPE *)(void *, void **))iv[10])(vdmi, &vd);
    bool ok = false;
    if (SUCCEEDED(hr) && vd) {
        void **dv = *(void ***)vd;
        /* IVirtualDesktop: 3 IsViewVisible 4 GetID */
        hr = ((HRESULT (STDMETHODCALLTYPE *)(void *, GUID *))dv[4])(vd, newid);
        ok = SUCCEEDED(hr);
        ((ULONG (STDMETHODCALLTYPE *)(void *))dv[2])(vd);
        if (!ok)
            *err = dupprintf("GetID failed (0x%08lx)", (unsigned long)hr);
    } else {
        *err = dupprintf("CreateDesktop failed (0x%08lx)", (unsigned long)hr);
    }
    ((ULONG (STDMETHODCALLTYPE *)(void *))iv[2])(vdmi);
    ((ULONG (STDMETHODCALLTYPE *)(void *))spv[2])(sp);
    return ok;
}

/* Find (creating if necessary) the GUID of desktop number n (1-based). */
static bool mgr_vd_resolve(int n, GUID *out, char **err)
{
    GUID *list;
    int count = mgr_vd_list(&list);
    if (n <= count) {
        *out = list[n - 1];
        sfree(list);
        return true;
    }
    sfree(list);
    if (count == 0) {
        /* Only one desktop has ever existed: desktop 1 is the current. */
        count = 1;
        if (n == 1)
            return mgr_vd_current(out);
    }
    if (n > 20) {
        *err = dupprintf("desktop %d is out of range", n);
        return false;
    }
    for (int i = count; i < n; i++) {
        if (!mgr_vd_create(out, err))
            return false;
    }
    return true;
}

/* Desktop index (1-based) of our window, or 0 if unknown. */
static int mgr_vd_window_index(HWND hwnd)
{
    VDM *vdm = mgr_vdm();
    GUID g, *list;
    if (!vdm || FAILED(vdm->lpVtbl->GetWindowDesktopId(vdm, hwnd, &g)))
        return 0;
    int count = mgr_vd_list(&list), idx = 0;
    for (int i = 0; i < count; i++)
        if (IsEqualGUID(&list[i], &g)) { idx = i + 1; break; }
    sfree(list);
    if (!idx && count == 0)
        idx = 1;
    return idx;
}

static bool mgr_vd_is_current(const GUID *g)
{
    GUID cur;
    return mgr_vd_current(&cur) && IsEqualGUID(&cur, g);
}

/*
 * Never let our window be the active one while it is being moved to
 * another desktop: the shell follows the active window, which would
 * switch the user's view. Give the foreground back to prevfg (or at
 * least away from us) before moving.
 */
static void mgr_give_away_foreground(HWND hwnd, HWND prevfg)
{
    if (GetForegroundWindow() != hwnd)
        return;
    if (prevfg && prevfg != hwnd && IsWindow(prevfg))
        SetForegroundWindow(prevfg);
    if (GetForegroundWindow() == hwnd) {
        /* Fall back to the shell's desktop window. */
        HWND shell = GetShellWindow();
        if (shell)
            SetForegroundWindow(shell);
    }
}

static HRESULT mgr_move_retry(HWND hwnd, const GUID *g, HWND prevfg)
{
    VDM *vdm = mgr_vdm();
    HRESULT hr = E_FAIL;
    for (int tries = 0; tries < 100; tries++) {
        mgr_give_away_foreground(hwnd, prevfg);
        hr = vdm->lpVtbl->MoveWindowToDesktop(vdm, hwnd, g);
        if (SUCCEEDED(hr))
            break;
        Sleep(20);
    }
    return hr;
}

/* Move a window to desktop n, without switching the user's view. */
static bool mgr_vd_move(HWND hwnd, int n, char **err)
{
    VDM *vdm = mgr_vdm();
    GUID g;
    if (!vdm) {
        *err = dupstr("virtual desktops not supported");
        return false;
    }
    if (!mgr_vd_resolve(n, &g, err))
        return false;
    /* Moving a window means the user wants to see it there: a minimized
     * window is restored after the move. Nothing here activates it, so
     * the user's desktop never switches and focus stays where it is. */
    if (mgr_vd_is_current(&g)) {
        HRESULT hr = vdm->lpVtbl->MoveWindowToDesktop(vdm, hwnd, &g);
        if (FAILED(hr)) {
            *err = dupprintf("MoveWindowToDesktop failed (0x%08lx)",
                             (unsigned long)hr);
            return false;
        }
        if (IsIconic(hwnd))
            ShowWindow(hwnd, SW_SHOWNOACTIVATE);
        /* on the user's desktop: on top, but without taking focus */
        SetWindowPos(hwnd, HWND_TOP, 0, 0, 0, 0,
                     SWP_NOMOVE | SWP_NOSIZE | SWP_NOACTIVATE);
        return true;
    }
    bool was_fg = (GetForegroundWindow() == hwnd);
    bool was_min = IsIconic(hwnd);
    if (was_fg && !was_min)
        ShowWindow(hwnd, SW_MINIMIZE);   /* activates the next window */
    HRESULT hr = mgr_move_retry(hwnd, &g, NULL);
    if (FAILED(hr)) {
        if (was_fg && !was_min)
            ShowWindow(hwnd, SW_SHOWNOACTIVATE);
        *err = dupprintf("MoveWindowToDesktop failed (0x%08lx)",
                         (unsigned long)hr);
        return false;
    }
    if (IsIconic(hwnd))                  /* now on the other desktop */
        ShowWindow(hwnd, SW_SHOWNOACTIVATE);
    return true;
}

/* The user's foreground window when this process started: where focus
 * goes back to if our window ever ends up with it. */
static HWND mgr_startup_fg;

bool mgr_cmdline_noactivate(const char *cmdline)
{
    mgr_startup_fg = GetForegroundWindow();
    return cmdline && strstr(cmdline, "-mgr-noactivate") != NULL;
}

/* Show without activating; never uses ShowWindow for the first show,
 * because the first ShowWindow call of a process may be overridden by
 * the launcher's STARTUPINFO (and activate the window). */
static void mgr_show_noactivate(HWND hwnd, int show, HWND prevfg)
{
    SetWindowPos(hwnd, HWND_TOP, 0, 0, 0, 0,
                 SWP_NOMOVE | SWP_NOSIZE | SWP_NOACTIVATE | SWP_SHOWWINDOW);
    switch (show) {
      case SW_MINIMIZE:
      case SW_SHOWMINIMIZED:
      case SW_SHOWMINNOACTIVE:
        ShowWindow(hwnd, SW_SHOWMINNOACTIVE);
        break;
      case SW_MAXIMIZE:
        /* SW_SHOWMAXIMIZED would activate; leave it normal-sized. */
        break;
    }
    mgr_give_away_foreground(hwnd, prevfg);
}

static void mgr_send_desktop(HWND hwnd)
{
    if (!mgr.linked)
        return;
    strbuf *sb = strbuf_new();
    put_fmt(sb, "{\"t\":\"desktop\",\"desktop\":%d}",
            mgr_vd_window_index(hwnd));
    mgr_send(sb);
}

static bool mgr_show_window_inner(HWND hwnd, int show);

static void mgr_desktop_timer(void *ctx, unsigned long now)
{
    mgr_send_desktop(mgrhost_hwnd());
}

bool mgr_show_window(HWND hwnd, int show)
{
    mgr_dbg("show_window enter desktop=%d noactivate=%d", mgr.desktop,
            (int)mgr.noactivate);
    bool ret = mgr_show_window_inner(hwnd, show);
    if (!ret) {
        ShowWindow(hwnd, show);
        SetForegroundWindow(hwnd);
    }
    /* The shell updates desktop membership asynchronously. */
    schedule_timer(700, mgr_desktop_timer, &mgr);
    schedule_timer(2500, mgr_desktop_timer, &mgr);
    return true;
}

static bool mgr_show_window_inner(HWND hwnd, int show)
{
    HWND prevfg = GetForegroundWindow();
    if (prevfg == hwnd)
        prevfg = mgr_startup_fg;

    if (mgr.desktop > 0) {
        char *err = NULL;
        GUID g;
        if (!mgr_vd_resolve(mgr.desktop, &g, &err)) {
            char *msg = dupprintf("Manager: cannot use desktop %d: %s",
                                  mgr.desktop, err);
            mgrhost_eventlog(msg);
            sfree(msg);
            sfree(err);
        } else if (!mgr_vd_is_current(&g) && mgr_vdm()) {
            /*
             * The shell only tracks windows that have been shown, so show
             * it fully transparent and non-activatable, make sure it is
             * not the foreground window, move it, then make it normal
             * again. The user's current desktop and focus are untouched.
             */
            LONG_PTR ex = GetWindowLongPtr(hwnd, GWL_EXSTYLE);
            SetWindowLongPtr(hwnd, GWL_EXSTYLE,
                             ex | WS_EX_LAYERED | WS_EX_NOACTIVATE);
            SetLayeredWindowAttributes(hwnd, 0, 0, LWA_ALPHA);
            SetWindowPos(hwnd, HWND_BOTTOM, 0, 0, 0, 0,
                         SWP_NOMOVE | SWP_NOSIZE | SWP_NOACTIVATE |
                         SWP_SHOWWINDOW);
            HRESULT hr = mgr_move_retry(hwnd, &g, prevfg);
            SetWindowLongPtr(hwnd, GWL_EXSTYLE, ex);
            SetWindowPos(hwnd, NULL, 0, 0, 0, 0,
                         SWP_NOMOVE | SWP_NOSIZE | SWP_NOZORDER |
                         SWP_NOACTIVATE | SWP_FRAMECHANGED);
            RedrawWindow(hwnd, NULL, NULL, RDW_INVALIDATE | RDW_FRAME |
                         RDW_ALLCHILDREN | RDW_UPDATENOW);
            mgr_give_away_foreground(hwnd, prevfg);
            if (FAILED(hr)) {
                char *msg = dupprintf("Manager: MoveWindowToDesktop failed "
                                      "(0x%08lx)", (unsigned long)hr);
                mgrhost_eventlog(msg);
                sfree(msg);
            }
            return true;
        }
    }
    if (mgr.noactivate) {
        mgr_show_noactivate(hwnd, show, prevfg);
        return true;
    }
    return false;
}

static void mgr_focus_window(HWND hwnd)
{
    if (IsIconic(hwnd))
        ShowWindow(hwnd, SW_RESTORE);
    else if (!IsWindowVisible(hwnd))
        ShowWindow(hwnd, SW_SHOW);
    HWND fg = GetForegroundWindow();
    DWORD fgthread = fg ? GetWindowThreadProcessId(fg, NULL) : 0;
    DWORD me = GetCurrentThreadId();
    if (fgthread && fgthread != me)
        AttachThreadInput(me, fgthread, TRUE);
    BringWindowToTop(hwnd);
    SetForegroundWindow(hwnd);
    if (fgthread && fgthread != me)
        AttachThreadInput(me, fgthread, FALSE);
}

/* ----------------------------------------------------------------------
 * Sending
 */
static void mgr_json_str(strbuf *sb, const char *s)
{
    put_byte(sb, '"');
    if (s) {
        for (; *s; s++) {
            unsigned char c = *s;
            if (c == '"' || c == '\\') {
                put_byte(sb, '\\');
                put_byte(sb, c);
            } else if (c < 0x20 || c == 0x7F) {
                put_fmt(sb, "\\u%04x", c);
            } else {
                put_byte(sb, c);
            }
        }
    }
    put_byte(sb, '"');
}

static void mgr_send(strbuf *sb)
{
    put_byte(sb, '\n');
    if (mgr.s && mgr.linked) {
        size_t backlog = sk_write(mgr.s, sb->s, sb->len);
        mgr_dbg("send %u bytes, backlog %u: %.80s", (unsigned)sb->len,
                (unsigned)backlog, sb->s);
    }
    strbuf_free(sb);
}

static void mgr_check_resize(void)
{
    Terminal *term = mgrhost_term();
    if (!term || !mgr.linked)
        return;
    int cols, rows;
    term_mgr_get_size(term, &cols, &rows);
    if (cols != mgr.last_cols || rows != mgr.last_rows) {
        mgr.last_cols = cols;
        mgr.last_rows = rows;
        strbuf *sb = strbuf_new();
        put_fmt(sb, "{\"t\":\"resize\",\"cols\":%d,\"rows\":%d}",
                    cols, rows);
        mgr_send(sb);
    }
}

/* Report size changes as they happen (resize by the manager, the user
 * dragging the window, maximize, font change), not only with output. */
static void mgr_resize_hook(Terminal *term)
{
    if (term == mgrhost_term())
        mgr_check_resize();
}

static bool mgr_output_hook(Terminal *term, const void *data, size_t len)
{
    if (mgr.displaying)
        return false;              /* our own status text: show, don't send */
    if (!mgr.linked)
        return false;
    strbuf *sb = strbuf_new();
    put_datapl(sb, PTRLEN_LITERAL("{\"t\":\"out\",\"d\":\""));
    base64_encode_bs(BinarySink_UPCAST(sb), make_ptrlen(data, len), 0);
    put_datapl(sb, PTRLEN_LITERAL("\"}"));
    mgr_send(sb);
    uint64_t off = mgr.out_total;
    mgr.out_total += len;
    if (mgr.capture) {
        /* Keep what we hide (bounded) so that whatever followed the
         * transfer can be shown when capture ends. */
        if (!mgr.swallowed) {
            mgr.swallowed = strbuf_new();
            mgr.sw_base = off;
        }
        put_data(mgr.swallowed, data, len);
        if (mgr.swallowed->len > (1 << 20)) {
            size_t drop = mgr.swallowed->len - (1 << 19);
            memmove(mgr.swallowed->u, mgr.swallowed->u + drop,
                    mgr.swallowed->len - drop);
            strbuf_shrink_to(mgr.swallowed, mgr.swallowed->len - drop);
            mgr.sw_base += drop;
        }
        return true;               /* hide transfer data from the terminal */
    }
    mgr_check_resize();
    return false;
}

/* During a transfer, keyboard input would corrupt the data stream: swallow
 * it and ask the manager to cancel the transfer instead. */
static bool mgr_input_hook(Terminal *term, const void *data, int len)
{
    if (!mgr.capture || !mgr.linked)
        return false;
    unsigned long now = GetTickCount();
    if (now - mgr.last_zcancel > 500) {
        mgr.last_zcancel = now;
        strbuf *sb = strbuf_new();
        put_datapl(sb, PTRLEN_LITERAL("{\"t\":\"zcancel\"}"));
        mgr_send(sb);
    }
    return true;
}

static void mgr_display(Terminal *term, const char *text, size_t len)
{
    mgr.displaying = true;
    term_data(term, text, len);
    mgr.displaying = false;
}

static void mgr_send_state(void)
{
    strbuf *sb = strbuf_new();
    put_datapl(sb, PTRLEN_LITERAL("{\"t\":\"state\",\"state\":"));
    mgr_json_str(sb, mgr.state);
    put_datapl(sb, PTRLEN_LITERAL(",\"msg\":"));
    mgr_json_str(sb, mgr.state_msg ? mgr.state_msg : "");
    put_byte(sb, '}');
    mgr_send(sb);
}

void mgr_set_state(const char *state, const char *msg)
{
    if (!strcmp(mgr.state, state) &&
        !strcmp(mgr.state_msg ? mgr.state_msg : "", msg ? msg : ""))
        return;
    strncpy(mgr.state, state, sizeof(mgr.state) - 1);
    mgr.state[sizeof(mgr.state) - 1] = '\0';
    sfree(mgr.state_msg);
    mgr.state_msg = msg ? dupstr(msg) : NULL;
    if (mgr.linked)
        mgr_send_state();
}

void mgr_backend_output(void)
{
    if (!strcmp(mgr.state, "connecting"))
        mgr_set_state("connected", NULL);
}

void mgr_title_changed(void)
{
    if (!mgr.linked)
        return;
    char *title = mgrhost_title_utf8();
    strbuf *sb = strbuf_new();
    put_datapl(sb, PTRLEN_LITERAL("{\"t\":\"title\",\"title\":"));
    mgr_json_str(sb, title);
    put_byte(sb, '}');
    mgr_send(sb);
    sfree(title);
}

void mgr_note_prompt(prompts_t *p)
{
    if (p == mgr.last_prompts && p->n_prompts == mgr.last_prompts_n)
        return;
    mgr.last_prompts = p;
    mgr.last_prompts_n = p->n_prompts;
    if (strcmp(mgr.state, "connected"))
        mgr_set_state("auth", p->n_prompts ? p->prompts[0]->prompt : NULL);
    if (!mgr.linked)
        return;
    strbuf *sb = strbuf_new();
    put_datapl(sb, PTRLEN_LITERAL("{\"t\":\"prompt\",\"name\":"));
    mgr_json_str(sb, p->name ? p->name : "");
    put_datapl(sb, PTRLEN_LITERAL(",\"prompts\":["));
    for (size_t i = 0; i < p->n_prompts; i++) {
        if (i) put_byte(sb, ',');
        put_datapl(sb, PTRLEN_LITERAL("{\"text\":"));
        mgr_json_str(sb, p->prompts[i]->prompt);
        put_fmt(sb, ",\"echo\":%s}",
                    p->prompts[i]->echo ? "true" : "false");
    }
    put_datapl(sb, PTRLEN_LITERAL("]}"));
    mgr_send(sb);
}

int mgr_hostkey_decision(const char *host, int port, const char *keytype,
                         const char *keystr)
{
    if (mgr.hostkey_policy == 0)
        return 0;
    int ret = check_stored_host_key(host, port, keytype, keystr);
    if (ret == 1)                      /* key not cached yet */
        return 1;
    if (ret == 2 && mgr.hostkey_policy == 2)   /* mismatch */
        return 2;
    return 0;
}

/* ----------------------------------------------------------------------
 * Command handling
 */
static void mgr_reply_ok(const char *id, const char *extra)
{
    strbuf *sb = strbuf_new();
    put_fmt(sb, "{\"t\":\"resp\",\"id\":%s,\"ok\":true%s%s}", id,
                extra ? "," : "", extra ? extra : "");
    mgr_send(sb);
}

static void mgr_reply_err(const char *id, const char *err)
{
    strbuf *sb = strbuf_new();
    put_fmt(sb, "{\"t\":\"resp\",\"id\":%s,\"ok\":false,\"error\":", id);
    mgr_json_str(sb, err);
    put_byte(sb, '}');
    mgr_send(sb);
}

static void mgr_win_info(strbuf *sb)
{
    HWND hwnd = mgrhost_hwnd();
    RECT r;
    GetWindowRect(hwnd, &r);
    put_fmt(sb, "\"window\":{\"hwnd\":%llu,\"visible\":%s,"
                "\"minimized\":%s,\"maximized\":%s,\"foreground\":%s,"
                "\"desktop\":%d,\"x\":%ld,\"y\":%ld,\"w\":%ld,\"h\":%ld}",
                (unsigned long long)(uintptr_t)hwnd,
                IsWindowVisible(hwnd) ? "true" : "false",
                IsIconic(hwnd) ? "true" : "false",
                IsZoomed(hwnd) ? "true" : "false",
                GetForegroundWindow() == hwnd ? "true" : "false",
                mgr_vd_window_index(hwnd),
                r.left, r.top, r.right - r.left, r.bottom - r.top);
}

static const struct { const char *name; SessionSpecialCode code; }
mgr_specials[] = {
    {"break", SS_BRK}, {"eof", SS_EOF}, {"ayt", SS_AYT},
    {"synch", SS_SYNCH}, {"ec", SS_EC}, {"el", SS_EL}, {"ga", SS_GA},
    {"nop", SS_NOP}, {"abort", SS_ABORT}, {"ao", SS_AO}, {"ip", SS_IP},
    {"susp", SS_SUSP}, {"eor", SS_EOR}, {"eol", SS_EOL},
    {"ping", SS_PING}, {"rekey", SS_REKEY},
};

/* ----------------------------------------------------------------------
 * Agent access consent. Before an agent may read or control a window
 * the user opened, the manager asks here. The question is shown on a
 * worker thread, so this window keeps working and the box appears on
 * the desktop the user is on; the answer reaches the main thread
 * through a handle wait. The box has no time limit of its own: the
 * manager withdraws it ("cancelask") when the agent's request times out
 * or the agent goes away.
 */
/* Text for a read-only edit control, which wants CRLF line ends. */
static wchar_t *mgr_dialog_text(const char *text)
{
    strbuf *t = strbuf_new();
    for (const char *p = text; *p; p++) {
        if (*p == '\n')
            put_byte(t, '\r');
        put_byte(t, *p);
    }
    wchar_t *w = dup_mb_to_wc(CP_UTF8, t->s);
    strbuf_free(t);
    return w;
}

static struct {
    bool active;
    char *reply_id;
    char *cancel_id;      /* pending "cancelask": answered once closed */
    wchar_t *text;
    int result;           /* IDYES allow, IDNO deny, IDCANCEL withdrawn */
    HANDLE thread, done;
    HandleWait *hw;
} mgr_ask;

/*
 * The boxes that ask the user to decide (agent access, human review)
 * come up in front of whatever the user is doing, so the user may be
 * typing or clicking at that moment. Nothing they were doing may answer
 * them:
 *   - no keyboard path to an answer: the buttons have no accelerators,
 *     no default button and no tab stops, the focus starts on the
 *     read-only text, Enter and Esc do nothing, and neither do Alt+F4
 *     or the keyboard system menu;
 *   - for the first second the buttons and the close box are disabled,
 *     which also tells the user to stop and look.
 * After that a click answers; closing with the mouse means no.
 */
#define MGR_GUARD_MS 1000
#define MGR_GUARD_TIMER 2

static void mgr_guard_enable(HWND dlg, const int *ids, size_t n, bool on)
{
    for (size_t i = 0; i < n; i++)
        EnableWindow(GetDlgItem(dlg, ids[i]), on);
    EnableMenuItem(GetSystemMenu(dlg, FALSE), SC_CLOSE,
                   MF_BYCOMMAND | (on ? MF_ENABLED : MF_GRAYED));
}

static void mgr_guard_start(HWND dlg, const int *ids, size_t n, int focus)
{
    mgr_guard_enable(dlg, ids, n, false);
    SetFocus(GetDlgItem(dlg, focus));
    SetTimer(dlg, MGR_GUARD_TIMER, MGR_GUARD_MS, NULL);
}

/* WM_TIMER: true if it was the guard's timer (the buttons now work). */
static bool mgr_guard_timer(HWND dlg, WPARAM id, const int *ids, size_t n)
{
    if (id != MGR_GUARD_TIMER)
        return false;
    KillTimer(dlg, MGR_GUARD_TIMER);
    mgr_guard_enable(dlg, ids, n, true);
    return true;
}

/* A button's WM_COMMAND counts only once the buttons work. */
static bool mgr_guard_open(HWND dlg, int id)
{
    return IsWindowEnabled(GetDlgItem(dlg, id));
}

/* WM_SYSCOMMAND: 1 if the user closed the box with the mouse (once it
 * works), 0 if the command is swallowed, -1 for the default handling. */
static int mgr_guard_syscommand(HWND dlg, WPARAM wp, LPARAM lp, int button)
{
    UINT cmd = wp & 0xFFF0;
    if (cmd == SC_KEYMENU)                 /* Alt, F10, Alt+Space */
        return 0;
    if (cmd != SC_CLOSE)
        return -1;
    bool keyboard = lp == 0 || lp == -1 || (GetKeyState(VK_MENU) & 0x8000);
    return !keyboard && mgr_guard_open(dlg, button) ? 1 : 0;
}

/* The time limit is shown under the question: a progress bar going from
 * full to empty, with the time left below it. The deadline
 * (GetTickCount64) and the span the full bar stands for come from
 * askcontrol, and askdeadline moves them when another waiting request
 * has a later limit. */
static volatile LONG mgr_ask_cancel;
static volatile LONGLONG mgr_ask_deadline, mgr_ask_span;
static int mgr_ask_last_secs;

static void mgr_ask_update_progress(HWND dlg)
{
    LONGLONG deadline = InterlockedCompareExchange64(&mgr_ask_deadline, 0, 0);
    LONGLONG span = InterlockedCompareExchange64(&mgr_ask_span, 0, 0);
    if (span <= 0)
        return;
    LONGLONG left = deadline - (LONGLONG)GetTickCount64();
    if (left < 0)
        left = 0;
    int pos = (int)(left * 1000 / span);
    if (pos > 1000)
        pos = 1000;
    SendDlgItemMessage(dlg, IDC_MA_BAR, PBM_SETPOS, pos, 0);
    int secs = (int)((left + 999) / 1000);
    if (secs != mgr_ask_last_secs) {
        wchar_t buf[64];
        mgr_ask_last_secs = secs;
        _snwprintf(buf, lenof(buf), L"Time left: %d:%02d", secs / 60, secs % 60);
        buf[lenof(buf) - 1] = L'\0';
        SetDlgItemTextW(dlg, IDC_MA_LEFT, buf);
    }
}

static const int mgr_ask_buttons[] = { IDC_MA_ALLOW, IDC_MA_DENY };
static int mgr_ask_white;          /* height of the white part, pixels */

static int mgr_dlu(HWND dlg, int x, int y)
{
    RECT r = { 0, 0, x, y };
    MapDialogRect(dlg, &r);
    return x ? r.right : r.bottom;
}

/* Size the box to its text, like a message box: question icon and
 * text (no frame, no scroll bar, not selectable) on white, then the
 * progress bar and the time left, then the buttons on a grey band. */
static void mgr_ask_layout(HWND dlg, bool bar)
{
    HWND icon = GetDlgItem(dlg, IDC_MA_ICON);
    HWND text = GetDlgItem(dlg, IDC_MA_TEXT);
    RECT cr;
    GetClientRect(dlg, &cr);
    int W = cr.right, mx = mgr_dlu(dlg, 10, 0), my = mgr_dlu(dlg, 0, 10);
    UINT flags = SWP_NOZORDER | SWP_NOACTIVATE;

    int icw = GetSystemMetrics(SM_CXICON), ich = GetSystemMetrics(SM_CYICON);
    SendMessage(icon, STM_SETICON, (WPARAM)LoadIcon(NULL, IDI_QUESTION), 0);
    SetWindowPos(icon, NULL, mx, my, icw, ich, flags);

    int tx = mx + icw + mgr_dlu(dlg, 8, 0), tw = W - tx - mx;
    HDC dc = GetDC(text);
    HGDIOBJ old = SelectObject(dc, (HFONT)SendMessage(text, WM_GETFONT, 0, 0));
    RECT tr = { 0, 0, tw, 0 };
    DrawTextW(dc, mgr_ask.text, -1, &tr,
              DT_CALCRECT | DT_WORDBREAK | DT_EXPANDTABS | DT_NOPREFIX);
    TEXTMETRIC tm;
    GetTextMetrics(dc, &tm);
    SelectObject(dc, old);
    ReleaseDC(text, dc);
    SetWindowPos(text, NULL, tx, my, tw, tr.bottom, flags);
    int y = my + tr.bottom;

    if (bar) {
        int lh = tm.tmHeight + tm.tmExternalLeading;
        y += mgr_dlu(dlg, 0, 8);
        SetWindowPos(GetDlgItem(dlg, IDC_MA_BAR), NULL, tx, y, tw,
                     mgr_dlu(dlg, 0, 8), flags);
        y += mgr_dlu(dlg, 0, 12);
        SetWindowPos(GetDlgItem(dlg, IDC_MA_LEFT), NULL, tx, y, tw, lh, flags);
        y += lh;
    }
    if (y < my + ich)
        y = my + ich;
    y += my;
    mgr_ask_white = y;

    int bw = mgr_dlu(dlg, 50, 0), bh = mgr_dlu(dlg, 0, 14);
    int pad = mgr_dlu(dlg, 0, 7), gap = mgr_dlu(dlg, 6, 0);
    int by = y + pad;
    SetWindowPos(GetDlgItem(dlg, IDC_MA_DENY), NULL, W - mx - bw, by,
                 bw, bh, flags);
    SetWindowPos(GetDlgItem(dlg, IDC_MA_ALLOW), NULL,
                 W - mx - 2 * bw - gap, by, bw, bh, flags);
    int H = by + bh + pad;

    RECT wr;
    GetWindowRect(dlg, &wr);
    int ww = wr.right - wr.left, wh = wr.bottom - wr.top - cr.bottom + H;
    MONITORINFO mi;
    mi.cbSize = sizeof(mi);
    GetMonitorInfo(MonitorFromWindow(dlg, MONITOR_DEFAULTTONEAREST), &mi);
    SetWindowPos(dlg, NULL,
                 (mi.rcWork.left + mi.rcWork.right - ww) / 2,
                 (mi.rcWork.top + mi.rcWork.bottom - wh) / 2,
                 ww, wh, flags);
}

static INT_PTR CALLBACK mgr_ask_proc(HWND dlg, UINT msg, WPARAM wp, LPARAM lp)
{
    switch (msg) {
      case WM_INITDIALOG: {
        bool bar = InterlockedCompareExchange64(&mgr_ask_span, 0, 0) > 0;
        SetDlgItemTextW(dlg, IDC_MA_TEXT, mgr_ask.text);
        if (bar) {
            SendDlgItemMessage(dlg, IDC_MA_BAR, PBM_SETRANGE32, 0, 1000);
            mgr_ask_last_secs = -1;
            mgr_ask_update_progress(dlg);
        } else {
            ShowWindow(GetDlgItem(dlg, IDC_MA_BAR), SW_HIDE);
            ShowWindow(GetDlgItem(dlg, IDC_MA_LEFT), SW_HIDE);
        }
        mgr_ask_layout(dlg, bar);
        /* It needs an answer, so it comes up in front of whatever the
         * user is doing (this process is in the background, so the
         * foreground lock has to be got round; see mgr_focus_window). */
        mgr_guard_start(dlg, mgr_ask_buttons, lenof(mgr_ask_buttons),
                        IDC_MA_FOCUS);  /* before it is shown */
        SetWindowPos(dlg, HWND_TOPMOST, 0, 0, 0, 0,
                     SWP_NOMOVE | SWP_NOSIZE | SWP_SHOWWINDOW);
        mgr_focus_window(dlg);
        SetFocus(GetDlgItem(dlg, IDC_MA_FOCUS));
        SetTimer(dlg, 1, 50, NULL);
        return FALSE;                  /* we set the focus */
      }
      case WM_ERASEBKGND: {
        HDC dc = (HDC)wp;
        RECT r;
        GetClientRect(dlg, &r);
        FillRect(dc, &r, GetSysColorBrush(COLOR_3DFACE));
        r.bottom = mgr_ask_white;
        FillRect(dc, &r, GetSysColorBrush(COLOR_WINDOW));
        SetWindowLongPtr(dlg, DWLP_MSGRESULT, TRUE);
        return TRUE;
      }
      case WM_CTLCOLORSTATIC: {
        int id = GetDlgCtrlID((HWND)lp);
        if (id == IDC_MA_TEXT || id == IDC_MA_LEFT || id == IDC_MA_ICON ||
            id == IDC_MA_FOCUS) {
            SetBkMode((HDC)wp, TRANSPARENT);
            SetTextColor((HDC)wp, GetSysColor(COLOR_WINDOWTEXT));
            return (INT_PTR)GetSysColorBrush(COLOR_WINDOW);
        }
        break;
      }
      case WM_CLOSE:                   /* only the mouse closes it: */
        return TRUE;                   /* see WM_SYSCOMMAND */
      case WM_TIMER:
        if (mgr_guard_timer(dlg, wp, mgr_ask_buttons,
                            lenof(mgr_ask_buttons)))
            return TRUE;
        if (InterlockedCompareExchange(&mgr_ask_cancel, 0, 0))
            EndDialog(dlg, IDCANCEL);  /* the manager withdrew it */
        else
            mgr_ask_update_progress(dlg);
        return TRUE;
      case WM_SYSCOMMAND:
        switch (mgr_guard_syscommand(dlg, wp, lp, IDC_MA_DENY)) {
          case 1: EndDialog(dlg, IDNO); return TRUE;
          case 0: SetWindowLongPtr(dlg, DWLP_MSGRESULT, 0); return TRUE;
        }
        break;
      case WM_COMMAND:
        /* IDOK/IDCANCEL (Enter, Esc) are ignored on purpose. */
        switch (LOWORD(wp)) {
          case IDC_MA_ALLOW:
            if (mgr_guard_open(dlg, IDC_MA_ALLOW))
                EndDialog(dlg, IDYES);
            return TRUE;
          case IDC_MA_DENY:
            if (mgr_guard_open(dlg, IDC_MA_DENY))
                EndDialog(dlg, IDNO);
            return TRUE;
        }
        return TRUE;
      case WM_DESTROY:
        KillTimer(dlg, 1);
        KillTimer(dlg, MGR_GUARD_TIMER);
        break;
    }
    return FALSE;
}

static DWORD WINAPI mgr_ask_thread(LPVOID param)
{
    INT_PTR r = DialogBoxParamW(hinst, MAKEINTRESOURCEW(IDD_MGR_ASK),
                                NULL, mgr_ask_proc, 0);
    mgr_ask.result = (r == IDYES || r == IDNO) ? (int)r : IDCANCEL;
    SetEvent(mgr_ask.done);
    return 0;
}

static void mgr_ask_finished(void *ctx)
{
    const char *decision = mgr_ask.result == IDYES ? "allow" :
        mgr_ask.result == IDNO ? "deny" : "cancelled";
    if (mgr_ask.result == IDYES)
        mgr.agentctl = true;
    char *extra = dupprintf("\"decision\":\"%s\"", decision);
    mgr_reply_ok(mgr_ask.reply_id, extra);
    if (mgr_ask.cancel_id)                /* the box is gone now */
        mgr_reply_ok(mgr_ask.cancel_id, extra);
    sfree(extra);
    delete_handle_wait(mgr_ask.hw);
    WaitForSingleObject(mgr_ask.thread, INFINITE);
    CloseHandle(mgr_ask.thread);
    CloseHandle(mgr_ask.done);
    sfree(mgr_ask.reply_id);
    sfree(mgr_ask.cancel_id);
    sfree(mgr_ask.text);
    memset(&mgr_ask, 0, sizeof(mgr_ask));
    InterlockedExchange(&mgr_ask_cancel, 0);
    InterlockedExchange64(&mgr_ask_span, 0);
}

static void mgr_ask_set_deadline(DWORD ms)
{
    InterlockedExchange64(&mgr_ask_deadline, (LONGLONG)GetTickCount64() + ms);
    InterlockedExchange64(&mgr_ask_span, ms);   /* the bar starts full */
}

/* askcontrol <text> [timeout_ms]: replies {"decision": allow|deny|
 * cancelled} once the user has answered or the question was withdrawn.
 * timeout_ms is when the manager will withdraw it (shown as a bar). */
static void mgr_ask_start(const char *id, const char *text, DWORD timeout)
{
    if (mgr.agentctl) {
        mgr_reply_ok(id, "\"decision\":\"allow\"");
        return;
    }
    if (mgr_ask.active) {
        mgr_reply_err(id, "an access request is already shown");
        return;
    }
    InterlockedExchange(&mgr_ask_cancel, 0);
    mgr_ask.active = true;
    mgr_ask.reply_id = dupstr(id);
    mgr_ask.text = mgr_dialog_text(text);
    if (timeout)
        mgr_ask_set_deadline(timeout);
    else
        InterlockedExchange64(&mgr_ask_span, 0);
    mgr_ask.done = CreateEvent(NULL, TRUE, FALSE, NULL);
    mgr_ask.hw = add_handle_wait(mgr_ask.done, mgr_ask_finished, NULL);
    mgr_ask.thread = CreateThread(NULL, 0, mgr_ask_thread, NULL, 0, NULL);
}

/* cancelask: withdraw the question shown by askcontrol, if any. The
 * reply comes once the box is closed (so a new askcontrol can follow at
 * once) and carries the decision, which is the user's answer if they
 * clicked just before the box was withdrawn. */
static void mgr_ask_cancel_cmd(const char *id)
{
    if (!mgr_ask.active) {
        mgr_reply_ok(id, "\"decision\":\"none\"");
        return;
    }
    if (mgr_ask.cancel_id) {
        mgr_reply_ok(mgr_ask.cancel_id, "\"decision\":\"cancelled\"");
        sfree(mgr_ask.cancel_id);
    }
    mgr_ask.cancel_id = dupstr(id);
    InterlockedExchange(&mgr_ask_cancel, 1);
}

/* askdeadline <timeout_ms>: the question now stays this long (another
 * waiting request has a later limit). */
static void mgr_ask_deadline_cmd(const char *id, DWORD timeout)
{
    if (mgr_ask.active && timeout &&
        InterlockedCompareExchange64(&mgr_ask_span, 0, 0) > 0)
        mgr_ask_set_deadline(timeout);
    mgr_reply_ok(id, NULL);
}

/* ----------------------------------------------------------------------
 * Human review. A reviewer agent that cannot judge an agent's input (or
 * finds it risky but reasonable) asks the user. The dialog shows what
 * would be typed and the reviewer's question, takes an optional note,
 * and counts down to the deadline; no answer means reject. Once the user
 * starts writing a note (clicks or tabs into it) the countdown stops for
 * good, and the manager is told ({"t":"humanwriting"}) so that its own
 * limits wait too. It runs on a worker thread like the consent box, and
 * is brought to the front the same way. The manager can withdraw it
 * ("cancelhuman").
 *
 * humanreview <text> <timeout_ms>: replies {"decision": approve|reject|
 * timeout|cancelled, "note": "..."} once closed.
 */
static struct {
    bool active;
    char *reply_id, *cancel_id;
    wchar_t *text;
    ULONGLONG deadline, span;
    int result;           /* 1 approve, 2 reject, 3 timeout, 4 cancelled */
    wchar_t *note;        /* set by the dialog thread */
    bool writing;         /* dialog thread: the user is writing a note */
    HANDLE thread, done, writing_ev;
    HandleWait *hw, *writing_hw;
} mgr_hr;
static volatile LONG mgr_hr_cancel;

static void mgr_hr_writing(void *ctx)   /* main thread */
{
    strbuf *sb = strbuf_new();
    put_datapl(sb, PTRLEN_LITERAL("{\"t\":\"humanwriting\"}"));
    mgr_send(sb);
    delete_handle_wait(mgr_hr.writing_hw);
    mgr_hr.writing_hw = NULL;
}

static void mgr_hr_update(HWND dlg)
{
    if (mgr_hr.writing)
        return;
    LONGLONG left = (LONGLONG)(mgr_hr.deadline - GetTickCount64());
    if (left < 0)
        left = 0;
    int pos = mgr_hr.span ? (int)(left * 1000 / (LONGLONG)mgr_hr.span) : 0;
    SendDlgItemMessage(dlg, IDC_MR_BAR, PBM_SETPOS, pos > 1000 ? 1000 : pos, 0);
    int secs = (int)((left + 999) / 1000);
    wchar_t buf[96];
    _snwprintf(buf, lenof(buf), L"Time left: %d:%02d  (no answer rejects the input)",
               secs / 60, secs % 60);
    buf[lenof(buf) - 1] = L'\0';
    SetDlgItemTextW(dlg, IDC_MR_LEFT, buf);
}

static void mgr_hr_take_note(HWND dlg)
{
    HWND e = GetDlgItem(dlg, IDC_MR_NOTE);
    int n = GetWindowTextLengthW(e);
    wchar_t *w = snewn(n + 1, wchar_t);
    GetWindowTextW(e, w, n + 1);
    w[n] = L'\0';
    sfree(mgr_hr.note);
    mgr_hr.note = w;
}

static const int mgr_hr_buttons[] = { IDC_MR_APPROVE, IDC_MR_REJECT };

static INT_PTR CALLBACK mgr_hr_proc(HWND dlg, UINT msg, WPARAM wp, LPARAM lp)
{
    switch (msg) {
      case WM_INITDIALOG:
        SetDlgItemTextW(dlg, IDC_MR_TEXT, mgr_hr.text);
        SendDlgItemMessage(dlg, IDC_MR_BAR, PBM_SETRANGE32, 0, 1000);
        mgr_hr_update(dlg);
        SetTimer(dlg, 1, 200, NULL);
        /* Focus on the read-only text, not the note: going into the
         * note is the user's own step, and it stops the countdown. */
        mgr_guard_start(dlg, mgr_hr_buttons, lenof(mgr_hr_buttons),
                        IDC_MR_TEXT);  /* before it is shown */
        SetWindowPos(dlg, HWND_TOPMOST, 0, 0, 0, 0,
                     SWP_NOMOVE | SWP_NOSIZE | SWP_SHOWWINDOW);
        mgr_focus_window(dlg);
        SetFocus(GetDlgItem(dlg, IDC_MR_TEXT));
        return FALSE;                  /* we set the focus */
      case WM_TIMER:
        if (mgr_guard_timer(dlg, wp, mgr_hr_buttons, lenof(mgr_hr_buttons)))
            return TRUE;
        if (InterlockedCompareExchange(&mgr_hr_cancel, 0, 0)) {
            EndDialog(dlg, 4);
        } else if (!mgr_hr.writing && GetTickCount64() >= mgr_hr.deadline) {
            mgr_hr_take_note(dlg);
            EndDialog(dlg, 3);
        } else {
            mgr_hr_update(dlg);
        }
        return TRUE;
      case WM_COMMAND:
        if (LOWORD(wp) == IDC_MR_NOTE && !mgr_hr.writing &&
            (HIWORD(wp) == EN_SETFOCUS || HIWORD(wp) == EN_CHANGE)) {
            mgr_hr.writing = true;
            ShowWindow(GetDlgItem(dlg, IDC_MR_BAR), SW_HIDE);
            SetDlgItemTextW(dlg, IDC_MR_LEFT,
                L"Timer stopped while you write. Approve or Reject when ready.");
            SetEvent(mgr_hr.writing_ev);
            return TRUE;
        }
        /* IDOK/IDCANCEL (Enter, Esc) are ignored on purpose. */
        switch (LOWORD(wp)) {
          case IDC_MR_APPROVE:
            if (mgr_guard_open(dlg, IDC_MR_APPROVE)) {
                mgr_hr_take_note(dlg);
                EndDialog(dlg, 1);
            }
            return TRUE;
          case IDC_MR_REJECT:
            if (mgr_guard_open(dlg, IDC_MR_REJECT)) {
                mgr_hr_take_note(dlg);
                EndDialog(dlg, 2);
            }
            return TRUE;
          case IDOK:
          case IDCANCEL:
            return TRUE;
        }
        break;
      case WM_SYSCOMMAND:
        switch (mgr_guard_syscommand(dlg, wp, lp, IDC_MR_REJECT)) {
          case 1:                       /* the close box: reject */
            mgr_hr_take_note(dlg);
            EndDialog(dlg, 2);
            return TRUE;
          case 0:
            SetWindowLongPtr(dlg, DWLP_MSGRESULT, 0);
            return TRUE;
        }
        break;
      case WM_DESTROY:
        KillTimer(dlg, 1);
        KillTimer(dlg, MGR_GUARD_TIMER);
        break;
    }
    return FALSE;
}

static DWORD WINAPI mgr_hr_thread(LPVOID param)
{
    INT_PTR r = DialogBoxParamW(hinst, MAKEINTRESOURCEW(IDD_MGR_HUMANREVIEW),
                                NULL, mgr_hr_proc, 0);
    mgr_hr.result = r > 0 ? (int)r : 4;
    SetEvent(mgr_hr.done);
    return 0;
}

static void mgr_hr_finished(void *ctx)
{
    static const char *const names[] = {
        "cancelled", "approve", "reject", "timeout", "cancelled" };
    int r = mgr_hr.result >= 1 && mgr_hr.result <= 4 ? mgr_hr.result : 4;
    strbuf *sb = strbuf_new();
    put_fmt(sb, "\"decision\":\"%s\",\"note\":", names[r]);
    char *note = encode_wide_string_as_utf8(mgr_hr.note ? mgr_hr.note : L"");
    mgr_json_str(sb, note);
    sfree(note);
    mgr_reply_ok(mgr_hr.reply_id, sb->s);
    if (mgr_hr.cancel_id)
        mgr_reply_ok(mgr_hr.cancel_id, sb->s);
    strbuf_free(sb);
    delete_handle_wait(mgr_hr.hw);
    if (mgr_hr.writing_hw)
        delete_handle_wait(mgr_hr.writing_hw);
    WaitForSingleObject(mgr_hr.thread, INFINITE);
    CloseHandle(mgr_hr.thread);
    CloseHandle(mgr_hr.done);
    CloseHandle(mgr_hr.writing_ev);
    sfree(mgr_hr.reply_id);
    sfree(mgr_hr.cancel_id);
    sfree(mgr_hr.text);
    sfree(mgr_hr.note);
    memset(&mgr_hr, 0, sizeof(mgr_hr));
    InterlockedExchange(&mgr_hr_cancel, 0);
}

static void mgr_hr_start(const char *id, const char *text, DWORD timeout)
{
    if (mgr_hr.active) {
        mgr_reply_err(id, "a human review is already shown in this window");
        return;
    }
    if (!timeout)
        timeout = 300000;
    InterlockedExchange(&mgr_hr_cancel, 0);
    mgr_hr.active = true;
    mgr_hr.reply_id = dupstr(id);
    mgr_hr.text = mgr_dialog_text(text);
    mgr_hr.span = timeout;
    mgr_hr.deadline = GetTickCount64() + timeout;
    mgr_hr.done = CreateEvent(NULL, TRUE, FALSE, NULL);
    mgr_hr.hw = add_handle_wait(mgr_hr.done, mgr_hr_finished, NULL);
    mgr_hr.writing_ev = CreateEvent(NULL, TRUE, FALSE, NULL);
    mgr_hr.writing_hw = add_handle_wait(mgr_hr.writing_ev, mgr_hr_writing, NULL);
    mgr_hr.thread = CreateThread(NULL, 0, mgr_hr_thread, NULL, 0, NULL);
}

/* cancelhuman: withdraw the human review (answered once it is closed). */
static void mgr_hr_cancel_cmd(const char *id)
{
    if (!mgr_hr.active) {
        mgr_reply_ok(id, "\"decision\":\"none\"");
        return;
    }
    if (mgr_hr.cancel_id) {
        mgr_reply_ok(mgr_hr.cancel_id, "\"decision\":\"cancelled\"");
        sfree(mgr_hr.cancel_id);
    }
    mgr_hr.cancel_id = dupstr(id);
    InterlockedExchange(&mgr_hr_cancel, 1);
}

/* ----------------------------------------------------------------------
 * File chooser for uploads started from the terminal (remote "rz").
 * pickfiles <title> replies {"files":[...]} (empty if cancelled).
 */
static struct {
    bool active;
    char *reply_id;
    wchar_t *title;
    strbuf *result;
    HANDLE thread, done;
    HandleWait *hw;
} mgr_pick;

static void mgr_json_wstr(strbuf *sb, const wchar_t *w)
{
    int n = WideCharToMultiByte(CP_UTF8, 0, w, -1, NULL, 0, NULL, NULL);
    char *u = snewn(n > 0 ? n : 1, char);
    u[0] = '\0';
    if (n > 0)
        WideCharToMultiByte(CP_UTF8, 0, w, -1, u, n, NULL, NULL);
    mgr_json_str(sb, u);
    sfree(u);
}

static DWORD WINAPI mgr_pick_thread(LPVOID param)
{
    static wchar_t buf[65536];
    CoInitializeEx(NULL, COINIT_APARTMENTTHREADED);
    buf[0] = L'\0';
    OPENFILENAMEW ofn;
    memset(&ofn, 0, sizeof(ofn));
    ofn.lStructSize = sizeof(ofn);
    ofn.lpstrFile = buf;
    ofn.nMaxFile = lenof(buf);
    ofn.lpstrTitle = mgr_pick.title;
    ofn.lpstrFilter = L"All files\0*.*\0";
    ofn.Flags = OFN_ALLOWMULTISELECT | OFN_EXPLORER | OFN_FILEMUSTEXIST |
        OFN_PATHMUSTEXIST | OFN_NOCHANGEDIR | OFN_HIDEREADONLY;
    strbuf *sb = strbuf_new();
    put_datapl(sb, PTRLEN_LITERAL("\"files\":["));
    if (GetOpenFileNameW(&ofn)) {
        const wchar_t *dir = buf;
        const wchar_t *p = buf + wcslen(buf) + 1;
        if (!*p) {
            mgr_json_wstr(sb, dir);            /* one file: full path */
        } else {
            bool first = true;
            for (; *p; p += wcslen(p) + 1) {
                size_t n = wcslen(dir) + wcslen(p) + 2;
                wchar_t *full = snewn(n, wchar_t);
                swprintf(full, n, L"%ls\\%ls", dir, p);
                if (!first)
                    put_byte(sb, ',');
                first = false;
                mgr_json_wstr(sb, full);
                sfree(full);
            }
        }
    }
    put_byte(sb, ']');
    mgr_pick.result = sb;
    CoUninitialize();
    SetEvent(mgr_pick.done);
    return 0;
}

static void mgr_pick_finished(void *ctx)
{
    mgr_reply_ok(mgr_pick.reply_id, mgr_pick.result->s);
    strbuf_free(mgr_pick.result);
    delete_handle_wait(mgr_pick.hw);
    WaitForSingleObject(mgr_pick.thread, INFINITE);
    CloseHandle(mgr_pick.thread);
    CloseHandle(mgr_pick.done);
    sfree(mgr_pick.reply_id);
    sfree(mgr_pick.title);
    memset(&mgr_pick, 0, sizeof(mgr_pick));
}

static void mgr_restart_cb(void *ctx)
{
    mgrhost_restart(ctx != NULL);
}

static void mgr_disconnect_cb(void *ctx)
{
    mgrhost_disconnect();
}

static void mgr_handle_command(int argc, strbuf **argv)
{
    const char *id = argv[0]->s;
    for (const char *c = id; *c; c++)
        if (!isdigit((unsigned char)*c))
            return;                    /* malformed: ignore */
    if (argc < 2 || !*id)
        return;
    const char *cmd = argv[1]->s;
    Terminal *term = mgrhost_term();
    Backend *be = mgrhost_backend();
    HWND hwnd = mgrhost_hwnd();

    if (!strcmp(cmd, "ping")) {
        mgr_reply_ok(id, NULL);
    } else if (!strcmp(cmd, "welcome")) {
        /* handled in line processing */
    } else if (!strcmp(cmd, "snap")) {
        int sb_lines = argc > 2 ? atoi(argv[2]->s) : 0;
        bool attrs = argc > 3 && atoi(argv[3]->s);
        strbuf *sb = strbuf_new();
        put_fmt(sb, "{\"t\":\"resp\",\"id\":%s,\"ok\":true,\"screen\":",
                    id);
        term_mgr_snapshot(term, sb, sb_lines, attrs);
        char *title = mgrhost_title_utf8();
        put_datapl(sb, PTRLEN_LITERAL(",\"title\":"));
        mgr_json_str(sb, title);
        sfree(title);
        put_datapl(sb, PTRLEN_LITERAL(",\"state\":"));
        mgr_json_str(sb, mgr.state);
        put_byte(sb, '}');
        mgr_send(sb);
        mgr_check_resize();
    } else if (!strcmp(cmd, "text") || !strcmp(cmd, "raw") ||
               !strcmp(cmd, "paste")) {
        if (argc < 3) {
            mgr_reply_err(id, "missing data");
            return;
        }
        if (!be || mgrhost_session_closed()) {
            mgr_reply_err(id, "session is not active");
            return;
        }
        if (!strcmp(cmd, "text")) {
            term_keyinput(term, CP_UTF8, argv[2]->s, argv[2]->len);
        } else if (!strcmp(cmd, "raw")) {
            term_keyinput(term, -1, argv[2]->s, argv[2]->len);
        } else {
            wchar_t *w = dup_mb_to_wc(CP_UTF8, argv[2]->s);
            term_do_paste(term, w, wcslen(w));
            sfree(w);
        }
        mgr_reply_ok(id, NULL);
    } else if (!strcmp(cmd, "key")) {
        if (!be || mgrhost_session_closed()) {
            mgr_reply_err(id, "session is not active");
            return;
        }
        /* Validate all keys first so that a typo sends nothing. */
        strbuf *out = strbuf_new();
        for (int i = 2; i < argc; i++) {
            const char *k = argv[i]->s;
            bool special = false;
            for (size_t j = 0; j < lenof(mgr_specials); j++)
                if (!stricmp(k, mgr_specials[j].name))
                    special = true;
            if (special) {
                put_byte(out, 0);      /* marker; handled below */
                continue;
            }
            char buf[64];
            int len = term_mgr_format_key(
                term, k, conf_get_bool(mgrhost_conf(), CONF_bksp_is_delete),
                buf);
            if (len < 0) {
                char *e = dupprintf("unknown key name '%s'", k);
                mgr_reply_err(id, e);
                sfree(e);
                strbuf_free(out);
                return;
            }
        }
        strbuf_free(out);
        for (int i = 2; i < argc; i++) {
            const char *k = argv[i]->s;
            bool done = false;
            for (size_t j = 0; j < lenof(mgr_specials); j++) {
                if (!stricmp(k, mgr_specials[j].name)) {
                    backend_special(be, mgr_specials[j].code, 0);
                    done = true;
                    break;
                }
            }
            if (done)
                continue;
            char buf[64];
            int len = term_mgr_format_key(
                term, k, conf_get_bool(mgrhost_conf(), CONF_bksp_is_delete),
                buf);
            term_keyinput(term, -1, buf, len);
        }
        mgr_reply_ok(id, NULL);
    } else if (!strcmp(cmd, "win")) {
        const char *act = argc > 2 ? argv[2]->s : "info";
        /* Only "focus" may activate the window (and thereby switch the
         * user's virtual desktop); everything else stays in the
         * background. */
        if (!strcmp(act, "show") || !strcmp(act, "restore")) {
            ShowWindow(hwnd, IsIconic(hwnd) ? SW_SHOWNOACTIVATE :
                       SW_SHOWNA);
        } else if (!strcmp(act, "hide")) {
            ShowWindow(hwnd, SW_HIDE);
        } else if (!strcmp(act, "minimize")) {
            ShowWindow(hwnd, SW_SHOWMINNOACTIVE);
        } else if (!strcmp(act, "maximize")) {
            VDM *vdm = mgr_vdm();
            BOOL here = TRUE;
            if (vdm)
                vdm->lpVtbl->IsWindowOnCurrentVirtualDesktop(vdm, hwnd,
                                                             &here);
            if (!here) {
                mgr_reply_err(id, "window is on another virtual desktop; "
                              "maximizing would switch the user's view "
                              "(use action=focus to go there)");
                return;
            }
            HWND prevfg = GetForegroundWindow();
            ShowWindow(hwnd, SW_SHOWMAXIMIZED);
            if (prevfg != hwnd)
                mgr_give_away_foreground(hwnd, prevfg);
        } else if (!strcmp(act, "focus")) {
            mgr_focus_window(hwnd);
        } else if (!strcmp(act, "desktop")) {
            int n = argc > 3 ? atoi(argv[3]->s) : 0;
            char *err = NULL;
            if (n < 1) {
                mgr_reply_err(id, "desktop number required");
                return;
            }
            if (!IsWindowVisible(hwnd))
                ShowWindow(hwnd, SW_SHOWNOACTIVATE);
            if (!mgr_vd_move(hwnd, n, &err)) {
                mgr_reply_err(id, err);
                sfree(err);
                return;
            }
        } else if (!strcmp(act, "info")) {
            /* fall through to reply */
        } else {
            mgr_reply_err(id, "unknown window action");
            return;
        }
        strbuf *extra = strbuf_new();
        mgr_win_info(extra);
        mgr_reply_ok(id, extra->s);
        strbuf_free(extra);
    } else if (!strcmp(cmd, "resize")) {
        if (argc < 4) {
            mgr_reply_err(id, "usage: resize cols rows");
            return;
        }
        mgrhost_request_resize(atoi(argv[2]->s), atoi(argv[3]->s));
        mgr_reply_ok(id, NULL);
    } else if (!strcmp(cmd, "clear_scrollback")) {
        term_clrsb(term);
        mgr_reply_ok(id, NULL);
    } else if (!strcmp(cmd, "reset")) {
        term_pwron(term, true);
        mgr_reply_ok(id, NULL);
    } else if (!strcmp(cmd, "close")) {
        mgr_reply_ok(id, NULL);
        mgrhost_close();
    } else if (!strcmp(cmd, "restart")) {
        /* restart [force]: like the "Restart Session" menu item. With
         * force, a live connection is dropped first. Runs from a
         * top-level callback, after this command has been answered. */
        bool force = argc > 2 && !strcmp(argv[2]->s, "force");
        if (be && !force) {
            mgr_reply_err(id, "session is still connected");
            return;
        }
        mgr_reply_ok(id, NULL);
        queue_toplevel_callback(mgr_restart_cb, force ? (void *)1 : NULL);
    } else if (!strcmp(cmd, "capture")) {
        /* capture on | capture off [upto]: while on, output goes to the
         * manager only. "off upto" shows the hidden output from link
         * offset upto onwards (what followed the transfer). */
        bool on = argc > 2 && !strcmp(argv[2]->s, "on");
        if (!on && argc > 3 && mgr.swallowed) {
            uint64_t upto = strtoull(argv[3]->s, NULL, 10);
            uint64_t end = mgr.sw_base + mgr.swallowed->len;
            if (upto < mgr.sw_base)
                upto = mgr.sw_base;
            if (upto < end)
                mgr_display(term, mgr.swallowed->s + (upto - mgr.sw_base),
                            (size_t)(end - upto));
        }
        if (mgr.swallowed) {
            strbuf_free(mgr.swallowed);
            mgr.swallowed = NULL;
        }
        mgr.capture = on;
        mgr_reply_ok(id, NULL);
    } else if (!strcmp(cmd, "display")) {
        /* display <text>: show text in the terminal (not sent anywhere) */
        if (argc > 2)
            mgr_display(term, argv[2]->s, argv[2]->len);
        mgr_reply_ok(id, NULL);
    } else if (!strcmp(cmd, "zsend")) {
        /* zsend <bytes>: binary-clean send straight to the connection;
         * replies with the amount still buffered (flow control). */
        if (!be || mgrhost_session_closed()) {
            mgr_reply_err(id, "session is not active");
            return;
        }
        if (argc > 2 && argv[2]->len)
            backend_send(be, argv[2]->s, argv[2]->len);
        char extra[64];
        snprintf(extra, sizeof(extra), "\"backlog\":%u",
                 (unsigned)backend_sendbuffer(be));
        mgr_reply_ok(id, extra);
    } else if (!strcmp(cmd, "pickfiles")) {
        if (mgr_pick.active) {
            mgr_reply_err(id, "a file chooser is already open");
            return;
        }
        mgr_pick.active = true;
        mgr_pick.reply_id = dupstr(id);
        mgr_pick.title = dup_mb_to_wc(CP_UTF8,
                                      argc > 2 ? argv[2]->s : "Upload files");
        mgr_pick.done = CreateEvent(NULL, TRUE, FALSE, NULL);
        mgr_pick.hw = add_handle_wait(mgr_pick.done, mgr_pick_finished, NULL);
        mgr_pick.thread = CreateThread(NULL, 0, mgr_pick_thread, NULL, 0, NULL);
    } else if (!strcmp(cmd, "agentctl")) {
        /* agentctl on|off: the user's switch in the manager */
        if (argc < 3) {
            mgr_reply_err(id, "usage: agentctl on|off");
            return;
        }
        mgr.agentctl = !strcmp(argv[2]->s, "on");
        mgr_reply_ok(id, mgr.agentctl ? "\"agentctl\":true" :
                     "\"agentctl\":false");
    } else if (!strcmp(cmd, "askcontrol")) {
        if (argc < 3) {
            mgr_reply_err(id, "usage: askcontrol text [timeout_ms]");
            return;
        }
        mgr_ask_start(id, argv[2]->s,
                      argc > 3 ? strtoul(argv[3]->s, NULL, 10) : 0);
    } else if (!strcmp(cmd, "humanreview")) {
        if (argc < 3) {
            mgr_reply_err(id, "usage: humanreview text [timeout_ms]");
            return;
        }
        mgr_hr_start(id, argv[2]->s,
                     argc > 3 ? strtoul(argv[3]->s, NULL, 10) : 0);
    } else if (!strcmp(cmd, "cancelhuman")) {
        mgr_hr_cancel_cmd(id);
    } else if (!strcmp(cmd, "cancelask")) {
        mgr_ask_cancel_cmd(id);
    } else if (!strcmp(cmd, "askdeadline")) {
        mgr_ask_deadline_cmd(id, argc > 2 ? strtoul(argv[2]->s, NULL, 10) : 0);
    } else if (!strcmp(cmd, "disconnect")) {
        if (!be) {
            mgr_reply_err(id, "session is not connected");
            return;
        }
        mgr_reply_ok(id, NULL);
        queue_toplevel_callback(mgr_disconnect_cb, NULL);
    } else {
        mgr_reply_err(id, "unknown command");
    }
}

static void mgr_process_line(char *line, size_t len)
{
    /* split on spaces */
    strbuf *argv[64];
    int argc = 0;
    size_t i = 0;
    while (i < len && argc < (int)lenof(argv)) {
        while (i < len && line[i] == ' ')
            i++;
        if (i >= len)
            break;
        size_t start = i;
        while (i < len && line[i] != ' ')
            i++;
        argv[argc++] = percent_decode_sb(make_ptrlen(line + start,
                                                     i - start));
    }
    if (argc >= 3 && !strcmp(argv[1]->s, "welcome")) {
        sfree(mgr.sid);
        mgr.sid = dupstr(argv[2]->s);
        char *msg = dupprintf("Manager: registered as session %s", mgr.sid);
        mgrhost_eventlog(msg);
        sfree(msg);
        mgr.logged_state = 1;          /* linked */
    } else if (argc >= 2) {
        mgr_handle_command(argc, argv);
    }
    for (int j = 0; j < argc; j++)
        strbuf_free(argv[j]);
}

/* ----------------------------------------------------------------------
 * Connection management
 */
static void mgr_schedule_retry(void);

static void mgr_plug_log(Plug *p, Socket *s, PlugLogType type, SockAddr *addr,
                         int port, const char *error_msg, int error_code)
{
}

static void mgr_disconnect(void)
{
    if (mgr.s) {
        Socket *s = mgr.s;
        mgr.s = NULL;
        sk_close(s);
    }
    mgr.linked = false;
    if (mgr.inbuf)
        strbuf_clear(mgr.inbuf);
}

/* Link status in PuTTY's Event Log (state changes only). */
static void mgr_log_state(int state, const char *detail)
{
    if (mgr.logged_state == state)
        return;
    mgr.logged_state = state;
    static const char *const what[] = {
        "", "PuTTY Manager: linked", "PuTTY Manager: link lost, retrying every 3 s",
        "PuTTY Manager: not found (no Manager URL setting, no ..\\config\\link.txt), retrying every 3 s",
    };
    char *msg = detail ? dupprintf("%s (%s)", what[state], detail)
                       : dupstr(what[state]);
    mgrhost_eventlog(msg);
    sfree(msg);
}

static void mgr_plug_closing(Plug *p, PlugCloseType type,
                             const char *error_msg)
{
    mgr_dbg("closing type=%d msg=%s", (int)type, error_msg ? error_msg : "");
    mgr_log_state(2, error_msg);
    mgr.capture = false;   /* never leave the terminal frozen without a manager */
    if (mgr.swallowed) {
        strbuf_free(mgr.swallowed);
        mgr.swallowed = NULL;
    }
    mgr_disconnect();
    mgr_schedule_retry();
}

static void mgr_plug_receive(Plug *p, int urgent, const char *data,
                             size_t len)
{
    mgr_dbg("receive %u bytes", (unsigned)len);
    put_data(mgr.inbuf, data, len);
    size_t pos = 0;
    while (mgr.s) {
        char *start = mgr.inbuf->s + pos;
        char *nl = memchr(start, '\n', mgr.inbuf->len - pos);
        if (!nl)
            break;
        size_t linelen = nl - start;
        char *line = snewn(linelen + 1, char);
        memcpy(line, start, linelen);
        line[linelen] = '\0';
        pos += linelen + 1;
        if (linelen && line[linelen - 1] == '\r')
            line[--linelen] = '\0';
        mgr_process_line(line, linelen);
        sfree(line);
    }
    if (!mgr.s || !mgr.inbuf)
        return;
    if (pos) {
        size_t rest = mgr.inbuf->len - pos;
        memmove(mgr.inbuf->u, mgr.inbuf->u + pos, rest);
        strbuf_shrink_to(mgr.inbuf, rest);
    }
}

static void mgr_plug_sent(Plug *p, size_t bufsize)
{
    mgr_dbg("sent, bufsize %u", (unsigned)bufsize);
}

static const PlugVtable mgr_plugvt = {
    .log = mgr_plug_log,
    .closing = mgr_plug_closing,
    .receive = mgr_plug_receive,
    .sent = mgr_plug_sent,
};

/* pmgr://<token>@<host>:<port>  (the scheme may be omitted) */
static bool mgr_parse_url(const char *url, char **host, int *port,
                          char **secret)
{
    const char *p = url;
    while (*p == ' ')
        p++;
    if (!strnicmp(p, "pmgr://", 7))
        p += 7;
    const char *at = strchr(p, '@');
    if (!at || at == p)
        return false;
    const char *colon = strrchr(at + 1, ':');
    if (!colon || colon == at + 1)
        return false;
    int prt = atoi(colon + 1);
    if (prt <= 0 || prt > 65535)
        return false;
    *secret = dupprintf("%.*s", (int)(at - p), p);
    *host = dupprintf("%.*s", (int)(colon - (at + 1)), at + 1);
    *port = prt;
    return true;
}

static bool mgr_discover(char **host, int *port, char **secret)
{
    *host = NULL;
    *secret = NULL;
    const char *url = mgr.url;
    Conf *conf = mgrhost_conf();
    if ((!url || !*url) && conf)
        url = conf_get_str(conf, CONF_mgr_url);
    if (url && *url)
        return mgr_parse_url(url, host, port, secret);

    wchar_t *path = mgr_cfgpath(L"link.txt");
    FILE *fp = path ? _wfopen(path, L"r") : NULL;
    sfree(path);
    if (!fp)
        return false;
    char line[512];
    *port = 0;
    while (fgets(line, sizeof(line), fp)) {
        line[strcspn(line, "\r\n")] = '\0';
        if (!strncmp(line, "port=", 5))
            *port = atoi(line + 5);
        else if (!strncmp(line, "secret=", 7)) {
            sfree(*secret);
            *secret = dupstr(line + 7);
        }
    }
    fclose(fp);
    if (*port <= 0 || !*secret) {
        sfree(*secret);
        *secret = NULL;
        return false;
    }
    *host = dupstr("127.0.0.1");
    return true;
}

static void mgr_send_hello(const char *secret)
{
    mgr.out_total = 0;         /* the manager counts from here too */
    Conf *conf = mgrhost_conf();
    Terminal *term = mgrhost_term();
    int proto = conf_get_int(conf, CONF_protocol);
    const struct BackendVtable *vt = backend_vt_from_proto(proto);
    int cols = 0, rows = 0;
    if (term)
        term_mgr_get_size(term, &cols, &rows);
    mgr.last_cols = cols;
    mgr.last_rows = rows;

    char exe[MAX_PATH];
    exe[0] = '\0';
    GetModuleFileNameA(NULL, exe, sizeof(exe));
    char *title = mgrhost_title_utf8();

    strbuf *sb = strbuf_new();
    put_datapl(sb, PTRLEN_LITERAL("{\"t\":\"hello\",\"v\":1,\"secret\":"));
    mgr_json_str(sb, secret);
    put_datapl(sb, PTRLEN_LITERAL(",\"sid\":"));
    mgr_json_str(sb, mgr.sid ? mgr.sid : "");
    put_datapl(sb, PTRLEN_LITERAL(",\"launch_id\":"));
    mgr_json_str(sb, mgr.launch_id ? mgr.launch_id : "");
    put_datapl(sb, PTRLEN_LITERAL(",\"name\":"));
    mgr_json_str(sb, mgr.name ? mgr.name : "");
    int vd_index = mgr_vd_window_index(mgrhost_hwnd());
    put_fmt(sb, ",\"pid\":%lu,\"hwnd\":%llu,\"port\":%d,"
                "\"cols\":%d,\"rows\":%d,\"desktop\":%d",
                (unsigned long)GetCurrentProcessId(),
                (unsigned long long)(uintptr_t)mgrhost_hwnd(),
                conf_get_int(conf, CONF_port), cols, rows, vd_index);
    put_datapl(sb, PTRLEN_LITERAL(",\"exe\":"));
    mgr_json_str(sb, exe);
    put_datapl(sb, PTRLEN_LITERAL(",\"proto\":"));
    mgr_json_str(sb, vt ? vt->id : "unknown");
    put_datapl(sb, PTRLEN_LITERAL(",\"host\":"));
    mgr_json_str(sb, proto == PROT_SERIAL ?
                 conf_get_str(conf, CONF_serline) :
                 conf_get_str(conf, CONF_host));
    put_datapl(sb, PTRLEN_LITERAL(",\"user\":"));
    {
        /* 0.85: the username may be UTF-8 or in the local code page */
        bool utf8;
        char *user = conf_get_str_ambi(conf, CONF_username, &utf8);
        if (utf8) {
            mgr_json_str(sb, user);
        } else {
            wchar_t *w = dup_mb_to_wc(CP_ACP, user);
            char *u = encode_wide_string_as_utf8(w);
            mgr_json_str(sb, u);
            sfree(u);
            sfree(w);
        }
    }
    put_datapl(sb, PTRLEN_LITERAL(",\"title\":"));
    mgr_json_str(sb, title);
    put_datapl(sb, PTRLEN_LITERAL(",\"version\":"));
    mgr_json_str(sb, ver);
    put_datapl(sb, PTRLEN_LITERAL(",\"state\":"));
    mgr_json_str(sb, mgr.state);
    put_datapl(sb, PTRLEN_LITERAL(",\"state_msg\":"));
    mgr_json_str(sb, mgr.state_msg ? mgr.state_msg : "");
    put_fmt(sb, ",\"agentctl\":%s", mgr.agentctl ? "true" : "false");
    put_byte(sb, '}');
    sfree(title);
    mgr_send(sb);
}

static void mgr_try_connect(void)
{
    int port;
    char *secret, *host;
    mgr_dbg("try_connect s=%p disabled=%d", (void *)mgr.s, (int)mgr.disabled);
    if (mgr.s || mgr.disabled)
        return;
    if (!mgr_discover(&host, &port, &secret)) {
        mgr_dbg("no manager advertised");
        mgr_log_state(3, NULL);
        mgr_schedule_retry();
        return;
    }
    char *canon = NULL;
    SockAddr *addr = sk_namelookup(host, &canon, ADDRTYPE_UNSPEC);
    sfree(canon);
    sfree(host);
    if (sk_addr_error(addr)) {
        sk_addr_free(addr);
        sfree(secret);
        mgr_schedule_retry();
        return;
    }
    mgr.plug.vt = &mgr_plugvt;
    Socket *s = sk_new(addr, port, false, false, true, false, &mgr.plug);
    if (sk_socket_error(s)) {
        sk_close(s);
        sfree(secret);
        mgr_schedule_retry();
        return;
    }
    mgr_dbg("connecting to port %d", port);
    mgr.s = s;
    mgr.linked = true;
    if (!mgr.inbuf)
        mgr.inbuf = strbuf_new();
    strbuf_clear(mgr.inbuf);
    mgr_send_hello(secret);
    smemclr(secret, strlen(secret));
    sfree(secret);
}

static void mgr_retry_timer(void *ctx, unsigned long now)
{
    mgr_dbg("retry timer now=%lu when=%lu pending=%d", now, mgr.retry_when,
            (int)mgr.retry_pending);
    if (!mgr.retry_pending || now != mgr.retry_when)
        return;
    mgr.retry_pending = false;
    mgr_try_connect();
}

static void mgr_schedule_retry(void)
{
    if (mgr.disabled || mgr.retry_pending)
        return;
    mgr.retry_pending = true;
    mgr.retry_when = schedule_timer(MGR_RETRY_MS, mgr_retry_timer, &mgr);
    mgr_dbg("retry scheduled for %lu", mgr.retry_when);
}

bool mgr_report_launch_error(const char *msg)
{
    if (!mgr.launch_id || mgr.disabled)
        return false;
    for (const char *c = mgr.launch_id; *c; c++)
        if (!isalnum((unsigned char)*c))
            return false;              /* never build odd paths */
    wchar_t *tmpdir = mgr_cfgpath(L"tmp");
    if (tmpdir)
        CreateDirectoryW(tmpdir, NULL);
    sfree(tmpdir);
    wchar_t name[64];
    swprintf(name, lenof(name), L"tmp\\launch-%hs.err", mgr.launch_id);
    wchar_t *path = mgr_cfgpath(name);
    FILE *fp = path ? _wfopen(path, L"w") : NULL;
    sfree(path);
    if (!fp)
        return false;
    fputs(msg, fp);
    fclose(fp);
    return true;
}

void mgr_start(void)
{
    if (mgr.started || mgr.disabled)
        return;
    mgr.started = true;
    term_mgr_output_hook = mgr_output_hook;
    term_mgr_input_hook = mgr_input_hook;
    term_mgr_resize_hook = mgr_resize_hook;
    mgr_try_connect();
}
