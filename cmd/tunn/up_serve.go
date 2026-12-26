package main

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/device/ping"
	"tunn.sh/internal/env"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/httprewrite"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/internal/webproxy"
)

//go:embed all:webui/dist
var uiFS embed.FS

// excludeUpSelfProxy excludes the device runtime's own MixedServer listen
// address from ssh443 HTTP_PROXY/HTTPS_PROXY selection — both in-process and
// in child ssh / `tunn _ssh443` / `tunn dial` processes via
// ssh443.ExcludeProxyEnv — so tunn cannot self-proxy-loop when
// HTTP_PROXY/HTTPS_PROXY points at its own listener.
func excludeUpSelfProxy(addr string) func() {
	unreg := ssh443.ExcludeProxyAddr(addr)
	prev, hadPrev := os.LookupEnv(ssh443.ExcludeProxyEnv)
	trimmed := strings.TrimSpace(addr)
	if trimmed != "" {
		if strings.TrimSpace(prev) == "" {
			_ = os.Setenv(ssh443.ExcludeProxyEnv, trimmed)
		} else {
			_ = os.Setenv(ssh443.ExcludeProxyEnv, prev+","+trimmed)
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			unreg()
			if hadPrev {
				_ = os.Setenv(ssh443.ExcludeProxyEnv, prev)
			} else {
				_ = os.Unsetenv(ssh443.ExcludeProxyEnv)
			}
		})
	}
}

func setupUpExitServer(
	exitPort int,
	exitClient *exit.Client,
	proxyHandler *webproxy.Handler,
	deps daemonDeps,
	logWriter, stderr io.Writer,
) (*exit.MixedServer, net.Listener, error) {
	exitListenTarget := deps.ExitListenAddr(exitPort)
	exitSrv, err := deps.NewExitServer(exit.MixedConfig{
		Addr:   exitListenTarget,
		Client: exitClient,
		DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
			return proxyHandler.DialNode(ctx, node, int(port))
		},
		ShouldRewriteTunn: func(host string, port uint16) bool {
			return proxyHandler.ShouldRewriteHost(host, int(port))
		},
		OnTunnHTTPResponse: proxyHandler.RecordRecentOrigin,
		OnTunnHostRejected: proxyHandler.HandleHostRejection,
		FormatTunnHTTPError: func(node string, port uint16, err error) (int, string, string) {
			return proxyHandler.FormatDialError(node, int(port), err)
		},
		DirectHosts: exitdial.DirectHosts(),
		Log:         logWriter,
	})
	if err != nil {
		fmt.Fprintf(stderr, "tunn.sh: _daemon: exit proxy %s: %v\n", exitListenTarget, err)
		fmt.Fprintf(logWriter, "tunn up: exit proxy %s: %v\n", exitListenTarget, err)
		return nil, nil, err
	}
	exitLn, err := exitSrv.Listen()
	if err != nil {
		_ = exitSrv.Close()
		fmt.Fprintf(stderr, "tunn.sh: _daemon: exit proxy listen %s: %v\n", exitListenTarget, err)
		fmt.Fprintf(logWriter, "tunn up: exit proxy listen %s: %v\n", exitListenTarget, err)
		return nil, nil, err
	}
	return exitSrv, exitLn, nil
}

// ── LocalAPI & embedded UI runtime state ────────────────────────────────────

type rewritePrompt struct {
	ID        string `json:"id"`
	Origin    string `json:"origin"`
	URL       string `json:"url"`
	Status    int    `json:"status"`
	Snippet   string `json:"snippet,omitempty"`
	createdAt time.Time
}

type upRuntime struct {
	addr       string
	port       int
	exitAddr   string
	exitClient *exit.Client
	exitSrv    *exit.MixedServer
	relay      string
	foreground bool
	logPath    string
	ring       *logRing
	logw       io.Writer
	proxy      *webproxy.Handler
	shutdownCh chan struct{}
	deps       daemonDeps

	prefsMu      sync.Mutex
	persistPrefs func(func(*prefs.Prefs)) error

	webMu      sync.Mutex
	webEnabled bool
	pacResult  sysproxy.ApplyResult

	exitOpMu    sync.Mutex
	exitMu      sync.Mutex
	exitEnabled bool
	roomCache   *roomInfoCache

	promptMu sync.Mutex
	prompts  map[string]rewritePrompt

	pingMu       sync.Mutex
	pingResults  map[string]ping.PingResult
	pingInFlight map[string]*pingCall
}

