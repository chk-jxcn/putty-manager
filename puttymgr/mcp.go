package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Minimal MCP server (streamable HTTP transport, JSON responses only).

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	handler     func(a *API, args map[string]any) (any, error)
}

func obj(props map[string]any, required ...string) map[string]any {
	o := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		o["required"] = required
	}
	return o
}

func str(desc string) map[string]any  { return map[string]any{"type": "string", "description": desc} }
func num(desc string) map[string]any  { return map[string]any{"type": "integer", "description": desc} }
func boolp(desc string) map[string]any { return map[string]any{"type": "boolean", "description": desc} }
func strs(desc string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
}

var sessionProp = str("Session id (e.g. \"s3\") or its name")

func argStr(a map[string]any, k string) string {
	if v, ok := a[k].(string); ok {
		return v
	}
	return ""
}

func argInt(a map[string]any, k string) int {
	switch v := a[k].(type) {
	case float64:
		return int(v)
	case string:
		n, _ := strconv.Atoi(v)
		return n
	}
	return 0
}

func argBool(a map[string]any, k string) bool {
	v, _ := a[k].(bool)
	return v
}

func argStrs(a map[string]any, k string) []string {
	var out []string
	if arr, ok := a[k].([]any); ok {
		for _, x := range arr {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
	} else if s, ok := a[k].(string); ok && s != "" {
		out = []string{s}
	}
	return out
}

func remarshal(in any, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

func (a *API) sess(args map[string]any) (*Session, error) {
	ref := argStr(args, "session")
	if ref == "" {
		return nil, errors.New("'session' is required (see list_sessions)")
	}
	s, err := a.m.Get(ref)
	if err != nil {
		return nil, err
	}
	if err := a.m.Authorize(a.ctx, s, a.caller, toolAction(a.tool, args)); err != nil {
		return nil, err
	}
	return s, nil
}

var mcpTools []mcpTool

func init() {
	mcpTools = []mcpTool{
		{
			Name:        "list_sessions",
			Description: "List live PuTTY sessions (id, name, state, host, user, desktop, title, agent_control). State is one of connecting, auth (waiting for login input), connected, hostkey, error, closed. Sessions whose window has exited are in the archive (search_archive); reconnect_session works with their ids.",
			InputSchema: obj(map[string]any{"include_exited": boolp("Also return exited sessions still held in memory")}),
			handler: func(a *API, args map[string]any) (any, error) {
				list := a.m.List()
				if !argBool(args, "include_exited") {
					out := list[:0]
					for _, v := range list {
						if v.Online {
							out = append(out, v)
						}
					}
					list = out
				}
				return list, nil
			},
		},
		{
			Name: "open_session",
			Description: "Open a new PuTTY window connected to a host. Shows a real window on the desktop (optionally on another virtual desktop so it does not disturb the user). " +
				"For SSH the password is handed to PuTTY securely; for telnet/serial the login prompts are answered automatically. Omit password to let the user type it. " +
				"Set wait_connected or wait_pattern (e.g. a shell prompt regex like '[$#] $') to return only once the session is usable; the response then includes the screen text.",
			InputSchema: obj(map[string]any{
				"host":           str("Host name or IP (or COM port for serial)"),
				"port":           num("Port (default per protocol)"),
				"protocol":       str("ssh (default), telnet, serial, raw, rlogin"),
				"username":       str("Login user name"),
				"password":       str("Password (optional)"),
				"saved_session":  str("Name of a saved PuTTY session to load instead of / in addition to host"),
				"name":           str("Friendly label for the session, usable instead of its id"),
				"desktop":        num("Virtual desktop to open the window on (1-based). Omit to use the configured default (desktop 2, where the user wants agent windows); -1 = the user's current desktop. Created if missing (Windows 10)."),
				"activate":       boolp("Bring the window to the foreground (default false)"),
				"hostkey":        str("Host key policy: accept-new (default, trust on first use), prompt, accept-any"),
				"serial_config":  str("Serial settings for protocol=serial, e.g. 115200,8,n,1,N"),
				"extra_args":     strs("Extra putty.exe command-line arguments, e.g. [\"-i\",\"C:\\\\keys\\\\id.ppk\"]"),
				"wait_connected": boolp("Wait until logged in / connected"),
				"wait_pattern":   str("Wait until output matches this regex"),
				"timeout_ms":     num("Overall wait limit (default 30000)"),
				"cols":           num("Terminal columns"),
				"rows":           num("Terminal rows"),
			}),
			handler: func(a *API, args map[string]any) (any, error) {
				var req LaunchRequest
				if err := remarshal(args, &req); err != nil {
					return nil, err
				}
				on := true // windows an agent opens are agent-controlled
				req.AgentControl = &on
				req.Caller, req.Ctx = a.caller, a.ctx
				return a.m.Launch(req)
			},
		},
		{
			Name: "send_input",
			Description: "Type into a session. Use 'line' to type a command followed by Enter, 'text' to type without Enter, 'keys' for named keys " +
				"(Enter, Tab, Esc, Backspace, Up/Down/Left/Right, Home, End, PageUp, PageDown, Insert, Delete, F1-F20, Ctrl-C, Ctrl-D, Alt-x, Shift-Tab, Break), 'paste' for multi-line text. " +
				"Fields are sent in the order text, line, keys, paste. Returns 'since' (output offset before the input) for read_output/wait_for.",
			InputSchema: obj(map[string]any{
				"session": sessionProp,
				"text":    str("Text to type as-is"),
				"line":    str("Text to type followed by Enter"),
				"keys":    strs("Key names to press in order"),
				"paste":   str("Text to paste (bracketed paste if the app supports it)"),
			}, "session"),
			handler: func(a *API, args map[string]any) (any, error) {
				s, err := a.sess(args)
				if err != nil {
					return nil, err
				}
				var items []InputItem
				if t := argStr(args, "text"); t != "" {
					items = append(items, InputItem{Text: t})
				}
				if l := argStr(args, "line"); l != "" {
					items = append(items, InputItem{Line: l})
				}
				if k := argStrs(args, "keys"); len(k) > 0 {
					items = append(items, InputItem{Keys: k})
				}
				if p := argStr(args, "paste"); p != "" {
					items = append(items, InputItem{Paste: p})
				}
				if len(items) == 0 {
					return nil, errors.New("give text, line, keys or paste")
				}
				return a.m.InputGated(a.ctx, s, a.caller, items)
			},
		},
		{
			Name:        "exec_command",
			Description: "Run a shell command in a session: types the command + Enter, waits for the shell prompt to come back (or output to go quiet) and returns the command's output as plain text. Set exit_code=true on POSIX shells to also get $?. 'reason' tells why it returned: prompt, marker, idle, timeout, closed.",
			InputSchema: obj(map[string]any{
				"session":    sessionProp,
				"command":    str("Command line to run"),
				"prompt":     str("Regex matching the last line when the prompt is back (default '[$#>%][ \\t]*$')"),
				"timeout_ms": num("Maximum wait (default 60000)"),
				"idle_ms":    num("Return after this much output silence even without a prompt (default 10000)"),
				"exit_code":  boolp("Append an echo of $? to get the exit status (POSIX shells only)"),
				"commands":   strs("Several command lines instead of 'command': reviewed together (if the session has reviewers), then run in order. Stops at a non-zero exit code (with exit_code=true), timeout or closed session unless continue_on_error."),
				"continue_on_error": boolp("Batch: run the remaining commands even if one fails"),
			}, "session"),
			handler: func(a *API, args map[string]any) (any, error) {
				s, err := a.sess(args)
				if err != nil {
					return nil, err
				}
				var o ExecOptions
				remarshal(args, &o)
				return a.m.ExecGated(a.ctx, s, a.caller, o)
			},
		},
		{
			Name:        "read_screen",
			Description: "Return what the PuTTY terminal currently shows, as text lines, plus cursor position. Best for full-screen programs (top, vi, menus) and login prompts.",
			InputSchema: obj(map[string]any{
				"session":    sessionProp,
				"scrollback": num("Also include up to this many lines of scrollback above the screen"),
			}, "session"),
			handler: func(a *API, args map[string]any) (any, error) {
				s, err := a.sess(args)
				if err != nil {
					return nil, err
				}
				scr, err := s.Snapshot(argInt(args, "scrollback"), false)
				if err != nil {
					return nil, err
				}
				return map[string]any{
					"text": scr.Text(), "cursor": map[string]int{"x": scr.CX, "y": scr.CY},
					"cols": scr.Cols, "rows": scr.Rows, "alt_screen": scr.AltScreen,
					"title": scr.Title, "state": scr.State,
				}, nil
			},
		},
		{
			Name:        "read_output",
			Description: "Read the session's output stream as plain text (escape codes removed). 'since' is a byte offset from an earlier call's 'next' / send_input's 'since'; omit it to read output since your last input; use a negative number for the last N bytes.",
			InputSchema: obj(map[string]any{
				"session":   sessionProp,
				"since":     num("Byte offset to start from"),
				"max_bytes": num("Return at most this many bytes (the tail)"),
			}, "session"),
			handler: func(a *API, args map[string]any) (any, error) {
				s, err := a.sess(args)
				if err != nil {
					return nil, err
				}
				since := s.LastInputOffset()
				if _, ok := args["since"]; ok {
					since = int64(argInt(args, "since"))
				}
				data, start, end := s.OutputSince(since)
				if mx := argInt(args, "max_bytes"); mx > 0 && len(data) > mx {
					data = data[len(data)-mx:]
					start = end - int64(mx)
				}
				return map[string]any{"text": CleanText(data), "since": start, "next": end}, nil
			},
		},
		{
			Name:        "wait_for",
			Description: "Wait until the session output (or the screen) matches a regex, or output goes quiet for idle_ms. By default it looks at output since your last input, so call it right after send_input.",
			InputSchema: obj(map[string]any{
				"session":    sessionProp,
				"pattern":    str("Regex (multi-line mode) to wait for"),
				"literal":    boolp("Treat pattern as a plain substring"),
				"since":      num("Byte offset to search from (default: your last input)"),
				"timeout_ms": num("Maximum wait (default 30000)"),
				"idle_ms":    num("Return once output has been quiet this long"),
				"target":     str("output (default) or screen"),
			}, "session"),
			handler: func(a *API, args map[string]any) (any, error) {
				s, err := a.sess(args)
				if err != nil {
					return nil, err
				}
				var o WaitOptions
				remarshal(args, &o)
				return s.Wait(o)
			},
		},
		{
			Name: "request_access",
			Description: "Ask the user for access to a session whose agent_control is false (a window the user opened). PuTTY shows the user a dialog; this call blocks until they answer, timeout_ms passes or you cancel the call (the dialog then closes). " +
				"Returns at once if access is already allowed. Other tools ask the same way on first use, with the configured limit (10 minutes by default).",
			InputSchema: obj(map[string]any{
				"session":    sessionProp,
				"timeout_ms": num("How long to wait for the user's answer (default: the manager's setting, 10 minutes; max 1 hour)."),
			}, "session"),
			handler: func(a *API, args map[string]any) (any, error) {
				s, err := a.m.Get(argStr(args, "session"))
				if err != nil {
					return nil, err
				}
				if err := a.m.AuthorizeWithin(a.ctx, s, a.caller, "request access",
					time.Duration(argInt(args, "timeout_ms"))*time.Millisecond); err != nil {
					return nil, err
				}
				return map[string]any{"agent_control": true, "session": s.View()}, nil
			},
		},
		{
			Name: "start_review",
			Description: "Become a REVIEWER of other agents' input. From now on everything another agent types into the given sessions (send_input, exec_command, file transfers, custom login steps) waits for your approval; " +
				"it is sent only when every reviewer approves. While you are a reviewer this connection is READ-ONLY: you can read sessions and approve or reject, but not type, open, close or change anything (stop_review ends the role). Then loop: next_review (blocks until there is something to review) -> look at the commands, the session output and recent_commands -> submit_review. " +
				"Keep your own notes of what ran; command_history reads the log of all agent commands and review decisions. Poll next_review at least every few minutes or you are dropped. " +
				"Call again with reviewer_id to change the sessions. A bare Ctrl-C and the user's own typing are never reviewed.",
			InputSchema: obj(map[string]any{
				"sessions":    strs("Session ids to review, or [\"*\"] for all sessions including ones opened later"),
				"name":        str("Your reviewer name, shown to the agents and in the log (default: your client name)"),
				"reviewer_id": str("Your reviewer id from an earlier start_review, to change the sessions"),
			}, "sessions"),
			handler: func(a *API, args map[string]any) (any, error) {
				return a.m.StartReviewer(a.caller, argStr(args, "reviewer_id"), argStr(args, "name"), argStrs(args, "sessions"))
			},
		},
		{
			Name: "next_review",
			Description: "Reviewer: wait for input to review (up to wait_ms, default 30000, max 120000) and return the open reviews that need your decision. " +
				"Each has: id, session, agent (who sent it), kind (input | exec | upload | download | login_steps), commands (exactly what would be typed; for exec each entry is a command line), " +
				"output (the session's output since you last saw it), screen (what the terminal shows now), recent_commands (latest agent commands in that session with their results). " +
				"human_review shows a pending or answered request_human_review. An empty list means nothing to do yet: call again. Decide each with submit_review; " +
				"only when you cannot tell whether it is risky, or it is risky but reasonable, ask the user first with request_human_review.",
			InputSchema: obj(map[string]any{
				"reviewer_id": str("Your reviewer id from start_review"),
				"wait_ms":     num("How long to wait for work (default 30000, max 120000)"),
			}, "reviewer_id"),
			handler: func(a *API, args map[string]any) (any, error) {
				wait := 30000
				if _, ok := args["wait_ms"]; ok {
					wait = argInt(args, "wait_ms")
				}
				tasks, err := a.m.NextReviews(a.ctx, a.caller, argStr(args, "reviewer_id"), time.Duration(wait)*time.Millisecond)
				if err != nil {
					return nil, err
				}
				return map[string]any{"reviews": tasks}, nil
			},
		},
		{
			Name:        "submit_review",
			Description: "Reviewer: approve or reject a review from next_review. Rejecting needs a reason; it is returned to the agent that sent the input (one rejection stops it). The input is sent only when every reviewer approved.",
			InputSchema: obj(map[string]any{
				"reviewer_id": str("Your reviewer id"),
				"review_id":   str("The review's id"),
				"approve":     boolp("true to let it through, false to reject"),
				"reason":      str("Why (required when rejecting; also logged when approving)"),
			}, "reviewer_id", "review_id", "approve"),
			handler: func(a *API, args map[string]any) (any, error) {
				return a.m.SubmitReview(a.caller, argStr(args, "reviewer_id"), argStr(args, "review_id"), argBool(args, "approve"), argStr(args, "reason"))
			},
		},
		{
			Name: "request_human_review",
			Description: "Reviewer: ask the USER to review an open review. Use it ONLY when you cannot tell whether the input is risky, or when it is risky but looks reasonable for the task; decide everything else yourself. " +
				"PuTTY shows the user a dialog with the commands and your question; they approve or reject and may write a note (a reason, or a rule for reviews like this). " +
				"This call blocks until they answer or timeout_ms passes (default: the human_review_timeout_seconds setting, 5 minutes; no answer = reject; the timer stops while the user writes a note). " +
				"Returns {decision: approve|reject|timeout|cancelled|error, note}. Then call submit_review yourself: after a reject or timeout you can only reject. " +
				"The note is for you: quote it in your reason only if the agent should see it, and remember rules the user gives you.",
			InputSchema: obj(map[string]any{
				"reviewer_id": str("Your reviewer id"),
				"review_id":   str("The review to show the user"),
				"question":    str("What you cannot judge, or the risk and why the command may still be reasonable (shown to the user)"),
				"timeout_ms":  num("How long the user has to answer (default 300000, max 3600000)"),
			}, "reviewer_id", "review_id", "question"),
			handler: func(a *API, args map[string]any) (any, error) {
				return a.m.RequestHumanReview(a.ctx, a.caller, argStr(args, "reviewer_id"), argStr(args, "review_id"),
					argStr(args, "question"), time.Duration(argInt(args, "timeout_ms"))*time.Millisecond)
			},
		},
		{
			Name:        "stop_review",
			Description: "Reviewer: stop reviewing. Reviews still waiting for your decision are rejected.",
			InputSchema: obj(map[string]any{"reviewer_id": str("Your reviewer id")}, "reviewer_id"),
			handler: func(a *API, args map[string]any) (any, error) {
				if err := a.m.StopReviewer(a.caller, argStr(args, "reviewer_id")); err != nil {
					return nil, err
				}
				return map[string]any{"ok": true}, nil
			},
		},
		{
			Name:        "list_reviewers",
			Description: "List the active reviewers: name, sessions they review, and reviews waiting for them.",
			InputSchema: obj(map[string]any{}),
			handler: func(a *API, args map[string]any) (any, error) {
				return a.m.ListReviewers(), nil
			},
		},
		{
			Name: "command_history",
			Description: "Search the command log, newest first: every command agents typed into sessions (who, what, when, review, result with exit code and output tail) plus review decisions and reviewer start/stop. " +
				"Filters combine: session, agent (agent or reviewer name, substring), host, type (command | review | decision | reviewer), review_id, text (in the commands), from/to (YYYY-MM-DD [HH:MM]).",
			InputSchema: obj(map[string]any{
				"session": str("Session id"), "agent": str("Agent or reviewer name (substring)"), "host": str("Host (substring)"),
				"type": str("command | review | decision | reviewer"), "review_id": str("Review id"), "text": str("Text in the commands"),
				"from": str("From (YYYY-MM-DD or YYYY-MM-DD HH:MM)"), "to": str("To"), "limit": num("Max records (default 50, max 1000)"),
			}),
			handler: func(a *API, args map[string]any) (any, error) {
				var q HistoryQuery
				if err := remarshal(args, &q); err != nil {
					return nil, err
				}
				return a.m.CommandHistory(a.caller, q)
			},
		},
		{
			Name:        "window",
			Description: "Control the PuTTY window: info, show, focus (brings it to front, switching desktop if needed), minimize, maximize, hide, desktop (move it to virtual desktop N).",
			InputSchema: obj(map[string]any{
				"session": sessionProp,
				"action":  str("info | show | focus | minimize | maximize | hide | desktop"),
				"desktop": num("Target desktop for action=desktop (1-based)"),
			}, "session", "action"),
			handler: func(a *API, args map[string]any) (any, error) {
				s, err := a.sess(args)
				if err != nil {
					return nil, err
				}
				act := argStr(args, "action")
				wargs := []string{act}
				if act == "desktop" {
					wargs = append(wargs, strconv.Itoa(argInt(args, "desktop")))
				}
				raw, err := s.Request(10*time.Second, "win", wargs...)
				if err != nil {
					return nil, err
				}
				var wi map[string]any
				json.Unmarshal(raw, &wi)
				return wi["window"], nil
			},
		},
		{
			Name:        "save_output",
			Description: "Save the session's complete output to a file (plain text by default, or raw with escape codes). Returns the file path.",
			InputSchema: obj(map[string]any{
				"session": sessionProp,
				"path":    str("Destination file (default: in the manager's log folder)"),
				"format":  str("text (default) or raw"),
			}, "session"),
			handler: func(a *API, args map[string]any) (any, error) {
				s, err := a.sess(args)
				if err != nil {
					return nil, err
				}
				return saveSessionOutput(a.m, s, argStr(args, "path"), argStr(args, "format"))
			},
		},
		{
			Name:        "close_session",
			Description: "Close a PuTTY window (no confirmation dialog).",
			InputSchema: obj(map[string]any{"session": sessionProp}, "session"),
			handler: func(a *API, args map[string]any) (any, error) {
				s, err := a.sess(args)
				if err != nil {
					return nil, err
				}
				if !s.View().Online {
					a.m.Remove(s)
					return "removed (was already closed)", nil
				}
				_, err = s.Request(3*time.Second, "close")
				if err != nil {
					return nil, err
				}
				return "closed", nil
			},
		},
		{
			Name: "reconnect_session",
			Description: "Reconnect a disconnected session under the SAME session id (no need to open a new one). " +
				"If the PuTTY window is still open (state closed/error) the session restarts in place; if the window is gone " +
				"(state exited) a new window is started with the original parameters and bound to the same id. Remembered or " +
				"supplied passwords answer login prompts. Returns method, waited (connected / waiting for login input ...), " +
				"screen and since (output offset before reconnecting).",
			InputSchema: obj(map[string]any{
				"session":    sessionProp,
				"force":      boolp("Also reconnect if still connected (drops the current connection first). Use for a hung session."),
				"password":   str("Password for the login (optional; the one given to open_session is remembered in memory)."),
				"wait":       boolp("Wait until connected or a login prompt needs input (default true)."),
				"timeout_ms": num("Wait limit (default 30000)."),
				"desktop":    num("Only when the window is gone: virtual desktop for the new window (default: where it was)."),
			}, "session"),
			handler: func(a *API, args map[string]any) (any, error) {
				s, err := a.m.GetOrRestore(argStr(args, "session"))
				if err != nil {
					return nil, err
				}
				if err := a.m.Authorize(a.ctx, s, a.caller, toolAction(a.tool, args)); err != nil {
					return nil, err
				}
				var req ReconnectRequest
				if err := remarshal(args, &req); err != nil {
					return nil, err
				}
				req.Caller, req.Ctx = a.caller, a.ctx
				return a.m.Reconnect(s, req)
			},
		},
		{
			Name: "upload_file",
			Description: "Upload local files to the remote host of a session (ZMODEM: runs `rz` in the remote shell and sends the files). " +
				"The session must be at a shell prompt and the host needs lrzsz. Files land in remote_dir (default: the shell's current directory). " +
				"Returns the files sent, bytes and time.",
			InputSchema: obj(map[string]any{
				"session":     sessionProp,
				"local_paths": strs("Local file path(s) on this Windows machine"),
				"remote_dir":  str("Remote directory (default: current directory of the shell)"),
				"overwrite":   boolp("Overwrite existing remote files (default true; false = rz renames the new file)"),
				"timeout_ms":  num("Limit for the whole transfer (default 30 min)"),
			}, "session", "local_paths"),
			handler: func(a *API, args map[string]any) (any, error) {
				s, err := a.sess(args)
				if err != nil {
					return nil, err
				}
				overwrite := true
				if v, ok := args["overwrite"].(bool); ok {
					overwrite = v
				}
				return a.m.Gate(a.ctx, s, a.caller, "upload", uploadText(argStrs(args, "local_paths"), argStr(args, "remote_dir")), false,
					func() (any, error) {
						return a.m.Upload(s, argStrs(args, "local_paths"), argStr(args, "remote_dir"), overwrite,
							time.Duration(argInt(args, "timeout_ms"))*time.Millisecond)
					})
			},
		},
		{
			Name: "download_file",
			Description: "Download files from the remote host of a session (ZMODEM: runs `sz` on them in the remote shell). " +
				"Saved into local_dir (default: the manager's download folder); existing local files are never overwritten (a numbered name is used). " +
				"Returns the local paths. The session must be at a shell prompt and the host needs lrzsz.",
			InputSchema: obj(map[string]any{
				"session":      sessionProp,
				"remote_paths": strs("Remote file path(s), absolute or relative to the shell's current directory"),
				"local_dir":    str("Local folder to save into (default: download folder from settings)"),
				"timeout_ms":   num("Limit for the whole transfer (default 30 min)"),
			}, "session", "remote_paths"),
			handler: func(a *API, args map[string]any) (any, error) {
				s, err := a.sess(args)
				if err != nil {
					return nil, err
				}
				return a.m.Gate(a.ctx, s, a.caller, "download", downloadText(argStrs(args, "remote_paths")), false,
					func() (any, error) {
						return a.m.Download(s, argStrs(args, "remote_paths"), argStr(args, "local_dir"),
							time.Duration(argInt(args, "timeout_ms"))*time.Millisecond)
					})
			},
		},
		{
			Name: "search_archive",
			Description: "Search the archive of exited sessions (newest first). Filters combine: q (id/name/host/user/title), host (host or IP), " +
				"from/to (YYYY-MM-DD or YYYY-MM-DD HH:MM: session active in that range; with text, only log lines written in that range) and text (searches the session logs; returns matching lines with the time they were written). " +
				"Reconnect any result with reconnect_session (same id). Logs of the user's own sessions are only searched if agents were allowed on them.",
			InputSchema: obj(map[string]any{
				"q": str("Text in id, name, host, user, title or protocol"), "host": str("Host or IP (substring)"),
				"from": str("Active on or after this date (YYYY-MM-DD)"), "to": str("Active on or before this date (YYYY-MM-DD)"),
				"text": str("Search the log contents"), "limit": num("Max sessions returned (default 50)"),
				"offset": num("Skip this many matches (next page: offset + limit; the result has matched and offset)"),
			}),
			handler: func(a *API, args map[string]any) (any, error) {
				var q ArchiveQuery
				if err := remarshal(args, &q); err != nil {
					return nil, err
				}
				if q.Limit <= 0 {
					q.Limit = 50
				}
				return a.m.SearchArchive(q, a.caller)
			},
		},
		{
			Name:        "read_archived_log",
			Description: "Read the saved log (plain text) of an archived session. Optionally only what was written between from and to. Returns the last tail_bytes (default 20000) unless grep is given, which returns matching lines.",
			InputSchema: obj(map[string]any{"session": sessionProp, "tail_bytes": num("Bytes from the end (default 20000)"), "grep": str("Only lines containing this text"),
				"from": str("Only output written at/after this time (YYYY-MM-DD HH:MM or RFC3339)"), "to": str("Only output written at/before this time")}, "session"),
			handler: func(a *API, args map[string]any) (any, error) {
				e := a.m.archived(argStr(args, "session"))
				if e == nil {
					return nil, fmt.Errorf("no archived session %q", argStr(args, "session"))
				}
				if !a.caller.IsUser() && !e.AgentControl {
					return nil, &AccessError{"this archived session was the user's and agents were not allowed to use it"}
				}
				var from, to time.Time
				var err error
				if v := argStr(args, "from"); v != "" {
					if from, err = parseWhen(v, false); err != nil {
						return nil, err
					}
				}
				if v := argStr(args, "to"); v != "" {
					if to, err = parseWhen(v, true); err != nil {
						return nil, err
					}
				}
				var b strings.Builder
				writeParts(&b, e.logParts(), from, to)
				text := CleanText([]byte(b.String()))
				if g := argStr(args, "grep"); g != "" {
					var out []string
					gl := strings.ToLower(g)
					for _, l := range strings.Split(text, "\n") {
						if strings.Contains(strings.ToLower(l), gl) {
							out = append(out, l)
						}
					}
					return strings.Join(out, "\n"), nil
				}
				n := argInt(args, "tail_bytes")
				if n <= 0 {
					n = 20000
				}
				if len(text) > n {
					text = text[len(text)-n:]
				}
				return text, nil
			},
		},
		{
			Name:        "disconnect_session",
			Description: "Drop a session's connection but keep the PuTTY window open (state becomes closed; reconnect_session brings it back).",
			InputSchema: obj(map[string]any{"session": sessionProp}, "session"),
			handler: func(a *API, args map[string]any) (any, error) {
				s, err := a.sess(args)
				if err != nil {
					return nil, err
				}
				if err := a.m.Disconnect(s); err != nil {
					return nil, err
				}
				return "disconnected", nil
			},
		},
		{
			Name: "get_settings",
			Description: "Read the manager settings (log directory, log rotation/compression/retention, default desktop, " +
				"host key policy, exec defaults, autostart ...). 'defs' describes every key: type, range, unit, help, and " +
				"whether a restart is needed.",
			InputSchema: obj(map[string]any{}),
			handler: func(a *API, args map[string]any) (any, error) {
				res := a.m.settingsResult()
				return map[string]any{"settings": res.Settings, "defs": res.Defs, "config_file": res.ConfigFile,
					"restart_required": res.RestartRequired, "log_stats": a.m.LogStats()}, nil
			},
		},
		{
			Name: "update_settings",
			Description: "Change manager settings; only the given keys change. Example: {\"settings\": {\"log_dir\": \"D:\\\\logs\", " +
				"\"log_rotate_mb\": 20, \"log_compress\": true}}. Values are validated; changes apply immediately except keys " +
				"listed in restart_required (listen, link_port), which need a manager restart (POST /api/restart). " +
				"Call get_settings first to see keys and allowed values.",
			InputSchema: obj(map[string]any{
				"settings": map[string]any{"type": "object", "description": "key -> new value", "additionalProperties": true},
			}, "settings"),
			handler: func(a *API, args map[string]any) (any, error) {
				patch, _ := args["settings"].(map[string]any)
				if len(patch) == 0 {
					return nil, errors.New("'settings' must be an object of key -> value")
				}
				res, err := a.m.UpdateSettings(patch)
				if err != nil {
					return nil, err
				}
				return map[string]any{"changed": res.Changed, "settings": res.Settings, "restart_required": res.RestartRequired}, nil
			},
		},
		{
			Name:        "list_desktops",
			Description: "List Windows virtual desktops (index, name, which one is current).",
			InputSchema: obj(map[string]any{}),
			handler: func(a *API, args map[string]any) (any, error) {
				return ListDesktops(), nil
			},
		},
		{
			Name:        "list_saved_sessions",
			Description: "List saved PuTTY sessions (name, host, port, protocol, user) usable with open_session's saved_session.",
			InputSchema: obj(map[string]any{}),
			handler: func(a *API, args map[string]any) (any, error) {
				return ListSavedSessions(), nil
			},
		},
	}
}

func (a *API) mcp(w http.ResponseWriter, r *http.Request) {
	var raw json.RawMessage
	if err := readJSON(r, &raw); err != nil || len(raw) == 0 {
		writeJSON(w, 400, rpcResp{JSONRPC: "2.0", ID: json.RawMessage("null"),
			Error: &rpcError{Code: -32700, Message: "parse error"}})
		return
	}
	// Remember the client's name (shown in access dialogs) under a
	// session id the client sends back with every request.
	var init struct {
		Method string `json:"method"`
		Params struct {
			ClientInfo struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"clientInfo"`
		} `json:"params"`
	}
	if json.Unmarshal(raw, &init) == nil && init.Method == "initialize" {
		name := cleanName(strings.TrimSpace(init.Params.ClientInfo.Name + " " + init.Params.ClientInfo.Version))
		if name == "" {
			name = cleanName(r.UserAgent())
		}
		sid := randHex(12)
		mcpClients.Store(sid, name)
		w.Header().Set("Mcp-Session-Id", sid)
	}
	a = &API{m: a.m, caller: callerOf(r), ctx: r.Context()}
	trim := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trim, "[") {
		var batch []rpcReq
		if err := json.Unmarshal(raw, &batch); err != nil {
			writeJSON(w, 400, rpcResp{JSONRPC: "2.0", ID: json.RawMessage("null"),
				Error: &rpcError{Code: -32700, Message: "parse error"}})
			return
		}
		var out []rpcResp
		for _, q := range batch {
			if resp, ok := a.mcpOne(q); ok {
				out = append(out, resp)
			}
		}
		if len(out) == 0 {
			w.WriteHeader(202)
			return
		}
		writeJSON(w, 200, out)
		return
	}
	var q rpcReq
	if err := json.Unmarshal(raw, &q); err != nil {
		writeJSON(w, 400, rpcResp{JSONRPC: "2.0", ID: json.RawMessage("null"),
			Error: &rpcError{Code: -32700, Message: "parse error"}})
		return
	}
	resp, ok := a.mcpOne(q)
	if !ok {
		w.WriteHeader(202)
		return
	}
	writeJSON(w, 200, resp)
}

func (a *API) mcpOne(q rpcReq) (rpcResp, bool) {
	if len(q.ID) == 0 || string(q.ID) == "null" {
		return rpcResp{}, false // notification
	}
	resp := rpcResp{JSONRPC: "2.0", ID: q.ID}
	switch q.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(q.Params, &p)
		pv := p.ProtocolVersion
		if pv == "" {
			pv = "2025-06-18"
		}
		resp.Result = map[string]any{
			"protocolVersion": pv,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "puttymgr", "version": version},
			"instructions": "Drive PuTTY terminal windows on the user's Windows desktop. Windows you open are yours to control; for windows the user opened (agent_control=false) your first request makes PuTTY ask the user, which can take several minutes and may be denied (error says so). Typical flow: list_sessions or open_session " +
				"(new windows go to virtual desktop 2 by default, without switching the user's view), then exec_command for shell commands, or send_input + wait_for / read_screen for interactive programs. " +
				"REVIEW: a session whose 'reviewers' list is not empty has reviewer agents. Your input there is held until every reviewer approves: the call blocks meanwhile (minutes, possibly), then runs and its result carries 'review'. " +
				"A rejection is an error with each reviewer's reason; nothing was typed, so fix the command or ask the user, don't resend it unchanged. Send one command at a time and wait for the answer; to run several, pass them all in exec_command 'commands' (one review). " +
				"To act as a reviewer yourself: start_review, then loop next_review / submit_review.",
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": mcpTools}
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(q.Params, &p); err != nil {
			resp.Error = &rpcError{Code: -32602, Message: "invalid params"}
			break
		}
		if p.Arguments == nil {
			p.Arguments = map[string]any{}
		}
		var tool *mcpTool
		for i := range mcpTools {
			if mcpTools[i].Name == p.Name {
				tool = &mcpTools[i]
			}
		}
		if tool == nil {
			resp.Error = &rpcError{Code: -32602, Message: "unknown tool " + p.Name}
			break
		}
		ta := *a
		ta.tool = p.Name
		var out any
		var err error
		if !reviewerMayUseTool(p.Name, p.Arguments) && a.m.IsReviewer(a.caller) {
			err = errReviewerReadOnly()
		} else {
			out, err = tool.handler(&ta, p.Arguments)
		}
		if err != nil {
			resp.Result = map[string]any{
				"content": []map[string]any{{"type": "text", "text": "Error: " + err.Error()}},
				"isError": true,
			}
			break
		}
		var text string
		if s, ok := out.(string); ok {
			text = s
		} else {
			b, _ := json.MarshalIndent(out, "", "  ")
			text = string(b)
		}
		resp.Result = map[string]any{"content": []map[string]any{{"type": "text", "text": text}}}
	default:
		resp.Error = &rpcError{Code: -32601, Message: fmt.Sprintf("method %q not found", q.Method)}
	}
	return resp, true
}
