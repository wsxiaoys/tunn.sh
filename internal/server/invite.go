package server

import (
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"charm.land/ssh"

	"tunn.sh/internal/naming"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/store"
)

func (s *Server) cmdInviteMgmt(sess ssh.Session, args []string, res store.LookupResult, ok bool) int {
	if len(args) == 0 {
		s.writeInviteHelp(sess)
		return 0
	}
	switch args[0] {
	case "help", "-h", "--help":
		s.writeInviteHelp(sess)
		return 0
	case "create":
		return s.cmdInviteCreate(sess, res, ok)
	case "status":
		return s.cmdInviteStatus(sess, res, ok)
	case "approve":
		return s.cmdInviteApprove(sess, res, ok)
	case "deny":
		return s.cmdInviteDeny(sess, res, ok)
	case "cancel":
		return s.cmdInviteCancel(sess, res, ok)
	default:
		fmt.Fprintf(sess.Stderr(), "tunn.sh: unknown invite subcommand %q\n\n", args[0])
		s.writeInviteHelp(sess.Stderr())
		return 2
	}
}

func (s *Server) cmdInviteCreate(sess ssh.Session, res store.LookupResult, ok bool) int {
	opts, err := parseMgmtArgs(sess.RawCommand(), 2, mgmtSpec{
		flags: map[string]mgmtFlagKind{
			"--kind": flagString,
			"--json": flagBool,
		},
	})
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n\n", err)
		s.writeInviteCreateHelp(sess.Stderr())
		return 2
	}
	if opts.help {
		s.writeInviteCreateHelp(sess)
		return 0
	}
	var kind pair.Kind
	switch opts.str("--kind") {
	case string(pair.KindNode):
		kind = pair.KindNode
	case string(pair.KindDevice):
		kind = pair.KindDevice
	default:
		fmt.Fprintln(sess.Stderr(), "tunn.sh: --kind must be node or device")
		fmt.Fprintln(sess.Stderr())
		s.writeInviteCreateHelp(sess.Stderr())
		return 2
	}
	if !s.authorizeRoomAdmin(sess, res, ok, "manage invites") {
		return 1
	}
	if s.Pair == nil {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: invites are disabled on this server")
		return 1
	}

	l := s.Pair.Create(res.Room.ID, kind)
	out := struct {
		Secret    string    `json:"secret"`
		Kind      pair.Kind `json:"kind"`
		Code      string    `json:"code,omitempty"`
		Link      string    `json:"link,omitempty"`
		Command   string    `json:"command,omitempty"`
		ExpiresAt time.Time `json:"expires_at"`
	}{
		Secret:    l.Secret,
		Kind:      l.Kind,
		ExpiresAt: l.Expires.UTC(),
	}
	if kind == pair.KindNode {
		out.Code = pair.GroupCode(l.Secret)
		out.Command = s.Public.SSH() + " connect --code " + out.Code + " | sh"
	} else {
		out.Link = s.PairLink(l.Secret)
	}

	if opts.flag("--json") {
		return writeJSON(sess, out)
	}
	if kind == pair.KindNode {
		fmt.Fprintf(sess, "code: %s\ncommand: %s\n", out.Code, out.Command)
	} else {
		fmt.Fprintf(sess, "link: %s\nsecret: %s\n", out.Link, out.Secret)
	}
	return 0
}

func (s *Server) cmdInviteStatus(sess ssh.Session, res store.LookupResult, ok bool) int {
	opts, err := parseMgmtArgs(sess.RawCommand(), 2, mgmtSpec{
		minPos:  1,
		maxPos:  1,
		posName: "invite secret",
		flags: map[string]mgmtFlagKind{
			"--json": flagBool,
		},
	})
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n\n", err)
		s.writeInviteStatusHelp(sess.Stderr())
		return 2
	}
	if opts.help {
		s.writeInviteStatusHelp(sess)
		return 0
	}
	if !s.authorizeRoomAdmin(sess, res, ok, "manage invites") {
		return 1
	}
	if s.Pair == nil {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: invites are disabled on this server")
		return 1
	}

	l, err := s.Pair.Get(res.Room.ID, opts.arg(0))
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	state, claim, hasClaim, name := l.State()

	type claimJSON struct {
		Fingerprint string `json:"fingerprint"`
		Label       string `json:"label"`
	}
	out := struct {
		Secret    string     `json:"secret"`
		Kind      pair.Kind  `json:"kind"`
		State     string     `json:"state"`
		ExpiresAt time.Time  `json:"expires_at"`
		Claim     *claimJSON `json:"claim,omitempty"`
		Name      string     `json:"name,omitempty"`
	}{
		Secret:    l.Secret,
		Kind:      l.Kind,
		State:     state,
		ExpiresAt: l.Expires.UTC(),
	}
	if state == pair.StatePending && hasClaim {
		out.Claim = &claimJSON{
			Fingerprint: claim.Fingerprint,
			Label:       claim.Label,
		}
	}
	if state == pair.StateApproved {
		out.Name = name
	}

	if opts.flag("--json") {
		return writeJSON(sess, out)
	}
	switch state {
	case pair.StatePending:
		fmt.Fprintf(sess, "pending (%s %s)\n", claim.Label, claim.Fingerprint)
	case pair.StateApproved:
		fmt.Fprintf(sess, "approved (%s)\n", name)
	default:
		fmt.Fprintln(sess, state)
	}
	return 0
}

