package node

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/muxer"
)

const (
	chatDiscoveryFilename = "chat.json"
	chatServiceName       = "tunn-sh-chat"
	chatInfoMaxBytes      = 64 * 1024
	chatHealthMaxBytes    = 8 * 1024
	chatProbeTimeout      = 250 * time.Millisecond
	chatProbePositiveTTL  = 20 * time.Second
	chatProbeNegativeTTL  = 5 * time.Second
)

type chatDiscoveryFile struct {
	Service   string `json:"service"`
	PID       int    `json:"pid"`
	Port      int    `json:"port"`
	Host      string `json:"host"`
	StartedAt string `json:"started_at"`
}

type chatHealthResponse struct {
	OK      bool   `json:"ok"`
	Service string `json:"service"`
	PID     int    `json:"pid"`
}

type chatFileMeta struct {
	path        string
	modTimeSec  int64
	modTimeNSec int32
	size        int64
}

type chatProbeKey struct {
	meta      chatFileMeta
	pid       int
	port      int
	probeHost string
}

type chatProbeCache struct {
	key       chatProbeKey
	ok        bool
	expiresAt time.Time
}

type chatProbeCall struct {
	key       chatProbeKey
	gen       uint64
	done      chan struct{}
	ok        bool
	waiters   int
	finished  bool
	abandoned bool
	cancel    context.CancelFunc
}

var defaultChatHTTPClient = newChatHTTPClient()

func newChatHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           (&net.Dialer{Timeout: chatProbeTimeout}).DialContext,
			ForceAttemptHTTP2:     false,
			DisableKeepAlives:     true,
			ResponseHeaderTimeout: chatProbeTimeout,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// chatDiscovery discovers a locally running tunn-sh-chat instance from
// $TUNN_STATE/chat.json using stat-first metadata caching, PID liveness checks,
// and cached deduplicated loopback health probes.
type chatDiscovery struct {
	stateDir    func() string
	readFile    func(string) ([]byte, error)
	pidAlive    func(int) bool
	httpClient  *http.Client
	now         func() time.Time
	probeTime   time.Duration
	positiveTTL time.Duration
	negativeTTL time.Duration

	mu        sync.Mutex
	fileValid bool
	fileMeta  chatFileMeta
	fileInfo  chatDiscoveryFile
	probeHost string
	hasProbe  bool
	probe     chatProbeCache
	inflight  *chatProbeCall
	probeGen  uint64
}

func newChatDiscovery() *chatDiscovery {
	return &chatDiscovery{
		stateDir:    env.StateDir,
		readFile:    os.ReadFile,
		pidAlive:    PIDAlive,
		httpClient:  defaultChatHTTPClient,
		now:         time.Now,
		probeTime:   chatProbeTimeout,
		positiveTTL: chatProbePositiveTTL,
		negativeTTL: chatProbeNegativeTTL,
	}
}

var (
	chatDiscoveryMu      sync.RWMutex
	defaultChatDiscovery = newChatDiscovery()
)

func discoverChatPort(ctx context.Context) int {
	chatDiscoveryMu.RLock()
	d := defaultChatDiscovery
	chatDiscoveryMu.RUnlock()
	if d == nil {
		return 0
	}
	return d.discover(ctx)
}

func (d *chatDiscovery) stateDirFn() func() string {
	if d.stateDir != nil {
		return d.stateDir
	}
	return env.StateDir
}

func (d *chatDiscovery) readFileFn() func(string) ([]byte, error) {
	if d.readFile != nil {
		return d.readFile
	}
	return os.ReadFile
}

func (d *chatDiscovery) pidAliveFn() func(int) bool {
	if d.pidAlive != nil {
		return d.pidAlive
	}
	return PIDAlive
}

func (d *chatDiscovery) httpClientVal() *http.Client {
	if d.httpClient != nil {
		return d.httpClient
	}
	return defaultChatHTTPClient
}

