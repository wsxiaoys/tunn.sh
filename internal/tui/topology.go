package tui

import (
	"fmt"
	"sort"
	"strings"

	"tunn.sh/internal/mesh"
)

// The [3] mesh tab: the room's topology. Each edge that holds one of the
// room's node tunnels is a group (region, short id) with its nodes beneath,
// and the edge serving this TUI is marked. Only real data is drawn: edges
// are derived from the nodes' leases (mesh.Online), so an edge with none of
// this room's nodes does not appear, and edge↔edge splice links are not
// drawn (no per-peer counter exists). A node's live sessions are counted on
// the edge holding it, so they show only for nodes this edge holds.

const (
	meshNameW     = listNameW
	meshPlatformW = 14 // "darwin/arm64" plus a space
	meshEdgeIDW   = 8  // short edge id
)

// meshEdge is one edge of the topology and the room's nodes it holds.
type meshEdge struct {
	id, region string
	here       bool // the edge serving this TUI
	nodes      []mesh.NodeInfo
}

// meshEdges groups the room's online nodes by the edge holding each tunnel:
// the serving edge first, then by region and id. Nodes stay sorted by name.
func (m Model) meshEdges() []meshEdge {
	byID := map[string]*meshEdge{}
	var out []*meshEdge
	for _, mem := range m.nodes() {
		n, ok := m.onlineNode(mem)
		if !ok {
			continue
		}
		e := byID[n.EdgeID]
		if e == nil {
			e = &meshEdge{id: n.EdgeID, region: n.Region, here: n.EdgeID == m.edgeID}
			byID[n.EdgeID] = e
			out = append(out, e)
		}
		if e.region == "" {
			e.region = n.Region
		}
		e.nodes = append(e.nodes, n)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.here != b.here {
			return a.here
		}
		if a.region != b.region {
			return a.region < b.region
		}
		return a.id < b.id
	})
	res := make([]meshEdge, len(out))
	for i, e := range out {
		res[i] = *e
	}
	return res
}

// meshLines renders the whole topology, one string per line.
func (m Model) meshLines(W int) []string {
	t := m.theme
	edges := m.meshEdges()
	online := 0
	remote := false
	for _, e := range edges {
		online += len(e.nodes)
		remote = remote || !e.here
	}
	var offline []string
	for _, mem := range m.nodes() {
		if _, ok := m.onlineNode(mem); !ok {
			offline = append(offline, mem.Name)
		}
	}

	plural := func(n int, one string) string {
		if n == 1 {
			return fmt.Sprintf("%d %s", n, one)
		}
		return fmt.Sprintf("%d %ss", n, one)
	}
	lines := []string{t.Bold.Render("mesh") + t.Muted.Render("  "+plural(len(edges), "edge")+" · "+
		plural(online, "node")+" online")}
	if len(edges) == 0 {
		lines = append(lines, t.Muted.Render("No nodes online. A node appears under the edge holding its tunnel."))
	}
	// The name column gives way on a narrow terminal so a held node's
	// session count still fits: tree (6) + name + platform + "N sessions".
	nameW := min(max(W-6-meshPlatformW-len("10 sessions"), 8), meshNameW)
	b := t.Border
	for i, e := range edges {
		last := i == len(edges)-1
		branch, spine := "├─", "│ "
		if last {
			branch, spine = "└─", "  "
		}
		glyph, label := t.Muted.Render("◇ "), t.Text.Bold(true)
		if e.here {
			glyph = t.Accent.Render("◆ ")
		}
		var head string
		switch {
		case e.region != "":
			head = label.Render(e.region)
			if e.id != "" {
				head += t.Muted.Render("  " + shortEdge(e.id))
			}
		case e.id != "":
			head = label.Render(shortEdge(e.id))
		default:
			head = label.Render("this edge")
		}
		left := b.Render(branch) + glyph + head
		right := ""
		if e.here {
			right = t.Accent.UnsetBold().Render("you are here")
		}
		lines = append(lines, justify(left, right, W))
		for j, n := range e.nodes {
			leaf := "├── "
			if j == len(e.nodes)-1 {
				leaf = "└── "
			}
			row := b.Render(spine+leaf) +
				padRight(t.Text.Render(truncate(n.Name, nameW-1)), nameW) +
				padRight(t.Muted.Render(truncate(n.Platform, meshPlatformW-1)), meshPlatformW)
			if e.here {
				row += m.sessions(n.Streams)
			}
			lines = append(lines, row)
		}
	}
	if len(offline) > 0 {
		lines = append(lines, "", t.Muted.Render(truncate("offline  "+strings.Join(offline, " · "), W)))
	}
	if remote {
		lines = append(lines, t.Muted.Render(truncate("Live sessions are counted on the edge holding a node.", W)))
	}
	return lines
}

// sessions labels a held node's live sessions; an idle node reads muted.
func (m Model) sessions(n int64) string {
	switch n {
	case 0:
		return m.theme.Muted.Render("idle")
	case 1:
		return m.theme.Text.Render("1 session")
	}
	return m.theme.Text.Render(fmt.Sprintf("%d sessions", n))
}

// meshMaxScroll is how far the topology scrolls: when it overflows the
// body, the last line is a "… N more" hint.
func (m Model) meshMaxScroll(W int) int {
	n := len(m.meshLines(W))
	if n <= bodyH {
		return 0
	}
	return n - (bodyH - 1)
}

func (m Model) meshView(W int) string {
	lines := m.meshLines(W)
	if len(lines) <= bodyH {
		return strings.Join(lines, "\n")
	}
	start := min(m.scroll, m.meshMaxScroll(W))
	end := start + bodyH - 1
	out := append([]string(nil), lines[start:end]...)
	if more := len(lines) - end; more > 0 {
		out = append(out, m.theme.Muted.Render(fmt.Sprintf("  … %d more", more)))
	} else {
		out = append(out, "")
	}
	return strings.Join(out, "\n")
}

// shortEdge is an edge id's prefix: enough to tell edges apart, and the full
// id is in the nodes tab's detail block.
func shortEdge(id string) string {
	if len(id) > meshEdgeIDW {
		return id[:meshEdgeIDW]
	}
	return id
}