func newUpRuntime(
	addr string,
	port int,
	exitClient *exit.Client,
	relay string,
	logPath string,
	foreground bool,
	ring *logRing,
	logw io.Writer,
	webEnabled bool,
	deps daemonDeps,
) *upRuntime {
	rt := &upRuntime{
		addr:         addr,
		port:         port,
		exitClient:   exitClient,
		relay:        relay,
		foreground:   foreground,
		logPath:      logPath,
		ring:         ring,
		logw:         logw,
		webEnabled:   webEnabled,
		deps:         deps,
		prompts:      make(map[string]rewritePrompt),
		pingResults:  make(map[string]ping.PingResult),
		pingInFlight: make(map[string]*pingCall),
		shutdownCh:   make(chan struct{}),
	}
	if rt.logPath == "" {
		rt.logPath = daemonLogFilePath()
	}
	return rt
}

func (rt *upRuntime) applyPACFn() func(string, string) (sysproxy.ApplyResult, error) {
	if rt.deps.ApplyPAC != nil {
		return rt.deps.ApplyPAC
	}
	return upApplyPAC
}

func (rt *upRuntime) restorePACFn() func(string) ([]string, []string, error) {
	if rt.deps.RestorePAC != nil {
		return rt.deps.RestorePAC
	}
	return upRestorePAC
}

func (rt *upRuntime) loadPACStateFn() func(string) (sysproxy.State, bool, error) {
	if rt.deps.LoadPACState != nil {
		return rt.deps.LoadPACState
	}
	return upLoadPACState
}

func (rt *upRuntime) pingRunFn() func(context.Context, string, string, io.Writer) (ping.PingResult, error) {
	if rt.deps.PingRun != nil {
		return rt.deps.PingRun
	}
	return upPingRun
}

func (rt *upRuntime) localNodeName() string {
	if rt.deps.LocalNodeName != nil {
		return strings.ToLower(strings.TrimSpace(rt.deps.LocalNodeName()))
	}
	return localNodeName()
}

func (rt *upRuntime) updatePrefs(mutate func(*prefs.Prefs)) error {
	if rt.persistPrefs != nil {
		return rt.persistPrefs(mutate)
	}
	rt.prefsMu.Lock()
	defer rt.prefsMu.Unlock()
	_, err := prefs.Update(env.DataDir(), func(p *prefs.Prefs) error {
		mutate(p)
		return nil
	})
	return err
}

func (rt *upRuntime) applyInitialPAC() {
	rt.webMu.Lock()
	res, aerr := rt.applyPACFn()(rt.pacURL(), upPACStatePath())
	if aerr != nil {
		fmt.Fprintf(rt.logw, "tunn up: tunn web PAC apply failed: %v\n", aerr)
	} else {
		rt.pacResult = res
	}
	rt.webMu.Unlock()
}

func (rt *upRuntime) pacURL() string {
	return "http://" + rt.addr + webproxy.PACPath
}

func (rt *upRuntime) panelURL() string {
	return "http://" + rt.addr + "/"
}

func validTunnHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(u.Scheme, "http") || u.User != nil || u.Host == "" {
		return false
	}
	return httprewrite.NormalizeOrigin(u.Host) != ""
}

func (rt *upRuntime) recordRewritePrompt(hr webproxy.HostRejection) string {
	normOrigin := httprewrite.NormalizeOrigin(hr.Origin)
	if normOrigin == "" || !validTunnHTTPURL(hr.URL) {
		return ""
	}
	var rawID [16]byte
	if _, err := rand.Read(rawID[:]); err != nil {
		return ""
	}
	id := hex.EncodeToString(rawID[:])
	now := time.Now()

	rt.promptMu.Lock()
	defer rt.promptMu.Unlock()
	if rt.prompts == nil {
		rt.prompts = make(map[string]rewritePrompt)
	}
	// Prune expired entries.
	for k, p := range rt.prompts {
		if now.Sub(p.createdAt) > rewritePromptTTL {
			delete(rt.prompts, k)
		}
	}
	// Evict oldest if at capacity.
	for len(rt.prompts) >= maxRewritePrompts {
		var oldestKey string
		var oldestTime time.Time
		for k, p := range rt.prompts {
			if oldestKey == "" || p.createdAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = p.createdAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(rt.prompts, oldestKey)
	}
	rt.prompts[id] = rewritePrompt{
		ID:        id,
		Origin:    normOrigin,
		URL:       hr.URL,
		Status:    hr.Status,
		Snippet:   hr.Snippet,
		createdAt: now,
	}
	return rt.panelURL() + "?rewrite_prompt=" + id
}