func (d *chatDiscovery) nowFn() func() time.Time {
	if d.now != nil {
		return d.now
	}
	return time.Now
}

func (d *chatDiscovery) probeTimeoutVal() time.Duration {
	if d.probeTime > 0 {
		return d.probeTime
	}
	return chatProbeTimeout
}

func (d *chatDiscovery) positiveTTLVal() time.Duration {
	if d.positiveTTL > 0 {
		return d.positiveTTL
	}
	return chatProbePositiveTTL
}

func (d *chatDiscovery) negativeTTLVal() time.Duration {
	if d.negativeTTL > 0 {
		return d.negativeTTL
	}
	return chatProbeNegativeTTL
}

func (d *chatDiscovery) clearCache() {
	d.mu.Lock()
	d.fileValid = false
	d.fileMeta = chatFileMeta{}
	d.fileInfo = chatDiscoveryFile{}
	d.probeHost = ""
	d.hasProbe = false
	d.probe = chatProbeCache{}
	d.inflight = nil
	d.probeGen++
	d.mu.Unlock()
}

func (d *chatDiscovery) clearProbeCache() {
	d.mu.Lock()
	d.hasProbe = false
	d.probe = chatProbeCache{}
	d.inflight = nil
	d.probeGen++
	d.mu.Unlock()
}

// discover returns the verified local tunn-sh-chat port, or 0 when chat.json
// is absent, malformed, stale, or fails the loopback /api/health?quick=1 check.
func (d *chatDiscovery) discover(ctx context.Context) int {
	if d == nil {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dir := strings.TrimSpace(d.stateDirFn()())
	if dir == "" {
		d.clearCache()
		return 0
	}
	path := filepath.Join(dir, chatDiscoveryFilename)
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 || fi.Size() > chatInfoMaxBytes {
		d.clearCache()
		return 0
	}
	mod := fi.ModTime()
	meta := chatFileMeta{
		path:        path,
		modTimeSec:  mod.Unix(),
		modTimeNSec: int32(mod.Nanosecond()),
		size:        fi.Size(),
	}

	info, probeHost, ok := d.loadCachedOrRead(meta)
	if !ok {
		return 0
	}

	// Check PID liveness on every lookup; immediately invalidate any cached
	// probe if the process is no longer alive.
	if !d.pidAliveFn()(info.PID) {
		d.clearProbeCache()
		return 0
	}

	key := chatProbeKey{
		meta:      meta,
		pid:       info.PID,
		port:      info.Port,
		probeHost: probeHost,
	}
	return d.checkOrProbe(ctx, key)
}

func (d *chatDiscovery) loadCachedOrRead(meta chatFileMeta) (chatDiscoveryFile, string, bool) {
	d.mu.Lock()
	if d.fileValid && d.fileMeta == meta {
		info := d.fileInfo
		host := d.probeHost
		d.mu.Unlock()
		return info, host, true
	}
	d.mu.Unlock()

	raw, err := d.readFileFn()(meta.path)
	if err != nil || len(raw) == 0 || int64(len(raw)) > chatInfoMaxBytes {
		d.clearCache()
		return chatDiscoveryFile{}, "", false
	}

	var info chatDiscoveryFile
	if err := json.Unmarshal(raw, &info); err != nil {
		d.clearCache()
		return chatDiscoveryFile{}, "", false
	}
	probeHost, ok := validateChatDiscoveryFile(info)
	if !ok {
		d.clearCache()
		return chatDiscoveryFile{}, "", false
	}

	d.mu.Lock()
	d.fileValid = true
	d.fileMeta = meta
	d.fileInfo = info
	d.probeHost = probeHost
	if d.hasProbe && d.probe.key.meta != meta {
		d.hasProbe = false
		d.probe = chatProbeCache{}
	}
	d.mu.Unlock()
	return info, probeHost, true
}

func validateChatDiscoveryFile(info chatDiscoveryFile) (probeHost string, ok bool) {
	if info.Service != chatServiceName {
		return "", false
	}
	if info.PID <= 0 {
		return "", false
	}
	if info.Port < 1 || info.Port > 65535 {
		return "", false
	}
	return chatProbeHost(info.Host)
}

func chatProbeHost(rawHost string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(rawHost)) {
	case "", "127.0.0.1", "localhost", "0.0.0.0":
		return "127.0.0.1", true
	case "::1", "::":
		return "[::1]", true
	default:
		return "", false
	}
}

