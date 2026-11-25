package server

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"charm.land/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
)

// cmdInfo prints plain-text room info: the nodes the caller can reach
// (every node for admins), their status and labels.
func (s *Server) cmdInfo(sess ssh.Session) int {
	room, mem, ok := s.Mesh.Store.Lookup(sessionKey(sess))
	if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: permission denied (this key is not in a room)")
		return 1
	}
	s.writeInfo(sess, room, mem, s.Mesh.Online(room.ID))
	return 0
}

// writeInfo prints what you need to act (PLAN-M3 §6): one line per node
// you can reach — its name with the apps found on it, OS/arch, and the login
// command. Forward commands live in the TUI (enter on a node) and `help`.
func (s *Server) writeInfo(w io.Writer, room store.Room, me store.Member, online []mesh.NodeInfo) {
	on := map[string]mesh.NodeInfo{}
	for _, n := range online {
		on[n.Key] = n
	}
	jump := s.Public.Jump()
	nodes := mesh.Reachable(room, me)
	if me.Admin {
		fmt.Fprintf(w, "room %s · you are %s\n\n", room.ID, me.Name)
	} else {
		fmt.Fprintf(w, "room %s · you are %s · nodes you can reach\n\n", room.ID, me.Name)
	}
	if len(nodes) == 0 {
		if me.Admin {
			fmt.Fprintln(w, "no nodes yet: add a key in `ssh "+jump+"`, then run `ssh "+jump+" connect | sh` on it")
		} else {
			fmt.Fprintln(w, "none: an admin can make nodes reachable by other nodes")
		}
		return
	}
	var buf bytes.Buffer
	tw := tabwriter.NewWriter(&buf, 0, 0, 3, ' ', 0)
	for _, m := range nodes {
		node, ok := on[m.Key]
		if !ok {
			fmt.Fprintf(tw, "%s\toffline\t\n", m.Name)
			continue
		}
		name := m.Name
		if len(node.Apps) > 0 {
			var apps []string
			for _, a := range node.Apps {
				if a.Version != "" {
					apps = append(apps, a.ID+"/"+a.Version)
				} else {
					apps = append(apps, a.ID)
				}
			}
			name += " (" + strings.Join(apps, ", ") + ")"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", name, orDash(node.Platform), mesh.JumpCmd(jump, m.Name))
	}
	tw.Flush()
	for _, line := range strings.SplitAfter(buf.String(), "\n") {
		if line != "" {
			fmt.Fprintln(w, strings.TrimRight(line, " \n"))
		}
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
