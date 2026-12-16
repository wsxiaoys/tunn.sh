package server

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"charm.land/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// noteColW caps the inline note column in `info`; a note that fits stays on
// the node's line. Longer notes move onto their own wrapped line(s) (see
// noteBlockW) so they cannot stretch the table or push the ssh command off
// the line.
const noteColW = 30

// noteBlockW is the wrap width for a long note printed under its node.
const noteBlockW = 74

// infoWatchCoalesce and infoWatchTick pace `info --watch` rebuilds: rapid
// bursts coalesce over 50 ms and a 30 s safety ticker catches any missed wake.
var (
	infoWatchCoalesce = 50 * time.Millisecond
	infoWatchTick     = 30 * time.Second
)

// cmdInfo prints room info: the nodes the caller can reach (every node for
// devices), their status and labels. With --json it prints the same data as one
// JSON object on stdout instead of the aligned plain-text table, for the
// Flutter client and other programmatic callers. With --watch (which implies
// --json) it prints the initial JSON line and then a new line whenever the
// room's nodes or their agents change, until the session closes.
func (s *Server) cmdInfo(sess ssh.Session, args []string) int {
	res, ok, err := s.Mesh.Store.Lookup(sessionKey(sess))
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrUnavailable)
		return 1
	}
	return s.cmdInfoWithLookup(sess, args, res, ok)
}

func (s *Server) cmdInfoWithLookup(sess ssh.Session, args []string, res store.LookupResult, ok bool) int {
	jsonOut := false
	watch := false
	for _, a := range args {
		switch a {
		case "--json":
			jsonOut = true
		case "--watch":
			watch = true
			jsonOut = true
		default:
			fmt.Fprintf(sess.Stderr(), "tunn.sh: unknown flag %q\n", a)
			fmt.Fprintln(sess.Stderr(), "tunn.sh: usage: info [--json] [--watch]")
			return 2
		}
	}
	if watch {
		return s.watchInfo(sess, sessionKey(sess))
	}
	if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: permission denied (this key is not in a room)")
		return 1
	}
	online := s.Mesh.Online(res.Room.ID)
	if jsonOut {
		return s.writeInfoJSON(sess, res.Room, res, online)
	}
	s.writeInfo(sess, res.Room, res, online)
	return 0
}

// watchInfo streams newline-delimited infoOutput JSON snapshots on sess: one
// initial line, then a new line whenever s.Mesh.Watch() wakes (coalesced over
// infoWatchCoalesce) or infoWatchTick fires and the rendered JSON changed.
func (s *Server) watchInfo(sess ssh.Session, key string) int {
	ch := s.Mesh.Watch()
	res, ok, err := s.Mesh.Store.Lookup(key)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrUnavailable)
		return 1
	}
	if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: permission denied (this key is not in a room)")
		return 1
	}
	online := s.Mesh.Online(res.Room.ID)
	line, err := s.marshalInfoJSON(res.Room, res, online)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	if _, err := fmt.Fprintln(sess, string(line)); err != nil {
		return 0
	}
	last := string(line)

	ctx := sess.Context()
	ticker := time.NewTicker(infoWatchTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return 0
		case <-ch:
			if infoWatchCoalesce > 0 {
				t := time.NewTimer(infoWatchCoalesce)
				select {
				case <-ctx.Done():
					t.Stop()
					return 0
				case <-t.C:
				}
			}
		case <-ticker.C:
		}
		ch = s.Mesh.Watch()
		res, ok, err := s.Mesh.Store.Lookup(key)
		if err != nil {
			continue
		}
		if !ok {
			return 0
		}
		online := s.Mesh.Online(res.Room.ID)
		line, err := s.marshalInfoJSON(res.Room, res, online)
		if err != nil {
			continue
		}
		if string(line) == last {
			continue
		}
		if _, err := fmt.Fprintln(sess, string(line)); err != nil {
			return 0
		}
		last = string(line)
	}
}

// infoOutput is the one JSON line `info --json` prints: the room, the caller,
// and the nodes the caller may reach. Nodes is never null in the output — a
// caller with no reachable node prints an empty list — so the caller always
// parses an array.
type infoOutput struct {
	Room  string     `json:"room"`
	Self  string     `json:"self"`
	Nodes []infoNode `json:"nodes"`
}