func (d *chatDiscovery) checkOrProbe(ctx context.Context, key chatProbeKey) int {
	now := d.nowFn()()

	d.mu.Lock()
	if d.hasProbe && d.probe.key == key && now.Before(d.probe.expiresAt) {
		ok := d.probe.ok
		d.mu.Unlock()
		if ok {
			return key.port
		}
		return 0
	}
	if ctx.Err() != nil {
		d.mu.Unlock()
		return 0
	}
	var call *chatProbeCall
	if d.inflight != nil && d.inflight.key == key {
		call = d.inflight
		call.waiters++
	} else {
		probeCtx, cancel := context.WithTimeout(context.Background(), d.probeTimeoutVal())
		call = &chatProbeCall{
			key:     key,
			gen:     d.probeGen,
			done:    make(chan struct{}),
			waiters: 1,
			cancel:  cancel,
		}
		d.inflight = call
		go d.runProbe(probeCtx, call)
	}
	d.mu.Unlock()

	select {
	case <-call.done:
		if call.ok {
			return key.port
		}
		return 0
	case <-ctx.Done():
		d.mu.Lock()
		call.waiters--
		if call.waiters == 0 && !call.finished {
			call.abandoned = true
			if d.inflight == call {
				d.inflight = nil
			}
			call.cancel()
		}
		d.mu.Unlock()
		return 0
	}
}

func (d *chatDiscovery) runProbe(probeCtx context.Context, call *chatProbeCall) {
	defer call.cancel()
	ok := d.probeHealth(probeCtx, call.key)

	d.mu.Lock()
	call.ok = ok
	call.finished = true
	if !call.abandoned && d.probeGen == call.gen && d.fileValid && d.fileMeta == call.key.meta {
		ttl := d.negativeTTLVal()
		if ok {
			ttl = d.positiveTTLVal()
		}
		d.probe = chatProbeCache{
			key:       call.key,
			ok:        ok,
			expiresAt: d.nowFn()().Add(ttl),
		}
		d.hasProbe = true
	}
	if d.inflight == call {
		d.inflight = nil
	}
	close(call.done)
	d.mu.Unlock()
}

func (d *chatDiscovery) probeHealth(ctx context.Context, key chatProbeKey) bool {
	url := fmt.Sprintf("http://%s:%d/api/health?quick=1", key.probeHost, key.port)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Accept", "application/json")
	resp, err := d.httpClientVal().Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, chatHealthMaxBytes))
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, chatHealthMaxBytes+1))
	if err != nil || len(body) == 0 || len(body) > chatHealthMaxBytes {
		return false
	}
	var health chatHealthResponse
	if err := json.Unmarshal(body, &health); err != nil {
		return false
	}
	if !health.OK || health.Service != chatServiceName {
		return false
	}
	if health.PID != 0 && health.PID != key.pid {
		return false
	}
	return true
}

// chatSupportedAgents lists coding-agent executable/package names supported by
// tunn-sh-chat.
var chatSupportedAgents = map[string]bool{
	"claude":          true,
	"claude-code":     true,
	"claudecode":      true,
	"codex":           true,
	"codex-cli":       true,
	"agy":             true,
	"antigravity":     true,
	"opencode":        true,
	"open-code":       true,
	"pi":              true,
	"pi-coding-agent": true,
	"gemini":          true,
	"cursor":          true,
	"cursor-agent":    true,
	"copilot":         true,
	"grok":            true,
	"devin":           true,
	"hermes":          true,
	"kimi":            true,
	"omp":             true,
	"omo":             true,
	"muse":            true,
	"gjc":             true,
	"dsh":             true,
}

