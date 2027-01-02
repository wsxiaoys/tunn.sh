package server

import (
	"encoding/json"
	"fmt"

	"charm.land/ssh"

	"tunn.sh/internal/store"
)

type syncExtEntry struct {
	Build       string `json:"build"`
	DownloadURL string `json:"download_url,omitempty"`
	Version     string `json:"version,omitempty"`
}

// cmdSync is the caller-side refresh endpoint: `ssh <relay> sync <os>/<arch>`.
// An authorized room member (a caller running `tunn dial`) asks the relay what
// the current client build and room ID are, so it can refresh `$cache/tunn`,
// ~/.ssh/config and its locally rendered agent skill in the background —
// decoupled from the relay's own punch path. A key that is in no room is
// refused. The reply is
// compact JSON:
//
//	{"build":"<sha256>","download_url":"<https-url>","download_base_url":"<https-base>","extensions":{...},"room":"<room-id>"}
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
	var exts map[string]syncExtEntry
	if s.clients != nil {
		if c, ok := s.clients.get(args[0]); ok {
			build = c.sum()
			if build != "" && s.DownloadBaseURL != "" && c.filename != "" {
				downloadURL = s.DownloadBaseURL + "/" + c.filename
			}
		}
		if extMap := s.clients.extForPlatform(args[0]); len(extMap) > 0 {
			exts = make(map[string]syncExtEntry, len(extMap))
			for name, c := range extMap {
				sum := c.sum()
				if sum == "" {
					continue
				}
				entry := syncExtEntry{
					Build:   sum,
					Version: c.version,
				}
				if s.DownloadBaseURL != "" && c.filename != "" {
					entry.DownloadURL = s.DownloadBaseURL + "/" + c.filename
				}
				exts[name] = entry
			}
			if len(exts) == 0 {
				exts = nil
			}
		}
	}
	if err := json.NewEncoder(sess).Encode(struct {
		Build           string                  `json:"build"`
		DownloadURL     string                  `json:"download_url,omitempty"`
		DownloadBaseURL string                  `json:"download_base_url,omitempty"`
		Extensions      map[string]syncExtEntry `json:"extensions,omitempty"`
		Room            string                  `json:"room"`
		CallerFP        string                  `json:"caller_fp,omitempty"`
	}{
		Build:           build,
		DownloadURL:     downloadURL,
		DownloadBaseURL: s.DownloadBaseURL,
		Extensions:      exts,
		Room:            res.Room.ID,
		CallerFP:        res.Fingerprint(),
	}); err != nil {
		return 1
	}
	return 0
}
