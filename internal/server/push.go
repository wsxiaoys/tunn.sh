package server

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"charm.land/ssh"

	"tunn.sh/internal/store"
)

var errPushUsage = errors.New("invalid push arguments")

const pushUsage = "tunn.sh: usage: push register --platform <ios|android> --env <prod|sandbox> --token <token> | push unregister | push live --enabled <true|false> [--platform <ios|android>] [--env <prod|sandbox>] [--start-token <hex>] [--update-token <hex>] [--clear-update-token] [--armed <true|false>]"

var pushPlatforms = map[string]bool{
	"ios":     true,
	"android": true,
}

var pushEnvs = map[string]bool{
	"prod":    true,
	"sandbox": true,
}

// cmdPush handles `ssh tunn.sh push register ...`, `ssh tunn.sh push unregister`,
// and `ssh tunn.sh push live ...`. Only device keys may manage their push
// endpoint record.
func (s *Server) cmdPush(sess ssh.Session, args []string) int {
	res, ok, err := s.Mesh.Store.Lookup(sessionKey(sess))
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrUnavailable)
		return 1
	}
	return s.cmdPushWithLookup(sess, args, res, ok)
}

func (s *Server) cmdPushWithLookup(sess ssh.Session, args []string, res store.LookupResult, ok bool) int {
	if !ok || !res.IsDevice() {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: push is only available to device keys")
		return 1
	}
	if len(args) == 0 {
		fmt.Fprintln(sess.Stderr(), pushUsage)
		return 2
	}

	switch args[0] {
	case "register":
		return s.cmdPushRegister(sess, res.Room.ID, *res.Device, args[1:])
	case "unregister":
		return s.cmdPushUnregister(sess, res.Room.ID, *res.Device, args[1:])
	case "live":
		return s.cmdPushLive(sess, res.Room.ID, *res.Device, args[1:])
	default:
		fmt.Fprintln(sess.Stderr(), pushUsage)
		return 2
	}
}

func (s *Server) cmdPushRegister(sess ssh.Session, roomID string, dev store.Device, args []string) int {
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
	reg, ok := s.pushRegistry(sess)
	if !ok {
		return 1
	}
	fp := dev.Fingerprint()
	var liveEnabled bool
	err := reg.UpdatePushEndpoint(fp, func(cur store.PushEndpoint, found bool) (store.PushEndpoint, store.PushUpdateAction, error) {
		ep := store.PushEndpoint{
			FP:        fp,
			RoomID:    roomID,
			Platform:  platform,
			Env:       env,
			Token:     token,
			UpdatedAt: time.Now().UTC(),
		}
		// Preserve Live Activity opt-in and tokens across routine APNs/FCM token
		// refreshes for the same room and platform.
		if found && cur.RoomID == roomID && cur.Platform == platform {
			ep.LiveEnabled = cur.LiveEnabled
			ep.PushToStartArmed = cur.PushToStartArmed
			ep.LiveStartToken = cur.LiveStartToken
			ep.LiveUpdateToken = cur.LiveUpdateToken
		}
		liveEnabled = ep.LiveEnabled
		return ep, store.PushUpdatePut, nil
	})
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	if liveEnabled {
		s.LivePush.Schedule(roomID)
	}
	return 0
}

func (s *Server) cmdPushUnregister(sess ssh.Session, roomID string, dev store.Device, args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(sess.Stderr(), pushUsage)
		return 2
	}
	reg, ok := s.pushRegistry(sess)
	if !ok {
		return 1
	}
	fp := dev.Fingerprint()
	if err := reg.DeletePushEndpoint(fp); err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	s.LivePush.ClearSubscriber(roomID, fp)
	s.Mesh.SyncKeysWithLive(roomID, fp)
	return 0
}

func (s *Server) pushRegistry(sess ssh.Session) (store.PushRegistry, bool) {
	reg, ok := s.Mesh.Store.(store.PushRegistry)
	if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: push registry is not available on this server")
		return nil, false
	}
	return reg, true
}

func (s *Server) releaseLiveStart(fp string) {
	if claimer, ok := s.Mesh.Store.(store.LiveStartClaimer); ok {
		if err := claimer.ReleaseLiveStart(fp); err != nil {
			slog.Warn("push live start claim release failed", "fp", fp, "err", err)
		}
	}
}

type pushLiveArgs struct {
	enabled          bool
	armed            bool
	armedSet         bool
	platform         string
	env              string
	startToken       string
	updateToken      string
	clearUpdateToken bool
}

