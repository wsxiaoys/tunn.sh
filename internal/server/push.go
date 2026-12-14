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
// and `ssh tunn.sh push live ...`. Only paired app keys (KindApp) may manage
// their push endpoint record.
func (s *Server) cmdPush(sess ssh.Session, args []string) int {
	res, ok, err := s.Mesh.Store.Lookup(sessionKey(sess))
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrUnavailable)
		return 1
	}
	if !ok || !res.IsApp() {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: push is only available to paired app keys")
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
	reg, ok := s.Mesh.Store.(store.PushRegistry)
	if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: push registry is not available on this server")
		return 1
	}
	fp := dev.Fingerprint()
	ep := store.PushEndpoint{
		FP:        fp,
		RoomID:    roomID,
		Platform:  platform,
		Env:       env,
		Token:     token,
		UpdatedAt: time.Now().UTC(),
	}
	cur, found, err := reg.GetPushEndpoint(fp)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	// Preserve Live Activity opt-in and tokens across routine APNs/FCM token
	// refreshes for the same room and platform.
	if found && cur.RoomID == roomID && cur.Platform == platform {
		ep.LiveEnabled = cur.LiveEnabled
		ep.PushToStartArmed = cur.PushToStartArmed
		ep.LiveStartToken = cur.LiveStartToken
		ep.LiveUpdateToken = cur.LiveUpdateToken
	}
	if err := reg.PutPushEndpoint(ep); err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	if ep.LiveEnabled {
		s.LivePush.Schedule(roomID)
	}
	return 0
}

func (s *Server) cmdPushUnregister(sess ssh.Session, roomID string, dev store.Device, args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(sess.Stderr(), pushUsage)
		return 2
	}
	reg, ok := s.Mesh.Store.(store.PushRegistry)
	if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: push registry is not available on this server")
		return 1
	}
	fp := dev.Fingerprint()
	if err := reg.DeletePushEndpoint(fp); err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	s.LivePush.ClearSubscriber(roomID, fp)
	s.Mesh.NotifyLiveChanged(roomID, fp)
	s.Mesh.SyncKeys(roomID)
	return 0
}

