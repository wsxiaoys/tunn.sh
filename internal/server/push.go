package server

import (
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"charm.land/ssh"

	"tunn.sh/internal/store"
)

const pushUsage = "tunn.sh: usage: push register --platform <ios|android> --env <prod|sandbox> --token <token> | push unregister"

var pushPlatforms = map[string]bool{
	"ios":     true,
	"android": true,
}

var pushEnvs = map[string]bool{
	"prod":    true,
	"sandbox": true,
}

// cmdPush handles `ssh tunn.sh push register ...` and `ssh tunn.sh push unregister`.
// Only paired app keys (KindApp) may manage their push endpoint record.
func (s *Server) cmdPush(sess ssh.Session, args []string) int {
	room, mem, ok, err := s.Mesh.Store.Lookup(sessionKey(sess))
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrUnavailable)
		return 1
	}
	if !ok || mem.Kind != store.KindApp {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: push is only available to paired app keys")
		return 1
	}
	if len(args) == 0 {
		fmt.Fprintln(sess.Stderr(), pushUsage)
		return 2
	}

	switch args[0] {
	case "register":
		return s.cmdPushRegister(sess, room.ID, mem, args[1:])
	case "unregister":
		return s.cmdPushUnregister(sess, mem, args[1:])
	default:
		fmt.Fprintln(sess.Stderr(), pushUsage)
		return 2
	}
}

func (s *Server) cmdPushRegister(sess ssh.Session, roomID string, mem store.Member, args []string) int {
	fs := flag.NewFlagSet("push register", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var platform, env, rawToken string
	fs.StringVar(&platform, "platform", "", "")
	fs.StringVar(&env, "env", "", "")
	fs.StringVar(&rawToken, "token", "", "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		fmt.Fprintln(sess.Stderr(), pushUsage)
		return 2
	}
	if !pushPlatforms[platform] || !pushEnvs[env] {
		fmt.Fprintln(sess.Stderr(), pushUsage)
		return 2
	}
	token, ok := normalizePushToken(platform, rawToken)
	if !ok {
		fmt.Fprintln(sess.Stderr(), pushUsage)
		return 2
	}
	reg, ok := s.Mesh.Store.(store.PushRegistry)
	if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: push registry is not available on this server")
		return 1
	}
	ep := store.PushEndpoint{
		FP:        mem.Fingerprint(),
		RoomID:    roomID,
		Platform:  platform,
		Env:       env,
		Token:     token,
		UpdatedAt: time.Now().UTC(),
	}
	if err := reg.PutPushEndpoint(ep); err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	return 0
}

func (s *Server) cmdPushUnregister(sess ssh.Session, mem store.Member, args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(sess.Stderr(), pushUsage)
		return 2
	}
	reg, ok := s.Mesh.Store.(store.PushRegistry)
	if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: push registry is not available on this server")
		return 1
	}
	if err := reg.DeletePushEndpoint(mem.Fingerprint()); err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	return 0
}

func normalizePushToken(platform, raw string) (string, bool) {
	tok := strings.TrimSpace(raw)
	if tok == "" {
		return "", false
	}
	switch platform {
	case "ios":
		if len(tok) > 64 {
			return "", false
		}
		for i := 0; i < len(tok); i++ {
			c := tok[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return "", false
			}
		}
		return strings.ToLower(tok), true
	case "android":
		if len(tok) > 512 {
			return "", false
		}
		for i := 0; i < len(tok); i++ {
			c := tok[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == ':' || c == '_' || c == '-') {
				return "", false
			}
		}
		return tok, true
	default:
		return "", false
	}
}
