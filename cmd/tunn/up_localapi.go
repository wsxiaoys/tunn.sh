package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/httprewrite"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/sysproxy"
)

func (rt *upRuntime) buildMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/status", rt.handleStatus)
	mux.HandleFunc("/v1/web", rt.handleWeb)
	mux.HandleFunc("/v1/web/rewrite", rt.handleWebRewrite)
	mux.HandleFunc("/v1/web/rewrite-prompt", rt.handleWebRewritePrompt)
	mux.HandleFunc("/v1/exit", rt.handleExit)
	mux.HandleFunc("/v1/logs", rt.handleLogs)

	sub, err := fs.Sub(uiFS, "webui/dist")
	if err != nil {
		panic(err)
	}
	mux.Handle("/", newWebUIHandler(sub))
	return mux
}

const webUIPlaceholderHTML = `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><title>tunn up</title></head>
<body>
<h1>tunn up web UI not built</h1>
<p>This binary was built without the embedded web UI bundle. Run <code>make webui</code> (or <code>make build</code>) to build it.</p>
</body>
</html>
`

func hasWebUIBundle(sub fs.FS) bool {
	f, err := sub.Open("index.html")
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

func newWebUIHandler(sub fs.FS) http.Handler {
	hasBundle := hasWebUIBundle(sub)
	fileSrv := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if !hasBundle {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = io.WriteString(w, webUIPlaceholderHTML)
			}
			return
		}
		fileSrv.ServeHTTP(w, r)
	})
}