func (s *Server) cmdPushLive(sess ssh.Session, roomID string, dev store.Device, args []string) int {
	fs := flag.NewFlagSet("push live", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var (
		enabledStr       string
		armedStr         string
		platform         string
		env              string
		rawStartToken    string
		rawUpdateToken   string
		clearUpdateToken bool
	)
	fs.StringVar(&enabledStr, "enabled", "", "")
	fs.StringVar(&armedStr, "armed", "", "")
	fs.StringVar(&platform, "platform", "", "")
	fs.StringVar(&env, "env", "", "")
	fs.StringVar(&rawStartToken, "start-token", "", "")
	fs.StringVar(&rawUpdateToken, "update-token", "", "")
	fs.BoolVar(&clearUpdateToken, "clear-update-token", false, "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		fmt.Fprintln(sess.Stderr(), pushUsage)
		return 2
	}

	var enabled bool
	switch enabledStr {
	case "true":
		enabled = true
	case "false":
		enabled = false
	default:
		fmt.Fprintln(sess.Stderr(), pushUsage)
		return 2
	}
	var armed, armedSet bool
	switch armedStr {
	case "":
	case "true":
		armed, armedSet = true, true
	case "false":
		armed, armedSet = false, true
	default:
		fmt.Fprintln(sess.Stderr(), pushUsage)
		return 2
	}
	if platform != "" && !pushPlatforms[platform] {
		fmt.Fprintln(sess.Stderr(), pushUsage)
		return 2
	}
	if env != "" && !pushEnvs[env] {
		fmt.Fprintln(sess.Stderr(), pushUsage)
		return 2
	}

	fp := dev.Fingerprint()

	if !enabled {
		if rawStartToken != "" || rawUpdateToken != "" || clearUpdateToken || armedSet {
			fmt.Fprintln(sess.Stderr(), pushUsage)
			return 2
		}
		reg, ok := s.Mesh.Store.(store.PushRegistry)
		if !ok {
			fmt.Fprintln(sess.Stderr(), "tunn.sh: push registry is not available on this server")
			return 1
		}
		cur, found, err := reg.GetPushEndpoint(fp)
		if err != nil {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
			return 1
		}
		if !found {
			if claimer, ok := s.Mesh.Store.(store.LiveStartClaimer); ok {
				_ = claimer.ReleaseLiveStart(fp)
			}
			return 0
		}
		cur.LiveEnabled = false
		cur.PushToStartArmed = false
		cur.LiveStartToken = ""
		cur.LiveUpdateToken = ""
		cur.UpdatedAt = time.Now().UTC()
		if err := reg.PutPushEndpoint(cur); err != nil {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
			return 1
		}
		if claimer, ok := s.Mesh.Store.(store.LiveStartClaimer); ok {
			_ = claimer.ReleaseLiveStart(fp)
		}
		s.LivePush.ClearSubscriber(roomID, fp)
		s.Mesh.NotifyLiveChanged(roomID, fp)
		s.Mesh.SyncKeys(roomID)
		return 0
	}

	if clearUpdateToken && rawUpdateToken != "" {
		fmt.Fprintln(sess.Stderr(), pushUsage)
		return 2
	}
	var startToken, updateToken string
	if rawStartToken != "" {
		var ok bool
		startToken, ok = normalizeLiveHexToken(rawStartToken)
		if !ok {
			fmt.Fprintln(sess.Stderr(), pushUsage)
			return 2
		}
	}
	if rawUpdateToken != "" {
		var ok bool
		updateToken, ok = normalizeLiveHexToken(rawUpdateToken)
		if !ok {
			fmt.Fprintln(sess.Stderr(), pushUsage)
			return 2
		}
	}

	reg, ok := s.Mesh.Store.(store.PushRegistry)
	if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: push registry is not available on this server")
		return 1
	}

	cur, found, err := reg.GetPushEndpoint(fp)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	prevStartToken := ""
	if !found {
		if platform == "" || env == "" {
			fmt.Fprintln(sess.Stderr(), pushUsage)
			return 2
		}
		cur = store.PushEndpoint{
			FP:       fp,
			RoomID:   roomID,
			Platform: platform,
			Env:      env,
		}
	} else {
		prevStartToken = cur.LiveStartToken
		cur.FP = fp
		cur.RoomID = roomID
		if platform != "" {
			cur.Platform = platform
		}
		if env != "" {
			cur.Env = env
		}
		if !pushPlatforms[cur.Platform] || !pushEnvs[cur.Env] {
			fmt.Fprintln(sess.Stderr(), pushUsage)
			return 2
		}
	}

	if cur.Platform == "android" {
		if startToken != "" || updateToken != "" || clearUpdateToken || armedSet {
			fmt.Fprintln(sess.Stderr(), pushUsage)
			return 2
		}
		cur.PushToStartArmed = false
		cur.LiveStartToken = ""
		cur.LiveUpdateToken = ""
	} else {
		if armedSet {
			cur.PushToStartArmed = armed
		}
		if startToken != "" {
			cur.LiveStartToken = startToken
		}
		if clearUpdateToken {
			cur.LiveUpdateToken = ""
		} else if updateToken != "" {
			cur.LiveUpdateToken = updateToken
		}
	}

	cur.LiveEnabled = true
	cur.UpdatedAt = time.Now().UTC()
	if err := reg.PutPushEndpoint(cur); err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	if clearUpdateToken {
		if claimer, ok := s.Mesh.Store.(store.LiveStartClaimer); ok {
			_ = claimer.ReleaseLiveStart(fp)
		}
		s.LivePush.ClearSubscriber(roomID, fp)
		s.Mesh.NotifyLiveChanged(roomID, fp)
	} else if startToken != "" && startToken != prevStartToken {
		if claimer, ok := s.Mesh.Store.(store.LiveStartClaimer); ok {
			_ = claimer.ReleaseLiveStart(fp)
		}
	}
	s.Mesh.SyncKeys(roomID)
	s.LivePush.Schedule(roomID)
	return 0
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
