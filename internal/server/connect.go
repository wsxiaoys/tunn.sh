package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"charm.land/ssh"

	"tunn.sh/internal/naming"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/store"
)

// connectOpts are the flags of `ssh tunn.sh connect …`.
type connectOpts struct {
	foreground bool
	shell      string
	code       string // invite code; server-only, never forwarded to the node
	ticket     string // stateless enrollment ticket; server-only, never forwarded to the node
	name       string // node name; server-only, never forwarded to the node
	ps1        bool   // emit a Windows PowerShell bootstrapper instead of POSIX sh
	system     bool   // forward --system to tunn.exe connect
	session    bool   // forward --session to tunn.exe connect
}

// parseConnectArgs parses `connect …` from the raw SSH exec string. ssh
// joins the caller's argv with spaces, so `connect --shell 'herdr --session
// default'` arrives as `connect --shell herdr --session default`: --shell
// therefore takes every word up to the next connect flag, as the raw text
// the caller typed (so `$VAR` and quotes keep their meaning on the node). A
// single word is unquoted, so a remotely quoted `"'a b'"` also works.
func parseConnectArgs(raw string) (connectOpts, error) {
	var o connectOpts
	words, err := splitWordSpans(raw)
	if err != nil {
		return o, err
	}
	if len(words) == 0 || words[0].s != "connect" {
		return o, errors.New("bad command")
	}
	isFlag := func(w string) bool {
		switch w {
		case "--foreground", "-foreground", "--shell", "-shell", "--code", "-code", "--ticket", "-ticket", "--name", "-name", "--ps1", "-ps1", "--system", "-system", "--session", "-session":
			return true
		}
		return strings.HasPrefix(w, "--shell=") || strings.HasPrefix(w, "-shell=") ||
			strings.HasPrefix(w, "--code=") || strings.HasPrefix(w, "-code=") ||
			strings.HasPrefix(w, "--ticket=") || strings.HasPrefix(w, "-ticket=") ||
			strings.HasPrefix(w, "--name=") || strings.HasPrefix(w, "-name=")
	}
	// isShellBoundary reports whether words[j] starts a new connect flag rather
	// than belonging to `--shell`'s command string. `--session` is also a flag
	// of muxers like `herdr --session default`, so treat `--session <value>`
	// (followed by a non-flag word) as part of `--shell` rather than splitting.
	isShellBoundary := func(j int) bool {
		w := words[j].s
		if !isFlag(w) {
			return false
		}
		if (w == "--session" || w == "-session") && j+1 < len(words) && !isFlag(words[j+1].s) {
			return false
		}
		return true
	}
	for i := 1; i < len(words); i++ {
		w := words[i].s
		switch {
		case w == "--foreground" || w == "-foreground":
			o.foreground = true
		case w == "--ps1" || w == "-ps1":
			o.ps1 = true
		case w == "--system" || w == "-system":
			o.system = true
		case w == "--session" || w == "-session":
			o.session = true
		case strings.HasPrefix(w, "--shell=") || strings.HasPrefix(w, "-shell="):
			_, o.shell, _ = strings.Cut(w, "=")
		case w == "--shell" || w == "-shell":
			j := i + 1
			for j < len(words) && !isShellBoundary(j) {
				j++
			}
			switch n := j - (i + 1); {
			case n == 0:
				return o, errors.New("--shell needs a command")
			case n == 1:
				o.shell = words[i+1].s
			default:
				o.shell = raw[words[i+1].start:words[j-1].end]
			}
			i = j - 1
		case strings.HasPrefix(w, "--code=") || strings.HasPrefix(w, "-code="):
			_, o.code, _ = strings.Cut(w, "=")
		case w == "--code" || w == "-code":
			if i+1 >= len(words) {
				return o, errors.New("--code needs an invite code")
			}
			o.code = words[i+1].s
			i++
		case strings.HasPrefix(w, "--ticket=") || strings.HasPrefix(w, "-ticket="):
			_, o.ticket, _ = strings.Cut(w, "=")
			if strings.TrimSpace(o.ticket) == "" {
				return o, errors.New("--ticket needs an enrollment ticket")
			}
		case w == "--ticket" || w == "-ticket":
			if i+1 >= len(words) {
				return o, errors.New("--ticket needs an enrollment ticket")
			}
			o.ticket = words[i+1].s
			i++
		case strings.HasPrefix(w, "--name=") || strings.HasPrefix(w, "-name="):
			_, rawName, _ := strings.Cut(w, "=")
			rawName = strings.TrimSpace(rawName)
			if rawName == "" {
				return o, errors.New("--name needs a name")
			}
			if !naming.ValidName(rawName) {
				return o, fmt.Errorf("--name %q: %s", rawName, store.ErrBadName)
			}
			o.name = rawName
		case w == "--name" || w == "-name":
			if i+1 >= len(words) {
				return o, errors.New("--name needs a name")
			}
			rawName := strings.TrimSpace(words[i+1].s)
			if rawName == "" || strings.HasPrefix(rawName, "-") {
				return o, errors.New("--name needs a name")
			}
			if !naming.ValidName(rawName) {
				return o, fmt.Errorf("--name %q: %s", rawName, store.ErrBadName)
			}
			o.name = rawName
			i++
		default:
			return o, fmt.Errorf("unknown connect flag %s", w)
		}
	}
	o.shell = strings.TrimSpace(o.shell)
	// --shell takes every word up to the next connect flag, so a value that
	// still looks like one means the command was left out (the deleted
	// foreground flag is no longer a boundary, so `--shell <it>` lands here).
	if strings.HasPrefix(o.shell, "-") {
		return o, errors.New("--shell needs a command")
	}
	if strings.ContainsAny(o.shell, "\x00\n\r") {
		return o, errors.New("--shell must be a single line")
	}
	o.code = pair.NormalizeCode(o.code)
	o.ticket = strings.TrimSpace(o.ticket)
	if o.code != "" && o.ticket != "" {
		return o, errors.New("--code and --ticket cannot be used together")
	}
	if o.system && o.session {
		return o, errors.New("--system and --session cannot be used together")
	}
	return o, nil
}