func (s *Server) cmdInviteApprove(sess ssh.Session, res store.LookupResult, ok bool) int {
	opts, err := parseMgmtArgs(sess.RawCommand(), 2, mgmtSpec{
		minPos:  1,
		maxPos:  1,
		posName: "invite secret",
		flags: map[string]mgmtFlagKind{
			"--name":       flagString,
			"--restricted": flagBool,
			"--json":       flagBool,
		},
	})
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n\n", err)
		s.writeInviteApproveHelp(sess.Stderr())
		return 2
	}
	if opts.help {
		s.writeInviteApproveHelp(sess)
		return 0
	}
	if !s.authorizeRoomAdmin(sess, res, ok, "manage invites") {
		return 1
	}
	if s.Pair == nil {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: invites are disabled on this server")
		return 1
	}

	l, err := s.Pair.Get(res.Room.ID, opts.arg(0))
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	if l.Kind == pair.KindDevice && opts.has("--restricted") {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: --restricted is only valid for node invites")
		fmt.Fprintln(sess.Stderr())
		s.writeInviteApproveHelp(sess.Stderr())
		return 2
	}

	wantName := opts.str("--name")
	if wantName != "" && !naming.ValidName(wantName) {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrBadName)
		return 1
	}

	var enrolledName, fp string
	err = l.Approve(func(c pair.Claim) (string, error) {
		fp = c.Fingerprint
		if l.Kind == pair.KindNode {
			name := wantName
			if name == "" {
				name = c.Label
			}
			restricted := true
			if opts.has("--restricted") {
				restricted = opts.flag("--restricted")
			}
			nd, err := s.Mesh.EnrollNode(res.Room.ID, c.Key, store.EnrollNodeOptions{
				Name:       name,
				Restricted: restricted,
			})
			enrolledName = nd.Name
			return nd.Name, err
		}
		if wantName != "" {
			dev, err := s.Mesh.AddDevice(res.Room.ID, c.Key, wantName)
			enrolledName = dev.Name
			return dev.Name, err
		}
		dev, err := s.Mesh.EnrollDevice(res.Room.ID, c.Key, c.Label)
		enrolledName = dev.Name
		return dev.Name, err
	})
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}

	if opts.flag("--json") {
		return writeJSON(sess, struct {
			Kind        pair.Kind `json:"kind"`
			Name        string    `json:"name"`
			Fingerprint string    `json:"fingerprint"`
		}{
			Kind:        l.Kind,
			Name:        enrolledName,
			Fingerprint: fp,
		})
	}
	fmt.Fprintf(sess, "approved %s %s (%s)\n", l.Kind, enrolledName, fp)
	return 0
}

func (s *Server) cmdInviteDeny(sess ssh.Session, res store.LookupResult, ok bool) int {
	return s.cmdInviteDecide(sess, res, ok, "deny")
}

func (s *Server) cmdInviteCancel(sess ssh.Session, res store.LookupResult, ok bool) int {
	return s.cmdInviteDecide(sess, res, ok, "cancel")
}

func (s *Server) cmdInviteDecide(sess ssh.Session, res store.LookupResult, ok bool, action string) int {
	opts, err := parseMgmtArgs(sess.RawCommand(), 2, mgmtSpec{
		minPos:  1,
		maxPos:  1,
		posName: "invite secret",
		flags: map[string]mgmtFlagKind{
			"--json": flagBool,
		},
	})
	helpFn := s.writeInviteDenyHelp
	if action == "cancel" {
		helpFn = s.writeInviteCancelHelp
	}
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n\n", err)
		helpFn(sess.Stderr())
		return 2
	}
	if opts.help {
		helpFn(sess)
		return 0
	}
	if !s.authorizeRoomAdmin(sess, res, ok, "manage invites") {
		return 1
	}
	if s.Pair == nil {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: invites are disabled on this server")
		return 1
	}

	l, err := s.Pair.Get(res.Room.ID, opts.arg(0))
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}

	wantState := pair.StateDenied
	if action == "cancel" {
		l.Cancel()
		wantState = pair.StateCanceled
	} else {
		l.Deny()
	}

	actualState, _, _, _ := l.State()
	if actualState != wantState {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: invite %s is already %s\n", l.Secret, actualState)
		return 1
	}

	if opts.flag("--json") {
		return writeJSON(sess, struct {
			Secret string `json:"secret"`
			State  string `json:"state"`
		}{
			Secret: l.Secret,
			State:  actualState,
		})
	}
	fmt.Fprintf(sess, "%s invite %s\n", actualState, l.Secret)
	return 0
}

func (s *Server) writeInviteHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "usage: "+c+" invite <command> [args]")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{"create --kind <node|device> [--json]", "create a one-time node invite code or device pairing link"},
		{"status <secret> [--json]", "check an invite's state and any pending claim"},
		{"approve <secret> [--name <name>] [--restricted=<bool>] [--json]", "approve a pending claim"},
		{"deny <secret> [--json]", "deny a pending claim"},
		{"cancel <secret> [--json]", "cancel an invite"},
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
}

func (s *Server) writeInviteCreateHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "usage: "+c+" invite create --kind <node|device> [--json]")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{"--kind <node|device>", "type of invite to create (required)"},
		{"--json", "print result as JSON"},
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
}

func (s *Server) writeInviteStatusHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "usage: "+c+" invite status <secret> [--json]")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{"--json", "print result as JSON"},
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
}

func (s *Server) writeInviteApproveHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "usage: "+c+" invite approve <secret> [--name <name>] [--restricted=<bool>] [--json]")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{"--name <name>", "override the member name"},
		{"--restricted=<bool>", "restrict the enrolled node (node invites only, default true)"},
		{"--json", "print result as JSON"},
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
}

func (s *Server) writeInviteDenyHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "usage: "+c+" invite deny <secret> [--json]")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{"--json", "print result as JSON"},
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
}

func (s *Server) writeInviteCancelHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "usage: "+c+" invite cancel <secret> [--json]")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{"--json", "print result as JSON"},
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
}
