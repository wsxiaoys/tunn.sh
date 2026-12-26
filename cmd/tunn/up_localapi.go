package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"tunn.sh/internal/device"
	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/device/ping"
	"tunn.sh/internal/env"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/httprewrite"
	"tunn.sh/internal/naming"
	"tunn.sh/internal/node"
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
	mux.HandleFunc("/v1/ping", rt.handlePing)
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
//   - 403 for any request whose Host is not 127.0.0.1:<port>, localhost:<port>,
//     or <self>.tunn:<port> (case-insensitive, when selfNode returns a valid
//     single-label node name)
//   - 403 for a mutating POST /v1/* without same-origin evidence
//     (Sec-Fetch-Site: same-origin, matching Origin, or a non-browser client
//     sending neither Origin nor Sec-Fetch-Site). Loopback Hosts accept either
//     loopback Origin; <self>.tunn:<port> requires Origin == "http://"+host.
func localSecurityMiddleware(port int, next http.Handler, selfNode func() string) http.Handler {
	portStr := strconv.Itoa(port)
	allowedHost1 := "127.0.0.1:" + portStr
	allowedHost2 := "localhost:" + portStr
	allowedOrigin1 := "http://" + allowedHost1
	allowedOrigin2 := "http://" + allowedHost2

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(strings.TrimSpace(r.Host))
		isLoopback := host == allowedHost1 || host == allowedHost2
		isSelfTunn := false
		if !isLoopback && selfNode != nil {
			name := strings.ToLower(strings.TrimSpace(selfNode()))
			if naming.ValidName(name) {
				isSelfTunn = host == name+naming.TargetSuffix+":"+portStr
			}
		}
		if !isLoopback && !isSelfTunn {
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
			if origin != "" {
				if isLoopback {
					if origin != allowedOrigin1 && origin != allowedOrigin2 {
						http.Error(w, "forbidden: cross-origin request", http.StatusForbidden)
						return
					}
				} else if origin != "http://"+host {
					http.Error(w, "forbidden: cross-origin request", http.StatusForbidden)
					return
				}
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
	pacURL := rt.pacURL()
	resp := webToggleResp{
		Enabled: want,
		PACURL:  pacURL,
	}

	if want {
		res, err := upApplyPAC(pacURL, upPACStatePath())
		if err != nil {
			fmt.Fprintf(rt.logw, "tunn up: tunn web on: error: %v\n", err)
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		rt.webEnabled = true
		rt.pacResult = res
		if err := rt.updatePrefs(func(p *prefs.Prefs) { p.Web.Enabled = true }); err != nil {
			fmt.Fprintf(rt.logw, "tunn up: save prefs.json failed: %v\n", err)
		}
		resp.Applied = res.Applied
		resp.Conflicts = res.Conflicts
		resp.Unsupported = res.Unsupported
		resp.UnsupportedReason = res.UnsupportedReason
		switch {
		case res.Unsupported:
			resp.PACState = "unsupported"
		case len(res.Conflicts) > 0:
			resp.PACState = "conflict"
		default:
			resp.PACState = "active"
		}
		fmt.Fprintf(rt.logw, "tunn up: tunn web enabled (pac=%s)\n", resp.PACState)
	} else {
		restored, skipped, err := upRestorePAC(upPACStatePath())
		if err != nil {
			fmt.Fprintf(rt.logw, "tunn up: tunn web off: restore error: %v\n", err)
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		rt.webEnabled = false
		rt.pacResult = sysproxy.ApplyResult{}
		if err := rt.updatePrefs(func(p *prefs.Prefs) { p.Web.Enabled = false }); err != nil {
			fmt.Fprintf(rt.logw, "tunn up: save prefs.json failed: %v\n", err)
		}
		resp.PACState = "off"
		resp.Restored = restored
		resp.Skipped = skipped
		fmt.Fprintf(rt.logw, "tunn up: tunn web disabled\n")
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(&resp)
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

	var updatedRewrite map[string]bool
	if err := rt.updatePrefs(func(p *prefs.Prefs) {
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
		updatedRewrite = maps.Clone(p.Web.Rewrite)
	}); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("save prefs: %v", err))
		return
	}
	rt.proxy.SetRewriteRules(updatedRewrite)
	if rt.exitSrv != nil {
		rt.exitSrv.RefreshTunnRewrite()
	}

	out := updatedRewrite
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
	serveLogRing(w, r, rt.ring, rt.shutdownCh)
}

func serveLogRing(w http.ResponseWriter, r *http.Request, ring *logRing, shutdownCh <-chan struct{}) {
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

	source := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("source")))
	switch source {
	case "", logSourceAll:
		source = logSourceAll
	case logSourceNode, logSourceDevice, logSourcePanel:
	default:
		writeJSONError(w, http.StatusBadRequest, "invalid source parameter (want all, node, device, or panel)")
		return
	}

	follow := r.URL.Query().Get("follow")
	if follow == "1" || strings.EqualFold(follow, "true") {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		initial, ch, unsub := ring.SubscribeSource(n, source)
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
			case <-shutdownCh:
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

	lines := ring.SnapshotSource(n, source)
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
	st := node.Status(statusConfig())
	installed := st.Mode != "none" && st.Mode != "detached"
	ds.Installed = installed
	ds.UnitPath = st.UnitPath
	if installed {
		ds.Mode = st.Mode
	} else if rt.foreground {
		ds.Mode = "foreground"
	} else {
		ds.Mode = st.Mode
	}

	rt.webMu.Lock()
	ds.WebEnabled = rt.webEnabled
	ds.PAC = rt.pacURL()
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
		case len(res.Conflicts) > 0:
			ds.PACState = "conflict"
		case len(res.Applied) > 0:
			ds.PACState = "active"
		default:
			if _, ok, err := upLoadPACState(upPACStatePath()); err == nil && ok {
				ds.PACState = "active"
			}
		}
	}
	ds.Sessions = readLiveDialSessions(env.StateDir())
	return ds
}

