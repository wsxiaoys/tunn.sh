package server

import (
	"encoding/json"
	"fmt"

	"charm.land/ssh"

	"tunn.sh/internal/store"
)

// cmdSync is the caller-side refresh endpoint: `ssh <relay> sync <os>/<arch>`.
// An authorized room member (a caller running `tunn dial`) asks the relay what
// the current client build and room ID are, so it can refresh `$cache/tunn`,
// ~/.ssh/config and its locally rendered agent skill in the background —
// decoupled from the relay's own punch path. It authenticates like
// cmdDownload: a key that is in no room is refused. The reply is
// compact JSON:
//
//	{"build":"<sha256>","download_url":"<https-url>","room":"<room-id>"}
//
// build is "" when the server serves no client for the platform, and
// download_url is omitted when no release base URL is configured.
func (s *Server) cmdSync(sess ssh.Session, args []string) int {
	res, ok, err := s.Mesh.Store.Lookup(sessionKey(sess))
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrUnavailable)
		return 1
	}
	return s.cmdSyncWithLookup(sess, args, res, ok)
}

func (s *Server) cmdSyncWithLookup(sess ssh.Session, args []string, res store.LookupResult, ok bool) int {
	if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: permission denied (this key is not in a room)")
		return 1
	}
	if len(args) != 1 {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: usage: sync <os>/<arch>")
		return 2
	}
	build := ""
	downloadURL := ""
	if s.clients != nil {
		if c, ok := s.clients.get(args[0]); ok {
			build = c.sum()
			if build != "" && s.DownloadBaseURL != "" && c.filename != "" {
				downloadURL = s.DownloadBaseURL + "/" + c.filename
			}
		}
	}
	if err := json.NewEncoder(sess).Encode(struct {
		Build       string `json:"build"`
		DownloadURL string `json:"download_url,omitempty"`
		Room        string `json:"room"`
		CallerFP    string `json:"caller_fp,omitempty"`
	}{Build: build, DownloadURL: downloadURL, Room: res.Room.ID, CallerFP: res.Fingerprint()}); err != nil {
		return 1
	}
	return 0
}