func wantsPS1(raw string) bool {
	for _, f := range strings.Fields(raw) {
		if f == "--ps1" || f == "-ps1" {
			return true
		}
	}
	return false
}

func connectErrorLine(msg string, ps1 bool, code int) string {
	if ps1 {
		return fmt.Sprintf("[Console]::Error.WriteLine(%s); exit %d\n", psq(msg), code)
	}
	return fmt.Sprintf("echo %s >&2; exit %d\n", shq(msg), code)
}

func connectScript(pub Public, clients *clientSet, dlBaseURL string, opts connectOpts) string {
	if opts.ps1 {
		return bootstrapScriptPS1(pub, clients, dlBaseURL, opts)
	}
	return bootstrapScript(pub, clients, dlBaseURL, opts)
}

func connectDeniedScript(pub Public, key string, ps1 bool) string {
	if ps1 {
		return deniedScriptPS1(pub, key)
	}
	return deniedScript(pub, key)
}

func connectInviteErrorScript(pub Public, reason string, ps1 bool) string {
	if ps1 {
		return inviteErrorScriptPS1(pub, reason)
	}
	return inviteErrorScript(pub, reason)
}

func connectAlreadyNodeScript(pub Public, roomID, nodeName string, ps1 bool) string {
	if ps1 {
		return alreadyNodeScriptPS1(pub, roomID, nodeName)
	}
	return alreadyNodeScript(pub, roomID, nodeName)
}

func (s *Server) cmdConnect(sess ssh.Session, res store.LookupResult, ok bool) int {
	opts, err := parseConnectArgs(sess.RawCommand())
	if err != nil {
		fmt.Fprint(sess, connectErrorLine("tunn.sh: "+err.Error(), wantsPS1(sess.RawCommand()), 2))
		return 2
	}
	key := sessionKey(sess)
	hasJoin := opts.code != "" || opts.ticket != ""
	switch {
	case ok && res.IsNode() && !hasJoin:
		// Already a node: rename if --name requests a different name, then
		// print the bootstrapper.
		if opts.name != "" && opts.name != res.Node.Name {
			if _, err := s.Mesh.UpdateNode(res.Room.ID, res.Node.Name, opts.name); err != nil {
				fmt.Fprint(sess, connectErrorLine("tunn.sh: "+err.Error(), opts.ps1, 1))
				return 1
			}
		}
		fmt.Fprint(sess, connectScript(s.Public, s.clients, s.DownloadBaseURL, opts))
		return 0
	case ok && res.IsNode() && hasJoin:
		// Already a node in a room: refuse --code/--ticket without consuming it.
		fmt.Fprint(sess, connectAlreadyNodeScript(s.Public, res.Room.ID, res.Node.Name, opts.ps1))
		return 0
	case ok && res.IsDevice() && res.Device.Kind == store.KindSSH && !hasJoin:
		// An ssh device is the room owner's key: it already manages the room
		// and reaches every node, so it may enroll as a node without an
		// invite. Only an unknown key needs a code. (A paired app never
		// reaches here: refusedApp refuses `connect` at the door.)
		_, enrollErr := s.Mesh.EnrollNode(res.Room.ID, key, store.EnrollNodeOptions{Name: opts.name})
		if enrollErr != nil {
			fmt.Fprint(sess, connectErrorLine("tunn.sh: "+enrollErr.Error(), opts.ps1, 1))
			return 1
		}
		fmt.Fprint(sess, connectScript(s.Public, s.clients, s.DownloadBaseURL, opts))
		return 0
	case opts.code != "":
		// A code may be redeemed by an unknown key, or by a key already in
		// the room as a device (this grants it node access too). Enroll
		// decides.
		return s.cmdInvite(sess, key, opts)
	case opts.ticket != "":
		return s.cmdTicket(sess, key, opts)
	}
	// An unknown key without a code: the plain denial. (A paired app is
	// refused earlier by refusedApp, and an ssh device without a code is
	// enrolled above.)
	fmt.Fprint(sess, connectDeniedScript(s.Public, key, opts.ps1))
	return 0
}