const upPingTimeout = 15 * time.Second

type pingCall struct {
	done chan struct{}
	res  ping.PingResult
	err  error
}

type pingReq struct {
	Target string `json:"target"`
}

func isASCIIAlphaNum(c byte) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9')
}

func validPingTarget(target string) bool {
	if len(target) == 0 || len(target) > 128 {
		return false
	}
	if !isASCIIAlphaNum(target[0]) || !isASCIIAlphaNum(target[len(target)-1]) {
		return false
	}
	for i := 0; i < len(target); i++ {
		c := target[i]
		ok := isASCIIAlphaNum(c) || c == '-' || c == '_' || c == '.'
		if !ok {
			return false
		}
		if c == '.' && i > 0 && target[i-1] == '.' {
			return false
		}
	}
	return true
}

func runInProcessPing(ctx context.Context, relay, target string, logw io.Writer) (ping.PingResult, error) {
	if strings.TrimSpace(relay) == "" {
		relay = upDefaultRelay
	}
	sshCmd := strings.Fields(os.Getenv("TUNN_SSH"))
	if len(sshCmd) == 0 {
		sshCmd = []string{"ssh"}
	}
	return ping.Ping(ctx, ping.PingConfig{
		Relay:  relay,
		Target: target,
		Cache:  device.NewFileStore(env.CacheDir()),
		Count:  3,
		Log:    logw,
		Transport: cli.NewTransport(cli.TransportConfig{
			Relay:  relay,
			Target: target,
			Port:   "22",
			SSH:    sshCmd,
		}),
	})
}

func (rt *upRuntime) handlePing(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		rt.pingMu.Lock()
		results := make(map[string]ping.PingResult, len(rt.pingResults))
		maps.Copy(results, rt.pingResults)
		rt.pingMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(struct {
			Results map[string]ping.PingResult `json:"results"`
		}{Results: results})
		return

	case http.MethodPost:
		var req pingReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		target := normalizeDialTarget(req.Target)
		if !validPingTarget(target) {
			writeJSONError(w, http.StatusBadRequest, "invalid target")
			return
		}

		select {
		case <-rt.shutdownCh:
			writeJSONError(w, http.StatusServiceUnavailable, "shutting down")
			return
		default:
		}

		key := strings.ToLower(target)
		rt.pingMu.Lock()
		if rt.pingResults == nil {
			rt.pingResults = make(map[string]ping.PingResult)
		}
		if rt.pingInFlight == nil {
			rt.pingInFlight = make(map[string]*pingCall)
		}
		call := rt.pingInFlight[key]
		if call == nil {
			call = &pingCall{done: make(chan struct{})}
			rt.pingInFlight[key] = call
			relay := rt.relay
			logw := rt.logw
			shutdownCh := rt.shutdownCh
			rt.pingMu.Unlock()

			pingCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), upPingTimeout)
			if shutdownCh != nil {
				go func() {
					select {
					case <-shutdownCh:
						cancel()
					case <-pingCtx.Done():
					}
				}()
			}

			go func() {
				defer cancel()
				defer close(call.done)
				defer func() {
					rt.pingMu.Lock()
					if rt.pingInFlight[key] == call {
						delete(rt.pingInFlight, key)
					}
					rt.pingMu.Unlock()
				}()
				res, err := upPingRun(pingCtx, relay, target, logw)
				call.res = res
				call.err = err

				if err == nil {
					rt.pingMu.Lock()
					rt.pingResults[key] = res
					rt.pingMu.Unlock()
				}
			}()
		} else {
			rt.pingMu.Unlock()
		}

		select {
		case <-call.done:
		case <-r.Context().Done():
			writeJSONError(w, http.StatusRequestTimeout, "request cancelled")
			return
		}

		if call.err != nil {
			writeJSONError(w, http.StatusBadGateway, call.err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(call.res)
		return

	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