// infoClient is an online node's reported client build plus its verdict
// against the build the fleet serves for that platform ("current", "behind",
// or "unknown"). A legacy node that reported no build carries only
// Status="unknown".
type infoClient struct {
	Version string `json:"version,omitempty"`
	Commit  string `json:"commit,omitempty"`
	SHA256  string `json:"sha256,omitempty"`
	Status  string `json:"status"` // "current" | "behind" | "unknown"
}

// infoNode is one reachable node: its name and note always; its platform and
// host key while it is online. HostKey is omitted when the node reported none.
type infoNode struct {
	Name       string `json:"name"`
	Online     bool   `json:"online"`
	Platform   string `json:"platform,omitempty"`
	Note       string `json:"note"`
	Restricted bool   `json:"restricted,omitempty"`
	HostKey    string `json:"host_key,omitempty"`
	// NAT is the node's NAT classification (internal/stun taxonomy), so a
	// caller can tell why WAN punching is unavailable. Omitted when the node
	// reported none (an old node).
	NAT string `json:"nat,omitempty"`
	// Relay reports whether the online node advertises the StreamRelay
	// capability (making it a peer-relay and QUIC network exit candidate).
	// Omitted when false or offline so legacy/non-relay JSON stays identical.
	Relay bool `json:"relay,omitempty"`
	// Shell is the node's advertised --shell command line (e.g. "herdr",
	// "zellij attach -c tunn"). The flutter client reads it to offer the matching
	// multiplexer key. Omitted when the node reported none (an old node) or is
	// offline, so a plain-shell node carries no extra field.
	Shell string `json:"shell,omitempty"`
	// Region is the Fly edge region the node's lease is held on (e.g. "sjc"),
	// replicated across edges. Omitted when the node reported none (an old
	// node, or a local single-edge server).
	Region string `json:"region,omitempty"`
	// Client is the online node's running client build and its verdict against
	// the served build ("current", "behind", or "unknown"). Omitted for offline
	// nodes; an online legacy node that reported nothing carries status "unknown".
	Client *infoClient `json:"client,omitempty"`
	// Since is when the node's current lease began, i.e. its uptime anchor.
	// Omitted when the node reported none (an old node or offline), so a
	// legacy node's info line is unchanged.
	Since *time.Time `json:"since,omitempty"`
	// Blob is the online node's sealed agent snapshot, trimmed to the caller's
	// single key entry. Omitted when the node is offline, has no blob, or has
	// no entry for this caller.
	Blob *proto.AgentsBlob `json:"blob,omitempty"`
}

// onlineAgents batch-reads the sealed agent blobs for the online nodes once.
func (s *Server) onlineAgents(online []mesh.NodeInfo) map[string]*proto.AgentsBlob {
	if s.Mesh == nil || len(online) == 0 {
		return nil
	}
	keys := make([]string, len(online))
	for i, n := range online {
		keys[i] = n.Key
	}
	return s.Mesh.Agents(keys)
}

// marshalInfoJSON builds and marshals one infoOutput JSON line.
func (s *Server) marshalInfoJSON(room store.Room, me store.LookupResult, online []mesh.NodeInfo) ([]byte, error) {
	return marshalInfoJSONWithAgents(room, me, online, s.onlineAgents(online), s.servedClientSum)
}

// trimBlobForCaller returns a copy of b containing only the caller's single
// key entry, or nil when b is nil or has no entry for fp.
func trimBlobForCaller(b *proto.AgentsBlob, fp string) *proto.AgentsBlob {
	if b == nil || fp == "" {
		return nil
	}
	entry, ok := b.Keys[fp]
	if !ok {
		return nil
	}
	return &proto.AgentsBlob{
		CT:   b.CT,
		Sig:  b.Sig,
		Keys: map[string]string{fp: entry},
	}
}

// infoNodes returns the nodes to show in `info` (text, --json and --watch) for
// caller me: a restricted node-only caller sees only itself; every other caller
// sees the nodes it can reach (every node for devices, including dual-key
// callers whose node entry is restricted).
func infoNodes(room store.Room, me store.LookupResult) []store.Node {
	if me.Device == nil && me.Node != nil && me.Node.Restricted {
		return []store.Node{*me.Node}
	}
	return mesh.Reachable(room, me)
}