// cmdTicket verifies a stateless enrollment ticket and atomically enrolls key
// into the ticket's room as a restricted node (enforcing Room.Rev when
// ExpectedRev > 0).
//
// Like cmdInvite, alreadyNodeScript, and deniedScript, error paths print a
// shell script ending in `exit 1` on stdout and return SSH exit code 0 so the
// `ssh tunn.sh connect --ticket ... | sh` bootstrap pipeline executes the
// script and surfaces the human-readable error on stderr with shell exit 1.
func (s *Server) cmdTicket(sess ssh.Session, key string, opts connectOpts) int {
	if s.ticketLimiter != nil {
		if allowed, scope := s.ticketLimiter.allow(sess.RemoteAddr()); !allowed {
			s.metrics.IncPairAttempt("rate_limited_" + scope)
			slog.Warn("ticket enrollment rate limited", "scope", scope, "ip", clientIP(sess.RemoteAddr()), "fp", fingerprint(sess.PublicKey()))
			fmt.Fprint(sess, connectInviteErrorScript(s.Public, "too many ticket attempts; please try again later", opts.ps1))
			return 0
		}
	}
	claims, err := s.verifyTicket(opts.ticket, time.Now())
	if err != nil {
		s.metrics.IncPairAttempt(ticketErrorResult(err))
		fmt.Fprint(sess, connectInviteErrorScript(s.Public, ticketReason(err, ""), opts.ps1))
		return 0
	}
	upstream := ""
	if claims.Upstream != "" {
		if _, configured := s.execUpstreams[claims.Upstream]; configured {
			upstream = claims.Upstream
		}
	}
	nd, err := s.Mesh.EnrollNode(claims.RoomID, key, store.EnrollNodeOptions{
		ExpectedRev:   claims.ExpectedRev,
		Name:          opts.name,
		Restricted:    true,
		Upstream:      upstream,
		SuffixOnClash: true,
	})
	if err != nil {
		s.metrics.IncPairAttempt(ticketErrorResult(err))
		roomID := s.inviteRoomID(err, key)
		fmt.Fprint(sess, connectInviteErrorScript(s.Public, ticketReason(err, roomID), opts.ps1))
		return 0
	}
	s.metrics.IncPairAttempt("ok")
	script := connectScript(s.Public, s.clients, s.DownloadBaseURL, opts)
	if nd.Name != "" {
		if after, ok := strings.CutPrefix(script, "#!/bin/sh\n"); ok {
			script = "#!/bin/sh\n# node name: " + nd.Name + "\n" + after
		} else {
			script = "# node name: " + nd.Name + "\n" + script
		}
	}
	fmt.Fprint(sess, script)
	return 0
}

func ticketErrorResult(err error) string {
	switch {
	case errors.Is(err, errTicketExpired):
		return "expired"
	case errors.Is(err, errTicketInvalid):
		return "invalid"
	case errors.Is(err, store.ErrRevMismatch):
		return "rev_mismatch"
	case errors.Is(err, store.ErrNoRoom):
		return "no_room"
	case errors.Is(err, store.ErrKeyTaken):
		return "key_taken"
	case errors.Is(err, store.ErrNameTaken):
		return "name_taken"
	case errors.Is(err, store.ErrUnavailable):
		return "unavailable"
	default:
		return "error"
	}
}

func ticketReason(err error, roomID string) string {
	switch {
	case errors.Is(err, errTicketExpired):
		return "this ticket has expired"
	case errors.Is(err, errTicketInvalid):
		return "this ticket is invalid"
	case errors.Is(err, store.ErrRevMismatch):
		return "this ticket has already been used or expired"
	case errors.Is(err, store.ErrNoRoom):
		return "this ticket's room no longer exists"
	case errors.Is(err, store.ErrKeyTaken):
		if roomID != "" {
			return "this machine's key already belongs to room " + roomID + "; close that room in its TUI (x) to release the key"
		}
		return "this machine's key already belongs to another room"
	case errors.Is(err, store.ErrNameTaken):
		return "that node name is already used in this room"
	case errors.Is(err, store.ErrUnavailable):
		return store.ErrUnavailable.Error()
	}
	return err.Error()
}

