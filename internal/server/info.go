package server

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"charm.land/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
)

// noteColW caps the inline note column in `info`; a note that fits stays on
// the node's line. Longer notes move onto their own wrapped line(s) (see
// noteBlockW) so they cannot stretch the table or push the ssh command off
// the line.
const noteColW = 30

// noteBlockW is the wrap width for a long note printed under its node.
const noteBlockW = 74

// cmdInfo prints plain-text room info: the nodes the caller can reach
// (every node for admins), their status and labels.
func (s *Server) cmdInfo(sess ssh.Session) int {
	room, mem, ok, err := s.Mesh.Store.Lookup(sessionKey(sess))
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrUnavailable)
		return 1
	}
	if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: permission denied (this key is not in a room)")
		return 1
	}
	s.writeInfo(sess, room, mem, s.Mesh.Online(room.ID))
	return 0
}

// writeInfo prints what you need to act (PLAN-M3 §6): one block per node you
// can reach — its name, OS/arch and the login command (followed by the region
// of the edge holding the node's tunnel when it has one), its note, and then
// a blank line before the next node. A note that does not fit the inline
// column wraps in full under its node.
func (s *Server) writeInfo(w io.Writer, room store.Room, me store.Member, online []mesh.NodeInfo) {
	on := map[string]mesh.NodeInfo{}
	for _, n := range online {
		on[n.Key] = n
	}
	jump := s.Public.Jump()
	relay := s.Public.Host
	nodes := mesh.Reachable(room, me)
	if me.Admin {
		fmt.Fprintf(w, "room %s · you are %s\n\n", room.ID, me.Name)
	} else {
		fmt.Fprintf(w, "room %s · you are %s · nodes you can reach\n\n", room.ID, me.Name)
	}
	if len(nodes) == 0 {
		if me.Admin {
			fmt.Fprintln(w, "no nodes yet: press i in `ssh "+jump+"` for an invite code, or add a key there,")
			fmt.Fprintln(w, "then run `ssh "+jump+" connect --daemon | sh` on the machine")
		} else {
			fmt.Fprintln(w, "none: an admin can make nodes reachable by other nodes")
		}
		return
	}
	nameW, statusW := 0, 0
	maxNote := 0
	type row struct{ name, status, note, cmd string }
	rows := make([]row, 0, len(nodes))
	for _, m := range nodes {
		r := row{name: m.Name, note: store.NormalizeNote(m.Note)}
		if node, ok := on[m.Key]; ok {
			r.status = orDash(node.Platform)
			r.cmd = mesh.JumpCmd(relay, m.Name)
			if node.Region != "" {
				r.cmd += " · " + node.Region // the region of the edge holding its tunnel
			}
		} else {
			r.status = "offline"
		}
		rows = append(rows, r)
		nameW = max(nameW, utf8.RuneCountInString(r.name))
		statusW = max(statusW, utf8.RuneCountInString(r.status))
		maxNote = max(maxNote, utf8.RuneCountInString(r.note))
	}
	// Short notes stay as an inline column (dense and scannable); a long note
	// moves onto its own line so it reads as prose instead of a narrow strip.
	// Either way one blank line separates the nodes.
	if maxNote <= noteColW {
		noteW := 0
		for _, r := range rows {
			if r.cmd != "" {
				noteW = max(noteW, min(utf8.RuneCountInString(r.note), noteColW))
			}
		}
		indent := nameW + 3 + statusW + 3
		for i, r := range rows {
			if i > 0 {
				fmt.Fprintln(w)
			}
			segs := wrapWords(r.note, noteColW)
			if len(segs) == 0 {
				segs = []string{""}
			}
			line := padRight(r.name, nameW) + "   " + padRight(r.status, statusW) + "   "
			if r.cmd != "" {
				line += padRight(segs[0], noteW) + "   " + r.cmd
			} else {
				line += segs[0]
			}
			fmt.Fprintln(w, strings.TrimRight(line, " "))
			for _, seg := range segs[1:] {
				fmt.Fprintln(w, strings.Repeat(" ", indent)+seg)
			}
		}
		return
	}
	for i, r := range rows {
		if i > 0 {
			fmt.Fprintln(w)
		}
		line := padRight(r.name, nameW) + "   " + padRight(r.status, statusW)
		if r.cmd != "" {
			line += "   " + r.cmd
		}
		fmt.Fprintln(w, strings.TrimRight(line, " "))
		for _, seg := range wrapWords(r.note, noteBlockW) {
			fmt.Fprintln(w, "  "+seg)
		}
	}
}

// padRight pads s to w runes with spaces. Info's columns are ASCII (names,
// platforms, commands); only the note may be non-ASCII, and it is never
// padded by display width, so rune count matches the old tabwriter behavior.
func padRight(s string, w int) string {
	if d := w - utf8.RuneCountInString(s); d > 0 {
		return s + strings.Repeat(" ", d)
	}
	return s
}

// wrapWords word-wraps s to at most w runes per line, hard-breaking any word
// longer than w. It returns nil for an empty note.
func wrapWords(s string, w int) []string {
	if s == "" {
		return nil
	}
	if w <= 0 {
		return []string{s}
	}
	var lines []string
	cur := ""
	for _, word := range strings.Fields(s) {
		switch {
		case cur == "":
			cur = word
		case utf8.RuneCountInString(cur)+1+utf8.RuneCountInString(word) <= w:
			cur += " " + word
			continue
		default:
			lines = append(lines, cur)
			cur = word
		}
		for utf8.RuneCountInString(cur) > w {
			r := []rune(cur)
			lines = append(lines, string(r[:w]))
			cur = string(r[w:])
		}
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	return lines
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