func marshalInfoJSONWithAgents(room store.Room, me store.LookupResult, online []mesh.NodeInfo, blobs map[string]*proto.AgentsBlob, served func(platform string) string) ([]byte, error) {
	if served == nil {
		served = func(string) string { return "" }
	}
	on := map[string]mesh.NodeInfo{}
	for _, n := range online {
		on[n.Key] = n
	}
	callerFP := me.Fingerprint()
	nodes := infoNodes(room, me)
	out := infoOutput{Room: room.ID, Self: me.Name(), Nodes: make([]infoNode, 0, len(nodes))}
	for _, m := range nodes {
		n := infoNode{Name: m.Name, Note: store.NormalizeNote(m.Note), Restricted: m.Restricted}
		if node, ok := on[m.Key]; ok {
			n.Online = true
			n.Platform = node.Platform
			n.HostKey = node.HostKey
			n.NAT = node.NAT
			n.Relay = node.Serves(proto.StreamRelay)
			n.Shell = node.Shell
			n.Region = node.Region
			n.Client = buildInfoClient(node, served(node.Platform))
			if !node.Since.IsZero() {
				since := node.Since
				n.Since = &since
			}
			if b := trimBlobForCaller(blobs[m.Key], callerFP); b != nil {
				n.Blob = b
			}
		}
		out.Nodes = append(out.Nodes, n)
	}
	return json.Marshal(out)
}

// writeInfoJSON prints the reachable nodes as one JSON object on stdout, the
// structured twin of writeInfo. The note is the full normalized note, never
// truncated.
func (s *Server) writeInfoJSON(w io.Writer, room store.Room, me store.LookupResult, online []mesh.NodeInfo) int {
	b, err := s.marshalInfoJSON(room, me, online)
	if err != nil {
		fmt.Fprintf(w, "tunn.sh: %v\n", err)
		return 1
	}
	fmt.Fprintln(w, string(b))
	return 0
}

