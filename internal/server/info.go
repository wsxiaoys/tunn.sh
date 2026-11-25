package server

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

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
	s.writeInfo(sess, room, mem, s.Mesh.Online(room.ID), time.Now())
	return 0
}

func (s *Server) writeInfo(w io.Writer, room store.Room, me store.Member, online []mesh.NodeInfo, now time.Time) {
	on := map[string]mesh.NodeInfo{}
	for _, n := range online {
		on[n.Key] = n
	}
	jump := s.Public.Jump()
	fmt.Fprintf(w, "room %s · you are %s (%s)\n", room.ID, me.Name, me.Label())

	nodes := mesh.Reachable(room, me)
	if me.Admin {
		fmt.Fprintln(w, "\nnodes:")
	} else {
		fmt.Fprintln(w, "\nnodes you can reach:")
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, m := range nodes {
		reach := "admins only"
		if m.Reachable {
			reach = "reachable"
		}
		node, ok := on[m.Key]
		if !ok {
			fmt.Fprintf(tw, "  %s\toffline\t\t%s\t\t\n", m.Name, reach)
			continue
		}
		info := node.Labels
		if node.Shell != "" {
			info = append([]string{"shell=" + node.Shell}, info...)
		}
		fmt.Fprintf(tw, "  %s\tonline\tup %s\t%s\t%s\tssh -J %s %s\n",
			m.Name, since(now, node.Since), reach, strings.Join(info, ", "), jump, m.Name)
	}
	tw.Flush()
	if len(nodes) == 0 {
		if me.Admin {
			fmt.Fprintln(w, "  (none authorized)")
		} else {
			fmt.Fprintln(w, "  (none: an admin can make nodes reachable by other nodes)")
		}
	}
}

func since(now, t time.Time) string {
	d := now.Sub(t).Round(time.Second)
	if d >= time.Hour {
		d = d.Round(time.Minute)
	}
	return d.String()
}