// tabSupportsChat reports whether tab is currently running a coding agent
// supported by tunn-sh-chat. Plain shells and non-agent tools return false.
func tabSupportsChat(tab Tab) bool {
	if strings.TrimSpace(tab.App) != "" {
		return true
	}
	if tab.Status != nil {
		return true
	}
	return foregroundSupportsChat(tab.Foreground)
}

func foregroundSupportsChat(fg *muxer.ForegroundProcess) bool {
	if fg == nil {
		return false
	}
	if matchesChatAgentToken(fg.Name) {
		return true
	}
	if len(fg.Argv) == 0 {
		return false
	}
	if matchesChatAgentToken(fg.Argv[0]) {
		return true
	}
	wrapper := chatRuntimeWrapper(fg.Argv[0])
	if wrapper == "" {
		wrapper = chatRuntimeWrapper(fg.Name)
	}
	if wrapper == "" {
		return false
	}
	return matchWrapperArgs(wrapper, fg.Argv[1:])
}

func crossBase(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "-")
	s = strings.TrimRight(s, `/\`)
	if i := strings.LastIndexAny(s, `/\`); i >= 0 {
		s = s[i+1:]
	}
	return strings.TrimPrefix(s, "-")
}

func stripChatSuffixes(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	for _, suf := range []string{".exe", ".cmd", ".js", ".mjs", ".cjs"} {
		if strings.HasSuffix(s, suf) {
			return strings.TrimSuffix(s, suf)
		}
	}
	return s
}

func matchesChatAgentToken(raw string) bool {
	return chatSupportedAgents[stripChatSuffixes(crossBase(raw))]
}

func matchesChatWrapperArg(raw string, allowPySuffix bool) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	for _, pref := range []string{"npm:", "jsr:"} {
		if strings.HasPrefix(lower, pref) {
			s = s[len(pref):]
			break
		}
	}
	// Strip package version specifiers such as pkg@latest or @scope/pkg@1.2.3
	// without touching a leading @scope prefix.
	lastSep := strings.LastIndexAny(s, `/\`)
	if at := strings.LastIndexByte(s, '@'); at > 0 && at > lastSep+1 {
		s = s[:at]
	}

	base := stripChatSuffixes(crossBase(s))
	if chatSupportedAgents[base] {
		return true
	}
	if allowPySuffix && strings.HasSuffix(base, ".py") {
		if chatSupportedAgents[strings.TrimSuffix(base, ".py")] {
			return true
		}
	}
	if pkg := nodeModulesPackageName(s); pkg != "" && chatSupportedAgents[pkg] {
		return true
	}
	return false
}

// nodeModulesPackageName extracts the npm package name from a script path
// inside node_modules (e.g., ".../node_modules/@anthropic-ai/claude-code/cli.js"
// -> "claude-code", ".../node_modules/opencode/dist/index.js" -> "opencode").
func nodeModulesPackageName(p string) string {
	norm := strings.ToLower(strings.ReplaceAll(p, `\`, "/"))
	const marker = "/node_modules/"
	var rest string
	if idx := strings.LastIndex(norm, marker); idx >= 0 {
		rest = norm[idx+len(marker):]
	} else if strings.HasPrefix(norm, "node_modules/") {
		rest = norm[len("node_modules/"):]
	} else {
		return ""
	}
	parts := strings.Split(rest, "/")
	if len(parts) == 0 || parts[0] == "" {
		return ""
	}
	if strings.HasPrefix(parts[0], "@") {
		if len(parts) >= 2 && parts[1] != "" {
			return parts[1]
		}
		return ""
	}
	return parts[0]
}

func chatRuntimeWrapper(raw string) string {
	base := stripChatSuffixes(crossBase(raw))
	switch base {
	case "node", "nodejs":
		return "node"
	case "bun":
		return "bun"
	case "npx":
		return "npx"
	case "bunx":
		return "bunx"
	case "deno":
		return "deno"
	case "python", "python3":
		return "python"
	case "uv":
		return "uv"
	case "uvx":
		return "uvx"
	}
	if strings.HasPrefix(base, "python3.") {
		rest := base[len("python3."):]
		if len(rest) > 0 && isAllDigits(rest) {
			return "python"
		}
	}
	return ""
}

func isAllDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func matchWrapperArgs(wrapper string, args []string) bool {
	switch wrapper {
	case "node":
		return matchNodeArgs(args)
	case "bun":
		return matchBunArgs(args)
	case "npx", "bunx":
		return matchNPXArgs(args)
	case "deno":
		return matchDenoArgs(args)
	case "python":
		return matchPythonArgs(args)
	case "uvx":
		return matchUVExecArgs(args)
	case "uv":
		return matchUVArgs(args)
	default:
		return false
	}
}

func nodeFlagTakesValue(flag string) bool {
	switch flag {
	case "-r", "--require", "--import", "-C", "--conditions",
		"--loader", "--experimental-loader", "--env-file", "--env-file-if-exists",
		"--input-type", "--title", "--redirect-warnings", "--diagnostic-dir":
		return true
	default:
		return false
	}
}

func matchNodeArgs(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := strings.TrimSpace(args[i])
		if a == "" {
			continue
		}
		if a == "--" {
			return i+1 < len(args) && matchesChatWrapperArg(args[i+1], false)
		}
		if a == "-e" || a == "--eval" || a == "-p" || a == "--print" {
			return false
		}
		if nodeFlagTakesValue(a) {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return matchesChatWrapperArg(a, false)
	}
	return false
}

func bunFlagTakesValue(flag string) bool {
	switch flag {
	case "--cwd", "-c", "--config", "--env-file", "-r", "--preload",
		"--conditions", "--define", "--port", "--tsconfig-override":
		return true
	default:
		return false
	}
}

func matchBunArgs(args []string) bool {
	i := 0
	for i < len(args) {
		a := strings.TrimSpace(args[i])
		if a == "" {
			i++
			continue
		}
		if a == "run" || a == "x" {
			i++
			break
		}
		if a == "--" {
			return i+1 < len(args) && matchesChatWrapperArg(args[i+1], false)
		}
		if a == "-e" || a == "--eval" || a == "-p" || a == "--print" {
			return false
		}
		if bunFlagTakesValue(a) {
			i += 2
			continue
		}
		if strings.HasPrefix(a, "-") {
			i++
			continue
		}
		return matchesChatWrapperArg(a, false)
	}
	for ; i < len(args); i++ {
		a := strings.TrimSpace(args[i])
		if a == "" {
			continue
		}
		if a == "--" {
			return i+1 < len(args) && matchesChatWrapperArg(args[i+1], false)
		}
		if bunFlagTakesValue(a) {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return matchesChatWrapperArg(a, false)
	}
	return false
}

func matchNPXArgs(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := strings.TrimSpace(args[i])
		if a == "" {
			continue
		}
		if a == "--" {
			return i+1 < len(args) && matchesChatWrapperArg(args[i+1], false)
		}
		if a == "-c" || a == "--call" {
			return false
		}
		if a == "-p" || a == "--package" {
			if i+1 < len(args) && matchesChatWrapperArg(args[i+1], false) {
				return true
			}
			i++
			continue
		}
		if strings.HasPrefix(a, "--package=") {
			if matchesChatWrapperArg(strings.TrimPrefix(a, "--package="), false) {
				return true
			}
			continue
		}
		if a == "--userconfig" || a == "--cache" || a == "--cwd" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return matchesChatWrapperArg(a, false)
	}
	return false
}

func denoFlagTakesValue(flag string) bool {
	switch flag {
	case "-c", "--config", "--import-map", "--env-file", "--lock",
		"--location", "--seed", "--v8-flags", "--cert":
		return true
	default:
		return false
	}
}

func matchDenoArgs(args []string) bool {
	i := 0
	for i < len(args) {
		a := strings.TrimSpace(args[i])
		if a == "" {
			i++
			continue
		}
		if a == "run" || a == "x" {
			i++
			break
		}
		if denoFlagTakesValue(a) {
			i += 2
			continue
		}
		if strings.HasPrefix(a, "-") {
			i++
			continue
		}
		return matchesChatWrapperArg(a, false)
	}
	for ; i < len(args); i++ {
		a := strings.TrimSpace(args[i])
		if a == "" {
			continue
		}
		if a == "--" {
			return i+1 < len(args) && matchesChatWrapperArg(args[i+1], false)
		}
		if denoFlagTakesValue(a) {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return matchesChatWrapperArg(a, false)
	}
	return false
}

func matchPythonArgs(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := strings.TrimSpace(args[i])
		if a == "" {
			continue
		}
		if a == "-" || a == "-c" {
			return false
		}
		if a == "-m" {
			if i+1 >= len(args) {
				return false
			}
			root, _, _ := strings.Cut(strings.TrimSpace(args[i+1]), ".")
			return matchesChatAgentToken(root)
		}
		if strings.HasPrefix(a, "-m") && len(a) > 2 {
			root, _, _ := strings.Cut(a[2:], ".")
			return matchesChatAgentToken(root)
		}
		if a == "-W" || a == "-X" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return matchesChatWrapperArg(a, true)
	}
	return false
}

func uvFlagTakesValue(flag string) bool {
	switch flag {
	case "--from", "--with", "-w", "--with-editable", "--with-requirements",
		"-p", "--python", "--directory", "--project", "--index-url",
		"--extra-index-url", "--default-index", "--index", "--cache-dir",
		"--config-file", "--env-file":
		return true
	default:
		return false
	}
}

func matchUVArgs(args []string) bool {
	i := 0
	for i < len(args) {
		a := strings.TrimSpace(args[i])
		if a == "" {
			i++
			continue
		}
		if uvFlagTakesValue(a) {
			i += 2
			continue
		}
		if strings.HasPrefix(a, "-") {
			i++
			continue
		}
		switch a {
		case "run":
			return matchUVExecArgs(args[i+1:])
		case "tool":
			j := i + 1
			for j < len(args) {
				sub := strings.TrimSpace(args[j])
				if sub == "" {
					j++
					continue
				}
				if uvFlagTakesValue(sub) {
					j += 2
					continue
				}
				if strings.HasPrefix(sub, "-") {
					j++
					continue
				}
				if sub == "run" {
					return matchUVExecArgs(args[j+1:])
				}
				return false
			}
			return false
		default:
			return false
		}
	}
	return false
}

func matchUVExecArgs(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := strings.TrimSpace(args[i])
		if a == "" {
			continue
		}
		if a == "--" {
			return i+1 < len(args) && matchUVTarget(args[i+1], args[i+2:])
		}
		if a == "--script" {
			return i+1 < len(args) && matchesChatWrapperArg(args[i+1], true)
		}
		if strings.HasPrefix(a, "--script=") {
			return matchesChatWrapperArg(strings.TrimPrefix(a, "--script="), true)
		}
		if uvFlagTakesValue(a) {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return matchUVTarget(a, args[i+1:])
	}
	return false
}

func matchUVTarget(target string, rest []string) bool {
	if matchesChatWrapperArg(target, true) {
		return true
	}
	if sub := chatRuntimeWrapper(target); sub != "" && sub != "uv" && sub != "uvx" {
		return matchWrapperArgs(sub, rest)
	}
	return false
}
