/*
 * mgrlink.h: link between a PuTTY window and the PuTTY Manager
 * (puttymgr.exe). Every PuTTY terminal window registers itself with
 * the manager (if one is running) so that it can be listed, watched
 * and driven through the manager's HTTP API / web UI.
 */

#ifndef PUTTY_MGRLINK_H
#define PUTTY_MGRLINK_H

/* Command-line handling. Returns 0 if p is not a manager option, else
 * the number of argv entries consumed (1 or 2), or -2 if an argument
 * was required and missing. */
int mgr_process_param(const char *p, const char *value);
/* True if the raw command line asks for a window that never takes
 * focus (checked before the command line is parsed). */
bool mgr_cmdline_noactivate(const char *cmdline);

/* Called once the terminal window exists and the backend is started. */
void mgr_start(void);

/* The backend could not be started at launch. For windows launched by
 * the manager the message is written where the manager picks it up
 * (instead of a modal dialog on the user's desktop); returns true if
 * so, and the caller should then exit quietly. */
bool mgr_report_launch_error(const char *msg);

/* Show the terminal window for the first time. Returns true if it
 * handled the job (e.g. placing the window on another virtual
 * desktop); false means the caller should show it the usual way. */
bool mgr_show_window(HWND hwnd, int show);

/* Lifecycle notifications from window.c. */
void mgr_set_state(const char *state, const char *msg);
void mgr_title_changed(void);
void mgr_note_prompt(prompts_t *p);
void mgr_backend_output(void);

/* Host key policy: returns 0 to ask the user as normal, 1 to accept
 * and store the key, 2 to accept it for this session only. */
int mgr_hostkey_decision(const char *host, int port, const char *keytype,
                         const char *keystr);

/* Provided by window.c for mgrlink.c */
HWND mgrhost_hwnd(void);
Terminal *mgrhost_term(void);
Backend *mgrhost_backend(void);
Conf *mgrhost_conf(void);
char *mgrhost_title_utf8(void);
void mgrhost_request_resize(int cols, int rows);
void mgrhost_close(void);
void mgrhost_eventlog(const char *msg);
bool mgrhost_session_closed(void);
/* Restart the session in place (force: drop a live connection first). */
void mgrhost_restart(bool force);
/* Drop the connection, keeping the window ("closed" state). */
void mgrhost_disconnect(void);

#endif