func parsePushLiveArgs(args []string) (pushLiveArgs, bool) {
	fs := flag.NewFlagSet("push live", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var (
		enabledStr     string
		armedStr       string
		rawStartToken  string
		rawUpdateToken string
		opts           pushLiveArgs
	)
	fs.StringVar(&enabledStr, "enabled", "", "")
	fs.StringVar(&armedStr, "armed", "", "")
	fs.StringVar(&opts.platform, "platform", "", "")
	fs.StringVar(&opts.env, "env", "", "")
	fs.StringVar(&rawStartToken, "start-token", "", "")
	fs.StringVar(&rawUpdateToken, "update-token", "", "")
	fs.BoolVar(&opts.clearUpdateToken, "clear-update-token", false, "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return pushLiveArgs{}, false
	}

	switch enabledStr {
	case "true":
		opts.enabled = true
	case "false":
		opts.enabled = false
	default:
		return pushLiveArgs{}, false
	}
	switch armedStr {
	case "":
	case "true":
		opts.armed, opts.armedSet = true, true
	case "false":
		opts.armed, opts.armedSet = false, true
	default:
		return pushLiveArgs{}, false
	}
	if opts.platform != "" && !pushPlatforms[opts.platform] {
		return pushLiveArgs{}, false
	}
	if opts.env != "" && !pushEnvs[opts.env] {
		return pushLiveArgs{}, false
	}

	if !opts.enabled {
		if rawStartToken != "" || rawUpdateToken != "" || opts.clearUpdateToken || opts.armedSet {
			return pushLiveArgs{}, false
		}
		return opts, true
	}

	if opts.clearUpdateToken && rawUpdateToken != "" {
		return pushLiveArgs{}, false
	}
	if rawStartToken != "" {
		tok, ok := normalizeLiveHexToken(rawStartToken)
		if !ok {
			return pushLiveArgs{}, false
		}
		opts.startToken = tok
	}
	if rawUpdateToken != "" {
		tok, ok := normalizeLiveHexToken(rawUpdateToken)
		if !ok {
			return pushLiveArgs{}, false
		}
		opts.updateToken = tok
	}
	return opts, true
}

func (s *Server) cmdPushLive(sess ssh.Session, roomID string, dev store.Device, args []string) int {
	opts, ok := parsePushLiveArgs(args)
	if !ok {
		fmt.Fprintln(sess.Stderr(), pushUsage)
		return 2
	}
	reg, ok := s.pushRegistry(sess)
	if !ok {
		return 1
	}
	fp := dev.Fingerprint()
	if !opts.enabled {
		return s.disablePushLive(sess, reg, roomID, fp)
	}
	return s.enablePushLive(sess, reg, roomID, fp, opts)
}

func (s *Server) disablePushLive(sess ssh.Session, reg store.PushRegistry, roomID, fp string) int {
	var updated bool
	err := reg.UpdatePushEndpoint(fp, func(cur store.PushEndpoint, found bool) (store.PushEndpoint, store.PushUpdateAction, error) {
		if !found {
			updated = false
			return store.PushEndpoint{}, store.PushUpdateAbort, nil
		}
		cur.LiveEnabled = false
		cur.PushToStartArmed = false
		cur.LiveStartToken = ""
		cur.LiveUpdateToken = ""
		cur.UpdatedAt = time.Now().UTC()
		updated = true
		return cur, store.PushUpdatePut, nil
	})
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	if !updated {
		s.releaseLiveStart(fp)
		return 0
	}
	s.releaseLiveStart(fp)
	s.LivePush.ClearSubscriber(roomID, fp)
	s.Mesh.SyncKeysWithLive(roomID, fp)
	return 0
}

func (s *Server) enablePushLive(sess ssh.Session, reg store.PushRegistry, roomID, fp string, opts pushLiveArgs) int {
	var prevStartToken string
	err := reg.UpdatePushEndpoint(fp, func(cur store.PushEndpoint, found bool) (store.PushEndpoint, store.PushUpdateAction, error) {
		prevStartToken = ""
		if !found {
			if opts.platform == "" || opts.env == "" {
				return store.PushEndpoint{}, store.PushUpdateAbort, errPushUsage
			}
			cur = store.PushEndpoint{
				FP:       fp,
				RoomID:   roomID,
				Platform: opts.platform,
				Env:      opts.env,
			}
		} else {
			prevStartToken = cur.LiveStartToken
			cur.FP = fp
			cur.RoomID = roomID
			if opts.platform != "" {
				cur.Platform = opts.platform
			}
			if opts.env != "" {
				cur.Env = opts.env
			}
			if !pushPlatforms[cur.Platform] || !pushEnvs[cur.Env] {
				return store.PushEndpoint{}, store.PushUpdateAbort, errPushUsage
			}
		}

		if !applyPushLiveOptions(&cur, opts) {
			return store.PushEndpoint{}, store.PushUpdateAbort, errPushUsage
		}

		cur.LiveEnabled = true
		cur.UpdatedAt = time.Now().UTC()
		return cur, store.PushUpdatePut, nil
	})
	if errors.Is(err, errPushUsage) {
		fmt.Fprintln(sess.Stderr(), pushUsage)
		return 2
	}
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	clearFP := ""
	if opts.clearUpdateToken {
		s.releaseLiveStart(fp)
		s.LivePush.ClearSubscriber(roomID, fp)
		clearFP = fp
	} else if opts.startToken != "" && opts.startToken != prevStartToken {
		s.releaseLiveStart(fp)
	}
	s.Mesh.SyncKeysWithLive(roomID, clearFP)
	s.LivePush.Schedule(roomID)
	return 0
}

func applyPushLiveOptions(ep *store.PushEndpoint, opts pushLiveArgs) bool {
	if ep.Platform == "android" {
		if opts.startToken != "" || opts.updateToken != "" || opts.clearUpdateToken || opts.armedSet {
			return false
		}
		ep.PushToStartArmed = false
		ep.LiveStartToken = ""
		ep.LiveUpdateToken = ""
		return true
	}
	if opts.armedSet {
		ep.PushToStartArmed = opts.armed
	}
	if opts.startToken != "" {
		ep.LiveStartToken = opts.startToken
	}
	if opts.clearUpdateToken {
		ep.LiveUpdateToken = ""
	} else if opts.updateToken != "" {
		ep.LiveUpdateToken = opts.updateToken
	}
	return true
}

func normalizeLiveHexToken(raw string) (string, bool) {
	tok := strings.TrimSpace(raw)
	if tok == "" || len(tok) > 512 {
		return "", false
	}
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return "", false
		}
	}
	return strings.ToLower(tok), true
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