// localSecurityMiddleware enforces:
//   - 403 for any request whose Host is not 127.0.0.1:<port> or localhost:<port>
//   - 403 for a mutating POST /v1/* without same-origin evidence
//     (Sec-Fetch-Site: same-origin, matching Origin, or a non-browser client
//     sending neither Origin nor Sec-Fetch-Site).
func localSecurityMiddleware(port int, next http.Handler) http.Handler {
	portStr := strconv.Itoa(port)
	allowedHost1 := "127.0.0.1:" + portStr
	allowedHost2 := "localhost:" + portStr
	allowedOrigin1 := "http://" + allowedHost1
	allowedOrigin2 := "http://" + allowedHost2

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(strings.TrimSpace(r.Host))
		if host != allowedHost1 && host != allowedHost2 {
			http.Error(w, "forbidden: invalid Host header", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/") {
			sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
			origin := strings.ToLower(strings.TrimSpace(r.Header.Get("Origin")))
			if sfs != "" && sfs != "same-origin" {
				http.Error(w, "forbidden: cross-site request", http.StatusForbidden)
				return
			}
			if origin != "" && origin != allowedOrigin1 && origin != allowedOrigin2 {
				http.Error(w, "forbidden: cross-origin request", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (rt *upRuntime) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rep := buildStatusReport(rt.deviceStatus())
	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(&rep)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

type webToggleReq struct {
	Enabled *bool `json:"enabled"`
}

type webToggleResp struct {
	Enabled           bool                `json:"enabled"`
	PACURL            string              `json:"pac_url"`
	PACState          string              `json:"pac_state"`
	Applied           []string            `json:"applied,omitempty"`
	Conflicts         []sysproxy.Conflict `json:"conflicts,omitempty"`
	Unsupported       bool                `json:"unsupported,omitempty"`
	UnsupportedReason string              `json:"unsupported_reason,omitempty"`
	Rules             string              `json:"rules,omitempty"`
	Restored          []string            `json:"restored,omitempty"`
	Skipped           []string            `json:"skipped,omitempty"`
}

func (rt *upRuntime) handleWeb(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req webToggleReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil || req.Enabled == nil {
		writeJSONError(w, http.StatusBadRequest, "expected JSON body {\"enabled\":true|false}")
		return
	}

	rt.webMu.Lock()
	defer rt.webMu.Unlock()

	select {
	case <-rt.shutdownCh:
		writeJSONError(w, http.StatusServiceUnavailable, "shutting down")
		return
	default:
	}

	want := *req.Enabled
	resp := webToggleResp{
		Enabled: want,
		PACURL:  rt.pacURLLocked(),
	}

	if want {
		rt.exitMu.Lock()
		exitActive := rt.exitEnabled
		rt.exitMu.Unlock()

		prevVersion := rt.pacVersion
		prevExitApplied := rt.pacExitApplied
		if rt.proxy != nil {
			rt.proxy.SetExitPACActive(exitActive)
		}
		if exitActive && !rt.pacExitApplied {
			rt.pacVersion++
			rt.pacExitApplied = true
		}
		pacURL := rt.pacURLLocked()
		resp.PACURL = pacURL

		res, err := upApplyPAC(pacURL, upPACStatePath())
		if err != nil {
			rt.pacVersion = prevVersion
			rt.pacExitApplied = prevExitApplied
			fmt.Fprintf(rt.logw, "tunn up: system PAC on: error: %v\n", err)
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		rt.webEnabled = true
		rt.pacResult = res
		if err := updateWebEnabledPref(true); err != nil {
			fmt.Fprintf(rt.logw, "tunn up: save prefs.json failed: %v\n", err)
		}
		resp.Applied = res.Applied
		resp.Conflicts = res.Conflicts
		resp.Unsupported = res.Unsupported
		resp.UnsupportedReason = res.UnsupportedReason
		switch {
		case res.Unsupported:
			resp.PACState = "unsupported"
			resp.Rules = sysproxy.FormatRules("127.0.0.1", rt.exitPort())
		case len(res.Conflicts) > 0:
			resp.PACState = "conflict"
			resp.Rules = sysproxy.FormatRules("127.0.0.1", rt.exitPort())
		default:
			resp.PACState = "active"
		}
		fmt.Fprintf(rt.logw, "tunn up: system PAC enabled (pac=%s)\n", resp.PACState)
	} else {
		restored, skipped, err := upRestorePAC(upPACStatePath())
		if err != nil {
			fmt.Fprintf(rt.logw, "tunn up: system PAC off: restore error: %v\n", err)
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		rt.webEnabled = false
		rt.pacExitApplied = false
		rt.pacResult = sysproxy.ApplyResult{}
		if err := updateWebEnabledPref(false); err != nil {
			fmt.Fprintf(rt.logw, "tunn up: save prefs.json failed: %v\n", err)
		}
		resp.PACState = "off"
		resp.Restored = restored
		resp.Skipped = skipped
		fmt.Fprintf(rt.logw, "tunn up: system PAC disabled\n")
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(&resp)
}

func updateWebEnabledPref(enabled bool) error {
	dataDir := env.DataDir()
	p, err := prefs.Load(dataDir)
	if err != nil {
		return err
	}
	p.Web.Enabled = enabled
	return prefs.Save(dataDir, p)
}

type webRewriteReq struct {
	Default *bool  `json:"default,omitempty"`
	Origin  string `json:"origin,omitempty"`
	Enabled *bool  `json:"enabled,omitempty"`
	Remove  bool   `json:"remove,omitempty"`
}

type webRewriteResp struct {
	Rewrite map[string]bool `json:"rewrite"`
}

func (rt *upRuntime) handleWebRewrite(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req webRewriteReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Default == nil && strings.TrimSpace(req.Origin) == "" {
		writeJSONError(w, http.StatusBadRequest, "expected \"default\" and/or \"origin\"")
		return
	}
	var normOrigin string
	if strings.TrimSpace(req.Origin) != "" {
		normOrigin = httprewrite.NormalizeOrigin(req.Origin)
		if normOrigin == "" {
			writeJSONError(w, http.StatusBadRequest, "invalid origin: expected <node>.tunn[:port]")
			return
		}
		if !req.Remove && req.Enabled == nil {
			writeJSONError(w, http.StatusBadRequest, "expected \"enabled\" or \"remove\" for origin")
			return
		}
	}

	rt.webMu.Lock()
	defer rt.webMu.Unlock()

	select {
	case <-rt.shutdownCh:
		writeJSONError(w, http.StatusServiceUnavailable, "shutting down")
		return
	default:
	}

	dataDir := env.DataDir()
	p, err := prefs.Load(dataDir)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("load prefs: %v", err))
		return
	}
	rules := maps.Clone(p.Web.Rewrite)
	if rules == nil {
		rules = make(map[string]bool)
	}
	if req.Default != nil {
		if *req.Default {
			rules[prefs.RewriteWildcard] = true
		} else {
			delete(rules, prefs.RewriteWildcard)
		}
	}
	if normOrigin != "" {
		if req.Remove {
			delete(rules, normOrigin)
		} else {
			rules[normOrigin] = *req.Enabled
		}
	}
	p.Web.Rewrite = prefs.NormalizeRewrite(rules)
	if err := prefs.Save(dataDir, p); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("save prefs: %v", err))
		return
	}
	rt.proxy.SetRewriteRules(p.Web.Rewrite)

	out := p.Web.Rewrite
	if out == nil {
		out = map[string]bool{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(webRewriteResp{Rewrite: out})
}

func (rt *upRuntime) handleWebRewritePrompt(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSONError(w, http.StatusNotFound, "prompt not found")
		return
	}
	now := time.Now()
	rt.promptMu.Lock()
	p, ok := rt.prompts[id]
	if ok && now.Sub(p.createdAt) > rewritePromptTTL {
		delete(rt.prompts, id)
		ok = false
	}
	rt.promptMu.Unlock()

	if !ok || !validTunnHTTPURL(p.URL) {
		writeJSONError(w, http.StatusNotFound, "prompt not found or expired")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(p)
}

type exitUpdateReq struct {
	Enabled *bool   `json:"enabled,omitempty"`
	Node    *string `json:"node,omitempty"`
}

func (rt *upRuntime) handleExit(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		refresh := r.URL.Query().Get("refresh")
		force := refresh == "1" || strings.EqualFold(refresh, "true")
		rt.refreshExitNodes(r.Context(), force)
		snap := rt.exitStatusSnapshot()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(snap)
		return

	case http.MethodPost:
		var req exitUpdateReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		if req.Enabled == nil && req.Node == nil {
			writeJSONError(w, http.StatusBadRequest, "expected \"enabled\" and/or \"node\"")
			return
		}

		rt.exitOpMu.Lock()
		defer rt.exitOpMu.Unlock()

		select {
		case <-rt.shutdownCh:
			writeJSONError(w, http.StatusServiceUnavailable, "shutting down")
			return
		default:
		}

		// Disable / clear exit routing.
		if (req.Enabled != nil && !*req.Enabled) || (req.Enabled == nil && req.Node != nil && strings.TrimSpace(*req.Node) == "") {
			if rt.exitClient != nil {
				rt.exitClient.Clear()
			}
			rt.exitMu.Lock()
			rt.exitEnabled = false
			rt.exitMu.Unlock()
			rt.syncExitPAC(false)
			fmt.Fprintf(rt.logw, "tunn up: exit disabled\n")

			snap := rt.exitStatusSnapshot()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(snap)
			return
		}

		// Enable or switch exit node. Ensure we have room nodes to validate
		// relay capability and resolve HostKey.
		nodes := rt.refreshExitNodes(r.Context(), false)

		var targetName string
		if req.Node != nil {
			targetName = strings.TrimSpace(*req.Node)
		}
		if targetName == "" && rt.exitClient != nil {
			targetName = rt.exitClient.SelectedNode().Name
		}
		if local := localNodeName(); local != "" && targetName != "" && strings.EqualFold(targetName, local) {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("cannot use local node %q as exit node", targetName))
			return
		}
		var target exitNodeInfo
		found := false
		if targetName == "" {
			target, found = defaultExitNode(nodes)
			if !found {
				writeJSONError(w, http.StatusBadRequest, "no relay-capable exit node available")
				return
			}
		} else {
			for _, n := range nodes {
				if n.Name == targetName {
					target = n
					found = true
					break
				}
			}
			if !found {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("unknown exit node %q", targetName))
				return
			}
			if !target.Relay {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("exit node %q is not relay-capable", targetName))
				return
			}
		}

		rt.exitMu.Lock()
		rt.exitEnabled = true
		rt.exitMu.Unlock()

		dialCtx, dialCancel := context.WithTimeout(r.Context(), exitSelectTimeout)
		go func() {
			select {
			case <-rt.shutdownCh:
				dialCancel()
			case <-dialCtx.Done():
			}
		}()
		st, err := rt.exitClient.Select(dialCtx, exit.ExitNode{
			Name:    target.Name,
			HostKey: target.HostKey,
		})
		dialCancel()
		if err != nil {
			fmt.Fprintf(rt.logw, "tunn up: exit select %s failed (status=%s): %v\n", target.Name, st, err)
		} else {
			fmt.Fprintf(rt.logw, "tunn up: exit selected %s (status=%s)\n", target.Name, st)
		}
		rt.syncExitPAC(true)

		snap := rt.exitStatusSnapshot()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(snap)
		return

	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (rt *upRuntime) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	n := upDefaultLogLines
	if raw := strings.TrimSpace(r.URL.Query().Get("n")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			writeJSONError(w, http.StatusBadRequest, "invalid n parameter")
			return
		}
		n = parsed
	}
	if n > upLogRingCap {
		n = upLogRingCap
	}

	follow := r.URL.Query().Get("follow")
	if follow == "1" || strings.EqualFold(follow, "true") {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		initial, ch, unsub := rt.ring.Subscribe(n)
		defer unsub()

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(http.StatusOK)

		for _, line := range initial {
			fmt.Fprintf(w, "data: %s\n\n", line)
		}
		flusher.Flush()

		for {
			select {
			case <-r.Context().Done():
				return
			case <-rt.shutdownCh:
				return
			case line, ok := <-ch:
				if !ok {
					return
				}
				fmt.Fprintf(w, "data: %s\n\n", line)
				flusher.Flush()
			}
		}
	}

	lines := rt.ring.Snapshot(n)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(struct {
		Lines []string `json:"lines"`
	}{Lines: lines})
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func (rt *upRuntime) exitPort() int {
	if _, portStr, err := net.SplitHostPort(rt.exitAddr); err == nil {
		if p, perr := strconv.Atoi(portStr); perr == nil && p > 0 {
			return p
		}
	}
	return upExitPort(rt.port)
}

func (rt *upRuntime) deviceStatus() deviceStatus {
	ds := deviceStatus{
		Running:  true,
		Mode:     "none",
		Listen:   rt.addr,
		PanelURL: rt.panelURL(),
		Relay:    rt.relay,
		LogPath:  rt.logPath,
		PACState: "off",
		Exit:     rt.exitStatusSnapshot(),
	}
	installed, mode, unitPath := detectInstalledUpService()
	ds.Installed = installed
	ds.UnitPath = unitPath
	if installed {
		ds.Mode = mode
	} else if rt.foreground {
		ds.Mode = "foreground"
	}

	rt.webMu.Lock()
	ds.WebEnabled = rt.webEnabled
	ds.PAC = rt.pacURLLocked()
	res := rt.pacResult
	rt.webMu.Unlock()

	if rt.proxy != nil {
		rules := rt.proxy.RewriteRules()
		ds.Rewrite = rules
		wp := prefs.WebPrefs{Rewrite: rules}
		if recents := rt.proxy.RecentOrigins(); len(recents) > 0 {
			ds.RecentOrigins = make([]recentOriginStatus, 0, len(recents))
			for _, ro := range recents {
				enabled, _ := wp.RewriteFor(ro.Origin)
				ds.RecentOrigins = append(ds.RecentOrigins, recentOriginStatus{
					Origin:         ro.Origin,
					LastStatus:     ro.LastStatus,
					RewriteEnabled: enabled,
				})
			}
		}
	}

	if ds.WebEnabled {
		ds.Applied = res.Applied
		ds.Conflicts = res.Conflicts
		ds.Unsupported = res.Unsupported
		ds.UnsupportedReason = res.UnsupportedReason
		switch {
		case res.Unsupported:
			ds.PACState = "unsupported"
			ds.Rules = sysproxy.FormatRules("127.0.0.1", rt.exitPort())
		case len(res.Conflicts) > 0:
			ds.PACState = "conflict"
			ds.Rules = sysproxy.FormatRules("127.0.0.1", rt.exitPort())
		case len(res.Applied) > 0:
			ds.PACState = "active"
		default:
			if _, ok, err := upLoadPACState(upPACStatePath()); err == nil && ok {
				ds.PACState = "active"
			}
		}
	}
	return ds
}