// cmdInvite waits for the TUI to approve an invite code, then prints the
// bootstrapper. The approving dialog enrolls the key (Mesh.Enroll), exactly
// as the pairing dialog adds a device; here we only confirm it happened. The
// wait is tied to the SSH session, so hanging up cancels the join.
func (s *Server) cmdInvite(sess ssh.Session, key string, opts connectOpts) int {
	claim := pair.Claim{Kind: pair.KindNode, Key: key, Label: opts.name, Fingerprint: fingerprint(sess.PublicKey())}
	_, _, err := s.Pair.Claim(sess.Context(), opts.code, claim, nil)
	if err == nil {
		if res, ok, lerr := s.Mesh.Store.Lookup(key); lerr != nil {
			err = store.ErrUnavailable
		} else if !ok || !res.IsNode() {
			err = errors.New("the invite did not authorize this key as a node")
		}
	}
	if err != nil {
		s.metrics.IncPairAttempt(inviteErrorResult(err))
		roomID := s.inviteRoomID(err, key)
		fmt.Fprint(sess, connectInviteErrorScript(s.Public, inviteReason(err, roomID), opts.ps1))
		return 0
	}
	s.metrics.IncPairAttempt("ok")
	fmt.Fprint(sess, connectScript(s.Public, s.clients, s.DownloadBaseURL, opts))
	return 0
}

func inviteErrorResult(err error) string {
	switch {
	case errors.Is(err, pair.ErrInvalid):
		return "invalid"
	case errors.Is(err, pair.ErrDenied):
		return "denied"
	case errors.Is(err, pair.ErrCanceled), errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, store.ErrKeyTaken):
		return "key_taken"
	case errors.Is(err, store.ErrNameTaken):
		return "name_taken"
	case errors.Is(err, store.ErrUnavailable):
		return "unavailable"
	default:
		return "error"
	}
}

// inviteRoomID returns the room the key already belongs to, for the
// taken-key invite error, or "" when it is unknown. Only meaningful when
// the claim failed with store.ErrKeyTaken.
func (s *Server) inviteRoomID(err error, key string) string {
	if !errors.Is(err, store.ErrKeyTaken) {
		return ""
	}
	res, ok, lerr := s.Mesh.Store.Lookup(key)
	if lerr != nil || !ok {
		return ""
	}
	return res.Room.ID
}

// inviteReason turns a claim error into the line an invite-error script
// prints.
func inviteReason(err error, roomID string) string {
	switch {
	case errors.Is(err, pair.ErrInvalid):
		return "this invite code is invalid, expired or already used"
	case errors.Is(err, pair.ErrDenied):
		return "the invite was denied"
	case errors.Is(err, pair.ErrCanceled):
		return "the invite dialog was closed"
	case errors.Is(err, store.ErrKeyTaken):
		if roomID != "" {
			return "this machine's key already belongs to room " + roomID + "; close that room in its TUI (x) to release the key"
		}
		return "this machine's key already belongs to another room"
	case errors.Is(err, store.ErrNameTaken):
		return "that node name is already used in this room"
	case errors.Is(err, context.Canceled):
		return "the connection ended before the invite was decided"
	}
	return err.Error()
}

func (s *Server) cmdDownload(sess ssh.Session, args []string) int {
	_, ok, err := s.Mesh.Store.Lookup(sessionKey(sess))
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrUnavailable)
		return 1
	}
	return s.cmdDownloadWithLookup(sess, args, ok)
}

func (s *Server) cmdDownloadWithLookup(sess ssh.Session, args []string, ok bool) int {
	if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: permission denied")
		return 1
	}
	if len(args) != 1 {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: usage: download <os>/<arch>")
		return 2
	}
	c, ok := s.clients.get(args[0])
	if !ok {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: no tunn client for %s (available: %s)\n", args[0], s.clients.list())
		return 1
	}
	if s.DownloadBaseURL != "" {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: binary downloads are served over HTTPS at %s/%s; re-run the installer to upgrade\n", s.DownloadBaseURL, c.filename)
		return 1
	}
	if c.path == "" {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: no tunn client for %s on this server\n", args[0])
		return 1
	}
	f, err := os.Open(c.path)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: no tunn client for %s on this server\n", args[0])
		return 1
	}
	defer f.Close()
	if _, err := io.Copy(sess, f); err != nil {
		return 1
	}
	return 0
}
