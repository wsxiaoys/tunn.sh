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
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/naming"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/store"
)

// connectOpts are the flags of `ssh tunn.sh connect …`.
type connectOpts struct {
	foreground bool
	shell      string
	code       string // invite code; forwarded to local `tunn connect --code` unless --enroll-only
	oidc       string // OIDC JWT enrollment token; forwarded to local `tunn connect --oidc` unless --enroll-only
	name       string // node name
	enrollOnly bool   // perform enrollment only and emit JSON status (no bootstrap script)
	ps1        bool   // emit a Windows PowerShell bootstrapper instead of POSIX sh
	system     bool   // forward --system to tunn.exe connect
	session    bool   // forward --session to tunn.exe connect
}

// enrollResult is the JSON object written to stdout by `connect --enroll-only`.
type enrollResult struct {
	Name       string     `json:"name"`
	Room       string     `json:"room"`
	Restricted bool       `json:"restricted"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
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
		case "--foreground", "-foreground", "--shell", "-shell", "--code", "-code", "--oidc", "-oidc", "--name", "-name", "--enroll-only", "-enroll-only", "--ps1", "-ps1", "--system", "-system", "--session", "-session":
			return true
		}
		return strings.HasPrefix(w, "--shell=") || strings.HasPrefix(w, "-shell=") ||
			strings.HasPrefix(w, "--code=") || strings.HasPrefix(w, "-code=") ||
			strings.HasPrefix(w, "--oidc=") || strings.HasPrefix(w, "-oidc=") ||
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
		case w == "--enroll-only" || w == "-enroll-only":
			o.enrollOnly = true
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
			if strings.TrimSpace(o.code) == "" {
				return o, errors.New("--code needs an invite code")
			}
		case w == "--code" || w == "-code":
			if i+1 >= len(words) {
				return o, errors.New("--code needs an invite code")
			}
			o.code = words[i+1].s
			if strings.TrimSpace(o.code) == "" {
				return o, errors.New("--code needs an invite code")
			}
			i++
		case strings.HasPrefix(w, "--oidc=") || strings.HasPrefix(w, "-oidc="):
			_, o.oidc, _ = strings.Cut(w, "=")
			if strings.TrimSpace(o.oidc) == "" {
				return o, errors.New("--oidc needs a JWT token")
			}
		case w == "--oidc" || w == "-oidc":
			if i+1 >= len(words) {
				return o, errors.New("--oidc needs a JWT token")
			}
			o.oidc = words[i+1].s
			if strings.TrimSpace(o.oidc) == "" {
				return o, errors.New("--oidc needs a JWT token")
			}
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
	o.oidc = strings.TrimSpace(o.oidc)
	if o.code != "" && o.oidc != "" {
		return o, errors.New("--code and --oidc cannot be used together")
	}
	if o.system && o.session {
		return o, errors.New("--system and --session cannot be used together")
	}
	if o.enrollOnly && o.code == "" && o.oidc == "" {
		return o, errors.New("--enroll-only requires --code or --oidc")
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

func wantsEnrollOnly(raw string) bool {
	for _, f := range strings.Fields(raw) {
		if f == "--enroll-only" || f == "-enroll-only" {
			return true
		}
	}
	return false
}

func isEd25519PublicKey(pk ssh.PublicKey) bool {
	return pk != nil && pk.Type() == gossh.KeyAlgoED25519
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
		if wantsEnrollOnly(sess.RawCommand()) {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
			return 2
		}
		fmt.Fprint(sess, connectErrorLine("tunn.sh: "+err.Error(), wantsPS1(sess.RawCommand()), 2))
		return 2
	}
	key := sessionKey(sess)
	hasJoin := opts.code != "" || opts.oidc != ""
	switch {
	case ok && res.IsNode() && !hasJoin:
		// Already a node: rename if --name requests a different name, then
		// print the bootstrapper. Clear opts.name so a node-only caller does
		// not pass --name into local `tunn connect` (which would try `node add`).
		if opts.name != "" && opts.name != res.Node.Name {
			if _, err := s.Mesh.UpdateNode(res.Room.ID, res.Node.Name, opts.name); err != nil {
				fmt.Fprint(sess, connectErrorLine("tunn.sh: "+err.Error(), opts.ps1, 1))
				return 1
			}
		}
		opts.name = ""
		fmt.Fprint(sess, connectScript(s.Public, s.clients, s.DownloadBaseURL, opts))
		return 0
	case ok && res.IsNode() && hasJoin && !(opts.enrollOnly && opts.oidc != ""):
		// Already a node in a room: refuse --code/--oidc without consuming it.
		// Same-room --enroll-only --oidc is allowed through so re-runs stay
		// idempotent (while cross-room tokens still fail with ErrKeyTaken).
		if opts.enrollOnly {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: this machine's SSH key is already enrolled as node %s in room %s\n", res.Node.Name, res.Room.ID)
			return 1
		}
		fmt.Fprint(sess, connectAlreadyNodeScript(s.Public, res.Room.ID, res.Node.Name, opts.ps1))
		return 0
	case ok && res.IsDevice() && !hasJoin:
		// Device key connecting this machine: emit the bootstrapper so local
		// `tunn connect` probes host_ed25519 via `info --json` and self-enrolls
		// it via `node add --restricted=false` when needed, instead of enrolling
		// the interactive Device key as a Node.
		fmt.Fprint(sess, connectScript(s.Public, s.clients, s.DownloadBaseURL, opts))
		return 0
	case opts.code != "":
		if opts.enrollOnly {
			return s.cmdInvite(sess, key, opts)
		}
		// Validate invite code format before emitting the bootstrap script that
		// forwards --code (and --name) to local `tunn connect --code`.
		if !pair.IsNormalizedCode(opts.code) {
			s.metrics.IncPairAttempt("invalid")
			fmt.Fprint(sess, connectInviteErrorScript(s.Public, inviteReason(pair.ErrInvalid, ""), opts.ps1))
			return 0
		}
		fmt.Fprint(sess, connectScript(s.Public, s.clients, s.DownloadBaseURL, opts))
		return 0
	case opts.oidc != "":
		return s.cmdOIDC(sess, key, opts, res, ok)
	}
	// An unknown key without a code or OIDC token: the plain denial.
	fmt.Fprint(sess, connectDeniedScript(s.Public, key, opts.ps1))
	return 0
}

// cmdOIDC implements the two-door OIDC enrollment flow:
//   - Door 1 (`connect --oidc <jwt>` without `--enroll-only`): verifies the JWT
//     and Room.OIDC rule WITHOUT claiming jti, then emits the bootstrap script
//     forwarding `--oidc <jwt>` (and `--name` if set) to local `tunn connect`.
//   - Door 2 (`connect --enroll-only --oidc <jwt>`): verifies the JWT and
//     Room.OIDC rule, atomically claims jti across edges, enrolls key as a
//     restricted node (always Restricted: true) with Upstream set to the
//     issuer's upstream name, releases jti on transient storage failures, and
//     emits JSON enrollResult.
func (s *Server) cmdOIDC(sess ssh.Session, key string, opts connectOpts, existing store.LookupResult, hasExisting bool) int {
	fail := func(reason string) int {
		if opts.enrollOnly {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: %s\n", reason)
			return 1
		}
		fmt.Fprint(sess, connectInviteErrorScript(s.Public, reason, opts.ps1))
		return 0
	}
	if s.oidcLimiter != nil {
		if allowed, scope := s.oidcLimiter.allow(sess.RemoteAddr()); !allowed {
			s.metrics.IncPairAttempt("rate_limited_" + scope)
			slog.Warn("oidc enrollment rate limited", "scope", scope, "ip", clientIP(sess.RemoteAddr()), "fp", fingerprint(sess.PublicKey()))
			return fail("too many OIDC enrollment attempts; please try again later")
		}
	}
	now := time.Now()
	verified, err := s.verifyOIDCToken(sess.Context(), opts.oidc, now)
	if err != nil {
		s.metrics.IncPairAttempt(oidcErrorResult(err))
		return fail(oidcReason(err, ""))
	}
	room, found, err := s.Mesh.Store.Room(verified.RoomID)
	if err != nil {
		s.metrics.IncPairAttempt(oidcErrorResult(err))
		return fail(oidcReason(err, ""))
	}
	if !found {
		s.metrics.IncPairAttempt(oidcErrorResult(store.ErrNoRoom))
		return fail(oidcReason(store.ErrNoRoom, ""))
	}
	if _, matched := matchOIDCRule(room.OIDC, verified.Issuer, verified.Claims); !matched {
		s.metrics.IncPairAttempt(oidcErrorResult(errOIDCRuleMismatch))
		return fail(oidcReason(errOIDCRuleMismatch, ""))
	}
	if !opts.enrollOnly {
		fmt.Fprint(sess, connectScript(s.Public, s.clients, s.DownloadBaseURL, opts))
		return 0
	}
	ttl := verified.Exp.Sub(now) + oidcClockSkew
	if ttl < oidcClockSkew {
		ttl = oidcClockSkew
	}
	claimed, err := s.Mesh.ClaimOIDCJTI(verified.JTI, ttl)
	if err != nil {
		s.metrics.IncPairAttempt(oidcErrorResult(err))
		return fail(oidcReason(err, ""))
	}
	if !claimed {
		s.metrics.IncPairAttempt(oidcErrorResult(errOIDCReplay))
		return fail(oidcReason(errOIDCReplay, ""))
	}
	hostKey := ""
	if isEd25519PublicKey(sess.PublicKey()) {
		hostKey = key
	}
	enrollOpts := store.EnrollNodeOptions{
		Name:                  opts.name,
		HostKey:               hostKey,
		Restricted:            true,
		Upstream:              verified.Issuer.upstream,
		SuffixOnClash:         true,
		RotateMatchingHostKey: hostKey != "",
	}
	if verified.Issuer.external {
		enrollOpts.Upstream = ""
		exp := now.Add(verified.Issuer.ttl).UTC()
		enrollOpts.ExpiresAt = &exp
	}
	nd, err := s.Mesh.EnrollNode(verified.RoomID, key, enrollOpts)
	if err != nil {
		if isTransientOIDCEnrollError(err) {
			if rerr := s.Mesh.ReleaseOIDCJTI(verified.JTI); rerr != nil {
				slog.Warn("oidc jti release failed after transient enroll error", "room", verified.RoomID, "err", rerr)
			}
		}
		s.metrics.IncPairAttempt(oidcErrorResult(err))
		roomID := s.inviteRoomID(err, key)
		return fail(oidcReason(err, roomID))
	}
	promoteSSHConn(sess.Context())
	if hasExisting && existing.IsNode() && existing.Room.ID == verified.RoomID && opts.name != "" && opts.name != nd.Name {
		updated, uerr := s.Mesh.UpdateNode(verified.RoomID, nd.Name, opts.name)
		if uerr != nil {
			s.metrics.IncPairAttempt(oidcErrorResult(uerr))
			return fail(oidcReason(uerr, ""))
		}
		nd = updated
	}
	s.metrics.IncPairAttempt("ok")
	return writeJSON(sess, enrollResult{
		Name:       nd.Name,
		Room:       verified.RoomID,
		Restricted: nd.Restricted,
		ExpiresAt:  nd.ExpiresAt,
	})
}

func isTransientOIDCEnrollError(err error) bool {
	if err == nil {
		return false
	}
	switch {
	case errors.Is(err, store.ErrNoRoom),
		errors.Is(err, store.ErrKeyTaken),
		errors.Is(err, store.ErrNameTaken),
		errors.Is(err, store.ErrBadName),
		errors.Is(err, store.ErrAmbiguousHostKey):
		return false
	default:
		return true
	}
}

func oidcErrorResult(err error) string {
	switch {
	case errors.Is(err, errOIDCExpired):
		return "expired"
	case errors.Is(err, errOIDCNotYetValid):
		return "not_yet_valid"
	case errors.Is(err, errOIDCUnknownIssuer):
		return "unknown_issuer"
	case errors.Is(err, errOIDCBadAudience):
		return "bad_audience"
	case errors.Is(err, errOIDCReplay):
		return "replay"
	case errors.Is(err, errOIDCRuleMismatch):
		return "rule_mismatch"
	case errors.Is(err, errOIDCJWKSUnavailable):
		return "jwks_unavailable"
	case errors.Is(err, errOIDCInvalid):
		return "invalid"
	case errors.Is(err, store.ErrNoRoom):
		return "no_room"
	case errors.Is(err, store.ErrKeyTaken):
		return "key_taken"
	case errors.Is(err, store.ErrNameTaken):
		return "name_taken"
	case errors.Is(err, store.ErrAmbiguousHostKey):
		return "ambiguous_host_key"
	case errors.Is(err, store.ErrUnavailable):
		return "unavailable"
	default:
		return "error"
	}
}

func oidcReason(err error, roomID string) string {
	switch {
	case errors.Is(err, errOIDCExpired):
		return "this OIDC token has expired"
	case errors.Is(err, errOIDCNotYetValid):
		return "this OIDC token is not yet valid"
	case errors.Is(err, errOIDCUnknownIssuer):
		return "this OIDC token issuer is not trusted"
	case errors.Is(err, errOIDCBadAudience):
		return "this OIDC token audience is invalid"
	case errors.Is(err, errOIDCReplay):
		return "this OIDC token has already been used"
	case errors.Is(err, errOIDCRuleMismatch):
		return "this OIDC token does not match any room trust rule"
	case errors.Is(err, errOIDCJWKSUnavailable):
		return "OIDC signing keys are temporarily unavailable; try again shortly"
	case errors.Is(err, errOIDCInvalid):
		return "this OIDC token is invalid"
	case errors.Is(err, store.ErrNoRoom):
		return "this OIDC token's room no longer exists"
	case errors.Is(err, store.ErrKeyTaken):
		if roomID != "" {
			return "this machine's key already belongs to room " + roomID + "; close that room in its TUI (x) to release the key"
		}
		return "this machine's key already belongs to another room"
	case errors.Is(err, store.ErrNameTaken):
		return "that node name is already used in this room"
	case errors.Is(err, store.ErrAmbiguousHostKey):
		return "multiple nodes in this room share this machine's host key; remove duplicate nodes before re-enrolling"
	case errors.Is(err, store.ErrUnavailable):
		return store.ErrUnavailable.Error()
	}
	return err.Error()
}

// cmdInvite waits for an invite code to be approved (via TUI or `invite approve`)
// during `connect --enroll-only --code`, then writes JSON enrollResult. The
// approver enrolls the key atomically (including HostKey for Ed25519 keys);
// here we confirm enrollment and keep a rolling-upgrade HostKey backfill for
// older edges. The wait is tied to the SSH session, so hanging up cancels it.
func (s *Server) cmdInvite(sess ssh.Session, key string, opts connectOpts) int {
	fp := fingerprint(sess.PublicKey())
	hostKey := ""
	if isEd25519PublicKey(sess.PublicKey()) {
		hostKey = key
	}
	claim := pair.Claim{Kind: pair.KindNode, Key: key, HostKey: hostKey, Label: opts.name, Fingerprint: fp}
	_, _, err := s.Pair.Claim(sess.Context(), opts.code, claim, func(room string) {
		connGuardFromContext(sess.Context()).extendMaxLifetime(pair.NodeTTL + 30*time.Second)
		fmt.Fprintf(sess.Stderr(), "tunn.sh: waiting for approval in room %s (key %s)...\n", room, fp)
	})
	var enrolled store.LookupResult
	if err == nil {
		res, ok, lerr := s.lookupMemberAndPromote(sess.Context(), key)
		if lerr != nil {
			err = store.ErrUnavailable
		} else if !ok || !res.IsNode() {
			err = errors.New("the invite did not authorize this key as a node")
		} else {
			enrolled = res
		}
	}
	if err != nil {
		s.metrics.IncPairAttempt(inviteErrorResult(err))
		roomID := s.inviteRoomID(err, key)
		reason := inviteReason(err, roomID)
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %s\n", reason)
		return 1
	}
	// Rolling-upgrade fallback: an older edge approving over Redis may not read
	// Claim.HostKey yet, so backfill it if the node was enrolled without one.
	if enrolled.Node.HostKey == "" && hostKey != "" {
		if updated, serr := s.Mesh.Store.SetNodeHostKey(enrolled.Room.ID, key, hostKey); serr == nil {
			*enrolled.Node = updated
		}
	}
	s.metrics.IncPairAttempt("ok")
	return writeJSON(sess, enrollResult{
		Name:       enrolled.Node.Name,
		Room:       enrolled.Room.ID,
		Restricted: enrolled.Node.Restricted,
	})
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

// cmdDownload streams the locally served client binary for <os>/<arch> over
// SSH when DownloadBaseURL is empty. It accepts any SSH-keyed caller without
// requiring prior room membership so `ssh <host> connect --code <code> | sh`
// can fetch `tunn` before local `tunn connect --code` enrolls host_ed25519
// (client binaries are already public over HTTP; keyless sessions are still
// refused in handleKeylessSession, and DownloadBaseURL != "" refuses SSH
// download unconditionally).
func (s *Server) cmdDownload(sess ssh.Session, args []string) int {
	if len(args) == 3 && args[0] == "ext" {
		return s.cmdDownloadExt(sess, args[1], args[2])
	}
	if len(args) != 1 {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: usage: download <os>/<arch> | download ext <name> <os>/<arch>")
		return 2
	}
	if s.clients == nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: no tunn client for %s on this server\n", args[0])
		return 1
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

func (s *Server) cmdDownloadExt(sess ssh.Session, extName, platform string) int {
	if !isValidExtName(extName) {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: invalid extension name %q\n", extName)
		return 2
	}
	if s.clients == nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: no tunn-%s extension for %s on this server\n", extName, platform)
		return 1
	}
	c, ok := s.clients.getExt(extName, platform)
	if !ok {
		if avail := s.clients.listExtPlatforms(extName); avail != "" {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: no tunn-%s extension for %s (available: %s)\n", extName, platform, avail)
		} else {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: no tunn-%s extension on this server\n", extName)
		}
		return 1
	}
	if s.DownloadBaseURL != "" {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: extension downloads are served over HTTPS at %s/%s\n", s.DownloadBaseURL, c.filename)
		return 1
	}
	if c.path == "" {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: no tunn-%s extension for %s on this server\n", extName, platform)
		return 1
	}
	f, err := os.Open(c.path)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: no tunn-%s extension for %s on this server\n", extName, platform)
		return 1
	}
	defer f.Close()
	if _, err := io.Copy(sess, f); err != nil {
		return 1
	}
	return 0
}
