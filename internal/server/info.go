package server

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"charm.land/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// cmdInfo prints plain-text room info for agents and admins: online boxes and
// their labels. Box-only keys are denied (a box can't see the room).
func (s *Server) cmdInfo(sess ssh.Session) int {
	room, mem, ok := s.Mesh.Store.Lookup(sessionKey(sess))
	if !ok || (!mem.Has(proto.RoleAdmin) && !mem.Has(proto.RoleAgent)) {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: permission denied (info needs an agent or admin key)")
		return 1
	}
	s.writeInfo(sess, room, mem, s.Mesh.Online(room.ID), time.Now())
	return 0
}

func (s *Server) writeInfo(w io.Writer, room store.Room, me store.Member, online []mesh.NodeInfo, now time.Time) {
	on := map[string]mesh.NodeInfo{}
	for _, n := range online {
		on[n.Name] = n
	}
	jump := s.Public.Jump()
	fmt.Fprintf(w, "room %s · you are %s [%s]\n", room.ID, me.Name, strings.Join(me.Roles, "+"))

	if me.Has(proto.RoleAdmin) {
		fmt.Fprintln(w, "\nagent:")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		n := 0
		for _, m := range room.Members {
			if r, _ := mesh.NodeRole(m); r != proto.RoleAgent {
				continue
			}
			n++
			if node, ok := on[m.Name]; ok {
				fmt.Fprintf(tw, "  %s\tonline\tup %s\tmux=%s\tssh -J %s agent\n",
					m.Name, since(now, node.Since), node.Mux, jump)
			} else {
				fmt.Fprintf(tw, "  %s\toffline\t\t\t\n", m.Name)
			}
		}
		tw.Flush()
		if n == 0 {
			fmt.Fprintln(w, "  (none authorized)")
		}
	}

	fmt.Fprintln(w, "\nboxes:")
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	n := 0
	for _, m := range room.Members {
		if r, _ := mesh.NodeRole(m); r != proto.RoleBox {
			continue
		}
		n++
		if node, ok := on[m.Name]; ok {
			fmt.Fprintf(tw, "  %s\tonline\tup %s\t%s\tssh -J %s box+%s\n",
				m.Name, since(now, node.Since), strings.Join(node.Labels, ", "), jump, m.Name)
		} else {
			fmt.Fprintf(tw, "  %s\toffline\t\t\t\n", m.Name)
		}
	}
	tw.Flush()
	if n == 0 {
		fmt.Fprintln(w, "  (none authorized)")
	}
}

func since(now, t time.Time) string {
	d := now.Sub(t).Round(time.Second)
	if d >= time.Hour {
		d = d.Round(time.Minute)
	}
	return d.String()
}
