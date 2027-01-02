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
	if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: permission denied (this key is not in a room)")
		return 1
	}
	if watch {
		return s.watchInfo(sess, sessionKey(sess), res, ok)
	}
	online := s.Mesh.Online(res.Room.ID)
	if jsonOut {
		return s.writeInfoJSON(sess, res.Room, res, online)
	}
	s.writeInfo(sess, res.Room, res, online)
	return 0
}

// watchInfo streams newline-delimited infoOutput JSON snapshots on sess: one
// initial line, then a new line whenever the room's sharded watcher wakes
// (coalesced over infoWatchCoalesce) or infoWatchTick fires and the rendered
// JSON changed.
func (s *Server) watchInfo(sess ssh.Session, key string, res store.LookupResult, ok bool) int {
	if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: permission denied (this key is not in a room)")
		return 1
	}
	roomID := res.Room.ID
	w := s.Mesh.WatchRoom(roomID, mesh.WatchAll)
	defer func() { w.Close() }()

	// Re-read after subscribing so no change between the initial Lookup and
	// WatchRoom is missed.
	var err error
	res, ok, err = s.Mesh.Store.Lookup(key)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrUnavailable)
		return 1
	}
	if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: permission denied (this key is not in a room)")
		return 1
	}
	if res.Room.ID != roomID {
		w.Close()
		roomID = res.Room.ID
		w = s.Mesh.WatchRoom(roomID, mesh.WatchAll)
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
		case <-w.C():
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
		// Drain any coalesced wake accumulated during the debounce window
		// before reading state; any event arriving after this point buffers
		// into w.C() and is handled on the next iteration.
		select {
		case <-w.C():
		default:
		}
		res, ok, err := s.Mesh.Store.Lookup(key)
		if err != nil {
			continue
		}
		if !ok {
			return 0
		}
		if res.Room.ID != roomID {
			w.Close()
			roomID = res.Room.ID
			w = s.Mesh.WatchRoom(roomID, mesh.WatchAll)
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
// the nodes the caller may reach, and (for device callers) the room's devices.
// Nodes is never null in the output — a caller with no reachable node prints
// an empty list — so the caller always parses an array. Devices is populated
// (as a non-null array, empty if none) only when the caller is a device, and
// omitted for node-only callers.
type infoOutput struct {
	Room    string        `json:"room"`
	Self    string        `json:"self"`
	Nodes   []infoNode    `json:"nodes"`
	Devices *[]infoDevice `json:"devices,omitempty"`
}

// infoDevice is one authorized device in the room, emitted in info --json for
// device callers.
type infoDevice struct {
	Name        string    `json:"name"`
	Fingerprint string    `json:"fingerprint"`
	Self        bool      `json:"self"`
	Added       time.Time `json:"added"`
}

// infoClient is an online node's reported client build.
type infoClient struct {
	Version string `json:"version,omitempty"`
	Commit  string `json:"commit,omitempty"`
	SHA256  string `json:"sha256,omitempty"`
}

// nodeStatus values emitted on infoNode.Status and in plain-text `info`.
const (
	nodeStatusOnline   = "online"
	nodeStatusSleeping = "sleeping"
	nodeStatusOffline  = "offline"
)

// infoNode is one reachable node: its name, status ("online", "sleeping", or
// "offline"), note, and last-known host key always; its platform while it is
// online. Status is "sleeping" when the node is offline and backed by a
// configured exec upstream so dialing it wakes it on demand.
// HostKey is omitted when the node has never reported one.
type infoNode struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Platform   string `json:"platform,omitempty"`
	Note       string `json:"note"`
	Restricted bool   `json:"restricted,omitempty"`
	HostKey    string `json:"host_key,omitempty"`
	// NAT is the node's NAT classification (internal/x/stun taxonomy), so a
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
	// Client is the online node's running client build. Omitted for offline
	// nodes and online legacy nodes that reported no build.
	Client *infoClient `json:"client,omitempty"`
	// Since is when the node's current lease began, i.e. its uptime anchor.
	// Omitted when the node reported none (an old node or offline), so a
	// legacy node's info line is unchanged.
	Since *time.Time `json:"since,omitempty"`
	// ExpiresAt is the UTC timestamp when a time-bounded node (such as an
	// external OIDC CI node) automatically expires. Omitted for persistent nodes.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// Presence is the online node's topic-keyed sealed presence map, trimmed
	// to the caller's single key entry per topic. Omitted when the node is
	// offline, has no presence topics, or has no entry for this caller.
	Presence map[string]*proto.PresenceBlob `json:"presence,omitempty"`
}

// onlinePresence batch-reads the topic-keyed sealed presence blobs for online nodes once.
func (s *Server) onlinePresence(online []mesh.NodeInfo) map[string]map[string]*proto.PresenceBlob {
	if s.Mesh == nil || len(online) == 0 {
		return nil
	}
	keys := make([]string, len(online))
	for i, n := range online {
		keys[i] = n.Key
	}
	return s.Mesh.Presence(keys)
}

// offlineNotes batch-reads cached last-known descriptions for nodes that are
// currently offline or sleeping.
func (s *Server) offlineNotes(nodes []store.Node, on map[string]mesh.NodeInfo) map[string]string {
	if s.Mesh == nil {
		return nil
	}
	var keys []string
	for _, m := range nodes {
		if _, ok := on[m.Key]; !ok {
			keys = append(keys, m.Key)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	return s.Mesh.LastNotes(keys)
}

// nodeWakeable reports whether m is backed by a configured exec upstream that
// can wake it on demand.
func (s *Server) nodeWakeable(m store.Node) bool {
	upstream, _ := m.UpstreamTarget()
	return upstream != "" && s.execUpstreams[upstream].hasCap(ExecCapTouch)
}

// marshalInfoJSON builds and marshals one infoOutput JSON line.
func (s *Server) marshalInfoJSON(room store.Room, me store.LookupResult, online []mesh.NodeInfo) ([]byte, error) {
	on := make(map[string]mesh.NodeInfo, len(online))
	for _, n := range online {
		on[n.Key] = n
	}
	nodes := infoNodes(room, me)
	return marshalInfoJSONWithState(room, me, online, s.onlinePresence(online), s.offlineNotes(nodes, on), s.nodeWakeable)
}

// trimPresenceForCaller returns a topic map containing copies of each blob
// trimmed to the caller's single key entry, or nil when empty.
func trimPresenceForCaller(byTopic map[string]*proto.PresenceBlob, fp string) map[string]*proto.PresenceBlob {
	if len(byTopic) == 0 || fp == "" {
		return nil
	}
	var out map[string]*proto.PresenceBlob
	for topic, b := range byTopic {
		if b == nil {
			continue
		}
		entry, ok := b.Keys[fp]
		if !ok {
			continue
		}
		if out == nil {
			out = make(map[string]*proto.PresenceBlob, len(byTopic))
		}
		out[topic] = &proto.PresenceBlob{
			CT:   b.CT,
			Sig:  b.Sig,
			Keys: map[string]string{fp: entry},
		}
	}
	return out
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

func marshalInfoJSONWithState(room store.Room, me store.LookupResult, online []mesh.NodeInfo, presence map[string]map[string]*proto.PresenceBlob, lastNotes map[string]string, wakeable func(store.Node) bool) ([]byte, error) {
	on := map[string]mesh.NodeInfo{}
	for _, n := range online {
		on[n.Key] = n
	}
	callerFP := me.Fingerprint()
	nodes := infoNodes(room, me)
	out := infoOutput{Room: room.ID, Self: me.Name(), Nodes: make([]infoNode, 0, len(nodes))}
	if me.IsDevice() {
		devs := make([]infoDevice, 0, len(room.Devices))
		for _, d := range room.Devices {
			devs = append(devs, infoDevice{
				Name:        d.Name,
				Fingerprint: d.Fingerprint(),
				Self:        d.Name == me.Name(),
				Added:       d.Added,
			})
		}
		out.Devices = &devs
	}
	for _, m := range nodes {
		var expiresAt *time.Time
		if m.ExpiresAt != nil {
			t := m.ExpiresAt.UTC()
			expiresAt = &t
		}
		n := infoNode{
			Name:       m.Name,
			Status:     nodeStatusOffline,
			Restricted: m.Restricted,
			HostKey:    m.HostKey,
			ExpiresAt:  expiresAt,
		}
		if node, ok := on[m.Key]; ok {
			n.Status = nodeStatusOnline
			n.Platform = node.Platform
			n.Note = proto.NormalizeNote(node.Note)
			if node.HostKey != "" {
				n.HostKey = node.HostKey
			}
			n.NAT = node.NAT
			n.Relay = node.Serves(proto.StreamRelay)
			n.Shell = node.Shell
			n.Region = node.Region
			n.Client = buildInfoClient(node)
			if !node.Since.IsZero() {
				since := node.Since
				n.Since = &since
			}
			if p := trimPresenceForCaller(presence[m.Key], callerFP); len(p) > 0 {
				n.Presence = p
			}
		} else {
			n.Note = proto.NormalizeNote(lastNotes[m.Key])
			if wakeable != nil && wakeable(m) {
				n.Status = nodeStatusSleeping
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
	nodes := infoNodes(room, me)
	s.writeInfoWithNotes(w, room, me, online, s.offlineNotes(nodes, on))
}

func (s *Server) writeInfoWithNotes(w io.Writer, room store.Room, me store.LookupResult, online []mesh.NodeInfo, lastNotes map[string]string) {
	on := map[string]mesh.NodeInfo{}
	for _, n := range online {
		on[n.Key] = n
	}
	jump := s.Public.Jump()
	nodes := infoNodes(room, me)
	onCount := 0
	for _, m := range nodes {
		if _, ok := on[m.Key]; ok {
			onCount++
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
	nameW, statusW, netW := 0, 0, 0
	maxNote := 0
	type row struct {
		name, status, net, note, cmd string
	}
	rows := make([]row, 0, len(nodes))
	for _, m := range nodes {
		r := row{name: m.Name}
		if node, ok := on[m.Key]; ok {
			r.note = proto.NormalizeNote(node.Note)
			r.status = orDash(node.Platform)
			r.net = netLabel(node)
			r.cmd = mesh.JumpCmd(m.Name)
		} else {
			r.note = proto.NormalizeNote(lastNotes[m.Key])
			if s.nodeWakeable(m) {
				r.status = nodeStatusSleeping
				r.cmd = mesh.JumpCmd(m.Name)
			} else {
				r.status = nodeStatusOffline
			}
		}
		rows = append(rows, r)
		nameW = max(nameW, utf8.RuneCountInString(r.name))
		statusW = max(statusW, utf8.RuneCountInString(r.status))
		netW = max(netW, utf8.RuneCountInString(r.net))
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

// buildInfoClient builds the JSON client summary for an online node, returning
// nil when the node reported no build information so the field is omitted.
func buildInfoClient(n mesh.NodeInfo) *infoClient {
	if n.Client == nil || (n.Client.Version == "" && n.Client.Commit == "" && n.Client.SHA256 == "") {
		return nil
	}
	return &infoClient{
		Version: n.Client.Version,
		Commit:  n.Client.Commit,
		SHA256:  n.Client.SHA256,
	}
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
