package node

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type opencodeHarness struct{}

func (opencodeHarness) Name() string      { return harnessOpencode }
func (opencodeHarness) Label() string     { return "OpenCode" }
func (opencodeHarness) LaunchCmd() string { return "opencode" }

func (opencodeHarness) MatchesAlias(alias string) bool {
	switch alias {
	case "opencode", "open-code":
		return true
	}
	return false
}

func (opencodeHarness) MatchesProc(exe string, argv []string) bool {
	return matchesProcTokens(exe, argv, "opencode", "opencode-ai", "/opencode/")
}

func (opencodeHarness) CleanTitle(title string) string { return title }

func (opencodeHarness) ResolveSession(ctx context.Context, home string, p paneProc) (transcript, resolveOutcome) {
	return resolveOpencode(ctx, home, p)
}

func (opencodeHarness) ReadTranscript(ctx context.Context, tr transcript, cursor, sessionID string) ([]convMessage, string, string, bool, bool) {
	return readOpencode(ctx, tr, cursor, sessionID)
}

// resolveOpencode binds an OpenCode pane to its session through the sqlite3
// CLI: zero new Go dependencies and no CGO. When an explicit session id is on
// the command line it is the proof (even before the first row is written); with
// no such flag, exactly one session id among the rows is the only proof, zero
// rows is a fresh session not yet written (pending), and rows spanning more
// than one session are ambiguity. When sqlite3 is absent or the query fails,
// the conversation is unavailable rather than wrong.
func resolveOpencode(ctx context.Context, home string, p paneProc) (transcript, resolveOutcome) {
	db := opencodeDB(home)
	sid := argvValue(p.argv, "-s", "--session")
	out, err := convRun(ctx, "sqlite3", "-readonly", "-json", db, opencodeSQL(sid, ""))
	if err != nil {
		return transcript{}, resolveAmbiguous
	}
	var rows []map[string]json.RawMessage
	if s := strings.TrimSpace(string(out)); s != "" && s != "[]" {
		if json.Unmarshal(out, &rows) != nil {
			return transcript{}, resolveAmbiguous
		}
	}
	if sid == "" {
		// No command line names the session: exactly one session id among
		// the rows is the only proof available.
		seen := map[string]bool{}
		for _, r := range rows {
			if s := rawString(r, "session_id", "sessionID"); s != "" {
				seen[s] = true
			}
		}
		switch len(seen) {
		case 0:
			return transcript{}, resolvePending // a fresh session, no rows yet
		case 1:
			for s := range seen {
				sid = s
			}
		default:
			return transcript{}, resolveAmbiguous
		}
	}
	return transcript{harness: harnessOpencode, db: db, sessionID: sid}, resolveFound
}

// opencodeDB is the database the harness uses: the one it names in the
// environment, else the conventional data path.
func opencodeDB(home string) string {
	if v := os.Getenv("OPENCODE_DB"); v != "" {
		return v
	}
	return filepath.Join(home, ".local", "share", "opencode", "opencode.db")
}

// opencodeSQL is the message query: one session's rows, in time order, past
// the cursor's row time when the client supplies one.
func opencodeSQL(sid, cursor string) string {
	q := "SELECT id, session_id, role, content, time_created FROM message"
	if sid != "" {
		q += " WHERE session_id = '" + sqlQuote(sid) + "'"
	}
	if n, err := strconv.ParseInt(cursor, 10, 64); cursor != "" && err == nil {
		if sid == "" {
			q += " WHERE"
		} else {
			q += " AND"
		}
		q += " time_created > " + strconv.FormatInt(n, 10)
	}
	return q + " ORDER BY time_created LIMIT " + strconv.Itoa(convMessageLimit)
}

func sqlQuote(s string) string { return strings.ReplaceAll(s, "'", "''") }

// readOpencode reads OpenCode's rows for a bound session. The cursor is the
// last row's time, so a poll asks only for what is newer; the first read (and
// a session switch) resets the client's list.
func readOpencode(ctx context.Context, tr transcript, cursor, sessionID string) (msgs []convMessage, model, newCursor string, reset, ok bool) {
	if sessionID != "" && sessionID != tr.sessionID {
		cursor = ""
	}
	out, err := convRun(ctx, "sqlite3", "-readonly", "-json", tr.db, opencodeSQL(tr.sessionID, cursor))
	if err != nil {
		return nil, "", cursor, false, false
	}
	msgs, model = opencodeRows(out)
	reset = cursor == ""
	if reset {
		msgs = boundMessages(msgs)
	}
	newCursor = cursor
	if n := opencodeMaxRaw(out); n > 0 {
		newCursor = strconv.FormatInt(n, 10)
	}
	return msgs, model, newCursor, reset, true
}

// opencodeMaxRaw is the newest row time in a `sqlite3 -json` reply, in the
// database's own units, so it can be fed straight back as a cursor.
func opencodeMaxRaw(out []byte) int64 {
	var rows []map[string]json.RawMessage
	if json.Unmarshal(out, &rows) != nil {
		return 0
	}
	var max int64
	for _, r := range rows {
		for _, k := range []string{"time_created", "ts", "time", "created"} {
			v, ok := r[k]
			if !ok {
				continue
			}
			var n json.Number
			if json.Unmarshal(v, &n) == nil {
				if i, err := n.Int64(); err == nil && i > max {
					max = i
				}
			}
			break
		}
	}
	return max
}

// opencodeRows reads the JSON array `sqlite3 -json` prints: one object per
// message row, tolerant of the column spellings the harness's schema uses.
func opencodeRows(data []byte) ([]convMessage, string) {
	var rows []map[string]json.RawMessage
	if json.Unmarshal(data, &rows) != nil {
		return nil, ""
	}
	var msgs []convMessage
	var model string
	for _, row := range rows {
		role := rawString(row, "role")
		if role != "user" && role != "assistant" {
			continue
		}
		body := firstRaw(row, "content", "text", "body", "parts")
		text, thinking, calls, ids := contentText(body)
		calls, ids = assistantTools(role, calls, ids)
		m := convMessage{
			ID:        firstNonEmpty(rawString(row, "id"), hashID(string(body))),
			Role:      role,
			Text:      text,
			Thinking:  thinking,
			ToolCalls: calls,
			TS:        rawTS(row, "time_created", "ts", "time", "created"),
			toolIDs:   ids,
		}
		if s := rawString(row, "model"); s != "" {
			model = s
		}
		if m.Text == "" && m.Thinking == "" && m.ToolCalls == 0 {
			continue
		}
		msgs = append(msgs, m)
	}
	return coalesce(msgs), model
}
