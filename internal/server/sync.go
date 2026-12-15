package server

import (
	"encoding/json"
	"fmt"

	"charm.land/ssh"

	"tunn.sh/internal/skill"
	"tunn.sh/internal/store"
)

// cmdSync is the caller-side refresh endpoint: `ssh <relay> sync <os>/<arch>`.
// An authorized room member (a caller running `tunn dial`) asks the relay what
// the current client build and room skill are, so it can refresh `$cache/tunn`,
// ~/.ssh/config and the agent skill in the background — decoupled from the
// relay's own punch path. It authenticates exactly like cmdSkill/cmdDownload:
// a key that is in no room is refused. The reply is compact JSON:
//
//	{"build":"<sha256>","skill":"<markdown>"}
//
// build is "" when the server serves no client for the platform.
func (s *Server) cmdSync(sess ssh.Session, args []string) int {
	res, ok, err := s.Mesh.Store.Lookup(sessionKey(sess))
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrUnavailable)
		return 1
	}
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
		Skill       string `json:"skill"`
	}{Build: build, DownloadURL: downloadURL, Skill: skill.Markdown(res.Room.ID)}); err != nil {
		return 1
	}
	return 0
}