// writeInfo prints what you need to act: one block per node you
// can reach — its name, OS/arch and the login command, its note, and then
// a blank line before the next node. A note that does not fit the inline
// column wraps in full under its node.
func (s *Server) writeInfo(w io.Writer, room store.Room, me store.LookupResult, online []mesh.NodeInfo) {
	on := map[string]mesh.NodeInfo{}
	for _, n := range online {
		on[n.Key] = n
	}
	jump := s.Public.Jump()
	nodes := infoNodes(room, me)
	onCount := 0
	hasClient := false
	for _, m := range nodes {
		if node, ok := on[m.Key]; ok {
			onCount++
			if node.Client != nil {
				hasClient = true
			}
		}
	}
	if len(nodes) == 0 {
		if me.IsDevice() {
			fmt.Fprintf(w, "room %s · you are %s\n\n", room.ID, me.Name())
			fmt.Fprintln(w, "no nodes yet: press i in `ssh "+jump+"` for an invite code, or add a key there,")
			fmt.Fprintln(w, "then run `ssh "+jump+" connect | sh` on the machine")
		} else {
			fmt.Fprintf(w, "room %s · you are %s · nodes you can reach\n\n", room.ID, me.Name())
			fmt.Fprintln(w, "none")
		}
		return
	}
	// The online/total count makes the header a one-glance health summary of
	// the whole room; it is omitted only when there is no node to count.
	if me.IsDevice() {
		fmt.Fprintf(w, "room %s · you are %s (%d/%d online)\n\n", room.ID, me.Name(), onCount, len(nodes))
	} else {
		fmt.Fprintf(w, "room %s · you are %s · nodes you can reach (%d/%d online)\n\n", room.ID, me.Name(), onCount, len(nodes))
	}
	nameW, statusW, netW, buildW := 0, 0, 0, 0
	maxNote := 0
	type row struct {
		name, status, net, build, note, cmd string
	}
	rows := make([]row, 0, len(nodes))
	for _, m := range nodes {
		r := row{name: m.Name, note: store.NormalizeNote(m.Note)}
		if node, ok := on[m.Key]; ok {
			r.status = orDash(node.Platform)
			r.net = netLabel(node)
			if hasClient {
				r.build = clientLabel(node, s.servedClientSum(node.Platform))
			}
			r.cmd = mesh.JumpCmd(m.Name)
		} else {
			r.status = "offline"
		}
		rows = append(rows, r)
		nameW = max(nameW, utf8.RuneCountInString(r.name))
		statusW = max(statusW, utf8.RuneCountInString(r.status))
		netW = max(netW, utf8.RuneCountInString(r.net))
		buildW = max(buildW, utf8.RuneCountInString(r.build))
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
		if netW > 0 {
			indent += netW + 3
		}
		if buildW > 0 {
			indent += buildW + 3
		}
		for i, r := range rows {
			if i > 0 {
				fmt.Fprintln(w)
			}
			segs := wrapWords(r.note, noteColW)
			if len(segs) == 0 {
				segs = []string{""}
			}
			line := padRight(r.name, nameW) + "   " + padRight(r.status, statusW) + "   "
			if netW > 0 {
				line += padRight(r.net, netW) + "   "
			}
			if buildW > 0 {
				line += padRight(r.build, buildW) + "   "
			}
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
		if netW > 0 {
			line += "   " + padRight(r.net, netW)
		}
		if buildW > 0 {
			line += "   " + padRight(r.build, buildW)
		}
		if r.cmd != "" {
			line += "   " + r.cmd
		}
		fmt.Fprintln(w, strings.TrimRight(line, " "))
		for _, seg := range wrapWords(r.note, noteBlockW) {
			fmt.Fprintln(w, "  "+seg)
		}
	}
}

// netLabel is the compact `region · nat · up <dur>` cell written for an online
// node, joining only the parts the node actually reported. Region and NAT come
// from the node's lease; the uptime is measured from Since. It returns "" when
// the node reported none of them (an old node), so a room full of legacy nodes
// renders no `net` column at all.
func netLabel(n mesh.NodeInfo) string {
	parts := make([]string, 0, 3)
	if n.Region != "" {
		parts = append(parts, n.Region)
	}
	if n.NAT != "" {
		parts = append(parts, n.NAT)
	}
	if !n.Since.IsZero() {
		parts = append(parts, "up "+formatUptime(time.Since(n.Since)))
	}
	return strings.Join(parts, " · ")
}

// servedClientSum is the sha256 of the tunn client THIS server serves for
// platform — the same value the welcome carries as Build — or "" when it serves
// none for that platform. The served sha256 is a fleet constant for a
// (release, platform), so the verdict against a node's build is computed here at
// render time instead of being frozen into the node's lease at connect time
// (which would also go stale across a server release while the node stays
// connected). Nil-safe: a bare test fixture has no clientSet.
func (s *Server) servedClientSum(platform string) string {
	if s == nil || s.clients == nil || platform == "" {
		return ""
	}
	c, ok := s.clients.get(platform)
	if !ok {
		return ""
	}
	return c.sum()
}

// clientStatus compares a node's reported client build against the sha256 the
// fleet serves for its platform. A node that reported nothing, or whose sha256
// or served sha256 is empty, is "unknown" — never "behind".
func clientStatus(c *proto.ClientBuild, served string) string {
	if c == nil || c.SHA256 == "" || served == "" {
		return "unknown"
	}
	if c.SHA256 == served {
		return "current"
	}
	return "behind"
}

// buildInfoClient builds the JSON client summary for an online node, with its
// verdict against served (the sha256 the fleet serves for its platform).
func buildInfoClient(n mesh.NodeInfo, served string) *infoClient {
	ic := &infoClient{Status: clientStatus(n.Client, served)}
	if n.Client != nil {
		ic.Version = n.Client.Version
		ic.Commit = n.Client.Commit
		ic.SHA256 = n.Client.SHA256
	}
	return ic
}

// clientLabel renders a compact build cell for an online node: its commit (or
// the first 12 chars of sha256 when commit is empty) and its verdict against
// served ("current", "behind", or "unknown"). A node that reported nothing
// renders "unknown", never "behind".
func clientLabel(n mesh.NodeInfo, served string) string {
	status := clientStatus(n.Client, served)
	if n.Client == nil {
		return status
	}
	id := n.Client.Commit
	if id == "" {
		id = n.Client.SHA256
		if len(id) > 12 {
			id = id[:12]
		}
	}
	if id == "" {
		return status
	}
	return id + " (" + status + ")"
}

// formatUptime renders a duration tersely for the net column: sub-minute as
// `<1m`, then whole minutes under an hour, whole hours under two days, and
// whole days beyond that.
func formatUptime(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "<1m"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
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
