package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/env"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/ssh443/sshresolve"
	"tunn.sh/internal/winconsole"
	"tunn.sh/pkg/ext"
)

const (
	usageExt        = "tunn extension <install|upgrade|list|enable|disable|remove|run> [args...]"
	usageExtInstall = "tunn extension install [--relay <host[:port]>] <name>[@version]"
	usageExtUpgrade = "tunn extension upgrade [--relay <host[:port]>] [<name>[@version]]"
	usageExtList    = "tunn extension list [--json]"
	usageExtEnable  = "tunn extension enable <name>"
	usageExtDisable = "tunn extension disable <name>"
	usageExtRemove  = "tunn extension remove <name>"
	usageExtRun     = "tunn extension run <name> [args...]"
	usageUpgrade    = "tunn upgrade [--relay <host[:port]>] [version]"

	defaultOfficialReleaseBaseURL = "https://github.com/wsxiaoys/tunn.sh/releases/download/prod"
)

// relaySyncInfo is the decoded response from `ssh <relay> sync <os>/<arch>`.
type relaySyncInfo struct {
	Build           string                     `json:"build"`
	DownloadURL     string                     `json:"download_url,omitempty"`
	DownloadBaseURL string                     `json:"download_base_url,omitempty"`
	Extensions      map[string]relaySyncExtRef `json:"extensions,omitempty"`
	Room            string                     `json:"room,omitempty"`
}

type relaySyncExtRef struct {
	Build       string `json:"build"`
	DownloadURL string `json:"download_url,omitempty"`
	Version     string `json:"version,omitempty"`
}

// extSetupShellResult is the JSON contract emitted by `<ext> setup --shell <cmd>`.
type extSetupShellResult struct {
	Claimed bool   `json:"claimed"`
	Muxer   string `json:"muxer,omitempty"`
	Shell   string `json:"shell,omitempty"`
}

// parseExtSpec parses "<name>" or "<name>@<version>" (SemVer-ready syntax).
func parseExtSpec(raw string) (name, version string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", errors.New("extension name is required")
	}
	if n, v, hasAt := strings.Cut(s, "@"); hasAt {
		if !ext.ValidName(n) {
			return "", "", fmt.Errorf("invalid extension name %q (must match [a-z0-9][a-z0-9-]{0,31})", n)
		}
		if err := validateVersionSpec(v); err != nil {
			return "", "", err
		}
		return n, v, nil
	}
	if !ext.ValidName(s) {
		return "", "", fmt.Errorf("invalid extension name %q (must match [a-z0-9][a-z0-9-]{0,31})", s)
	}
	return s, "", nil
}

func validateVersionSpec(v string) error {
	if v == "" || len(v) > 64 {
		return fmt.Errorf("invalid version %q", v)
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '.' || c == '-' || c == '_' || c == '+'
		if !ok || (i == 0 && (c == '.' || c == '-')) {
			return fmt.Errorf("invalid version %q", v)
		}
	}
	if strings.Contains(v, "..") {
		return fmt.Errorf("invalid version %q", v)
	}
	return nil
}

func extBinaryPath(cacheDir, name string) string {
	return filepath.Join(cacheDir, selfupdate.ExtBinaryNameFor(name, appDeps.effectiveGOOS()))
}

func extBinaryExists(cacheDir, name string) bool {
	if cacheDir == "" || !ext.ValidName(name) {
		return false
	}
	fi, err := os.Stat(extBinaryPath(cacheDir, name))
	return err == nil && !fi.IsDir()
}

func currentPlatform() string {
	goos := appDeps.effectiveGOOS()
	return goos + "/" + runtime.GOARCH
}

// runExt dispatches `tunn extension <subcommand> ...`.
func runExt(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		extUsageTo(stderr)
		return exitUsage
	}
	switch args[0] {
	case "help", "-h", "--help":
		extUsageTo(stdout)
		return 0
	case "install":
		return runExtInstall(args[1:], stdout, stderr)
	case "upgrade":
		return runExtUpgrade(args[1:], stdout, stderr)
	case "list", "ls":
		return runExtList(args[1:], stdout, stderr)
	case "enable":
		return runExtEnable(args[1:], stderr)
	case "disable":
		return runExtDisable(args[1:], stderr)
	case "remove", "rm", "uninstall":
		return runExtRemove(args[1:], stderr)
	case "run":
		return runExtRun(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "tunn.sh: extension: unknown subcommand %q\n", args[0])
		extUsageTo(stderr)
		return exitUsage
	}
}

func extUsageTo(w io.Writer) {
	fmt.Fprintln(w, "usage:")
	for _, line := range []string{
		usageExtInstall,
		usageExtUpgrade,
		usageExtList,
		usageExtEnable,
		usageExtDisable,
		usageExtRemove,
		usageExtRun,
	} {
		fmt.Fprintln(w, "  "+line)
	}
}

func effectiveRelayFromPrefs(flagVal string, flagSet bool) string {
	if flagSet && strings.TrimSpace(flagVal) != "" {
		return strings.TrimSpace(flagVal)
	}
	p, _ := prefs.Load(env.DataDir())
	return p.EffectiveRelay()
}

func defaultSyncRelay(ctx context.Context, relay, platform string) (relaySyncInfo, error) {
	dataDir := env.DataDir()
	sshCmd := strings.Fields(os.Getenv("TUNN_SSH"))
	if len(sshCmd) == 0 {
		sshCmd = []string{"ssh"}
	}
	dialOpts := sshresolve.RelayDialOptions{
		Relay:      relay,
		User:       "tunn",
		SSH:        sshCmd,
		ConfigHost: sshresolve.DefaultTargetProbeHost,
		DataDir:    dataDir,
	}
	if signer := loadNodeHostSigner(dataDir); signer != nil {
		dialOpts.Signers = []ssh.Signer{signer}
	}
	out, err := sshresolve.RunRelayCommandWithDial(ctx, dialOpts, "sync "+platform, nil, nil)
	if err != nil {
		// Retry with default user SSH identities if host_ed25519 wasn't enrolled.
		if len(dialOpts.Signers) > 0 {
			dialOpts.Signers = nil
			out, err = sshresolve.RunRelayCommandWithDial(ctx, dialOpts, "sync "+platform, nil, nil)
		}
		if err != nil {
			return relaySyncInfo{}, err
		}
	}
	var info relaySyncInfo
	if err := json.Unmarshal(out, &info); err != nil {
		return relaySyncInfo{}, fmt.Errorf("parse relay sync response: %w", err)
	}
	return info, nil
}

func defaultOpenRelayDownloadStream(ctx context.Context, relay, cmd string) (io.ReadCloser, error) {
	dataDir := env.DataDir()
	sshCmd := strings.Fields(os.Getenv("TUNN_SSH"))
	if len(sshCmd) == 0 {
		sshCmd = []string{"ssh"}
	}
	dialOpts := sshresolve.RelayDialOptions{
		Relay:      relay,
		User:       "tunn",
		SSH:        sshCmd,
		ConfigHost: sshresolve.DefaultTargetProbeHost,
		DataDir:    dataDir,
	}
	if signer := loadNodeHostSigner(dataDir); signer != nil {
		dialOpts.Signers = []ssh.Signer{signer}
	}
	rc, err := sshresolve.OpenRelayCommandStreamWithDial(ctx, dialOpts, cmd, nil)
	if err != nil && len(dialOpts.Signers) > 0 {
		dialOpts.Signers = nil
		rc, err = sshresolve.OpenRelayCommandStreamWithDial(ctx, dialOpts, cmd, nil)
	}
	return rc, err
}

func loadNodeHostSigner(dataDir string) ssh.Signer {
	if dataDir == "" {
		return nil
	}
	keyPath := filepath.Join(dataDir, "host_ed25519")
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return nil
	}
	signer, err := ssh.ParsePrivateKey(raw)
	if err != nil {
		return nil
	}
	return signer
}

func releaseBaseWithVersion(baseURL, version string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" || version == "" {
		return base
	}
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	trimmed := strings.TrimRight(u.Path, "/")
	idx := strings.LastIndex(trimmed, "/")
	if idx < 0 {
		return base
	}
	u.Path = trimmed[:idx+1] + version
	u.RawPath = ""
	return u.String()
}

func baseDirFromAssetURL(assetURL string) string {
	u, err := url.Parse(strings.TrimSpace(assetURL))
	if err != nil || u.Host == "" {
		return ""
	}
	idx := strings.LastIndex(u.Path, "/")
	if idx <= 0 {
		return ""
	}
	u.Path = u.Path[:idx]
	u.RawPath = ""
	return u.String()
}

type resolvedExtArtifact struct {
	URL     string
	WantSHA string
	Version string
	UseSSH  bool
}

func resolveExtArtifact(ctx context.Context, relay, name, version, platform string) (resolvedExtArtifact, error) {
	syncFn := appDeps.SyncRelay
	if syncFn == nil {
		syncFn = defaultSyncRelay
	}
	var syncInfo relaySyncInfo
	syncInfo, syncErr := syncFn(ctx, relay, platform)

	baseURL := strings.TrimRight(strings.TrimSpace(syncInfo.DownloadBaseURL), "/")
	if baseURL == "" && syncInfo.DownloadURL != "" {
		baseURL = baseDirFromAssetURL(syncInfo.DownloadURL)
	}
	// Official default fallback when sync is unavailable (e.g. before enrollment)
	// and targeting default relay with pinned official release prefix.
	if baseURL == "" && syncErr != nil && strings.EqualFold(strings.TrimSpace(relay), prefs.DefaultRelay) && selfupdate.AllowedURLPrefix != "" {
		baseURL = defaultOfficialReleaseBaseURL
	}

	if baseURL != "" {
		if version != "" {
			baseURL = releaseBaseWithVersion(baseURL, version)
		}
		manifestURL, err := selfupdate.ManifestURLForBase(baseURL)
		if err != nil {
			return resolvedExtArtifact{}, err
		}
		m, mErr := selfupdate.FetchManifest(ctx, manifestURL, appDeps.ExtHTTPClient, nil)
		if mErr == nil {
			if plats, ok := m.Extensions[name]; ok {
				if sum, ok := plats[platform]; ok && sum != "" {
					fn, ok := selfupdate.ExtArtifactFilename(name, platform)
					if !ok {
						return resolvedExtArtifact{}, fmt.Errorf("unsupported extension %q platform %s", name, platform)
					}
					return resolvedExtArtifact{
						URL:     baseURL + "/" + fn,
						WantSHA: sum,
					}, nil
				}
			}
			return resolvedExtArtifact{}, fmt.Errorf("extension %q is not available for %s in %s", name, platform, manifestURL)
		}
		// Fallback to sync-provided extension entry if manifest.json wasn't
		// published yet (e.g. custom mirror without manifest verification).
		if version == "" {
			if ref, ok := syncInfo.Extensions[name]; ok && ref.DownloadURL != "" && ref.Build != "" {
				return resolvedExtArtifact{
					URL:     ref.DownloadURL,
					WantSHA: ref.Build,
					Version: ref.Version,
				}, nil
			}
		}
		return resolvedExtArtifact{}, fmt.Errorf("fetch manifest %s: %w", manifestURL, mErr)
	}

	// SSH download fallback (self-hosted / e2e relays with DownloadBaseURL == "").
	if version != "" {
		return resolvedExtArtifact{}, fmt.Errorf("pinned version %q requires an HTTPS release base URL", version)
	}
	if syncErr == nil {
		if ref, ok := syncInfo.Extensions[name]; ok && ref.Build != "" {
			return resolvedExtArtifact{
				WantSHA: ref.Build,
				Version: ref.Version,
				UseSSH:  true,
			}, nil
		}
		if len(syncInfo.Extensions) > 0 || syncInfo.Build != "" {
			return resolvedExtArtifact{}, fmt.Errorf("extension %q is not available for %s on relay %s", name, platform, relay)
		}
	}
	if selfupdate.AllowedURLPrefix != "" || selfupdate.ReleasePubKeys != "" {
		if syncErr != nil {
			return resolvedExtArtifact{}, fmt.Errorf("query relay %s: %w", relay, syncErr)
		}
		return resolvedExtArtifact{}, fmt.Errorf("extension %q has no HTTPS release URL on relay %s", name, relay)
	}
	return resolvedExtArtifact{UseSSH: true}, nil
}

func downloadExtensionBinary(ctx context.Context, relay, name, version string, beforeReplace func(context.Context) error, logw io.Writer) (resolvedExtArtifact, bool, error) {
	platform := currentPlatform()
	cacheDir := env.CacheDir()
	art, err := resolveExtArtifact(ctx, relay, name, version, platform)
	if err != nil {
		return resolvedExtArtifact{}, false, err
	}

	dst := extBinaryPath(cacheDir, name)
	if art.WantSHA != "" {
		if cur, err := selfupdate.FileSHA256(dst); err == nil && strings.EqualFold(cur, art.WantSHA) {
			return art, false, nil
		}
	}

	dlCfg := selfupdate.ExtDownloadConfig{
		Name:          name,
		URL:           art.URL,
		HTTPClient:    appDeps.ExtHTTPClient,
		CacheDir:      cacheDir,
		WantSHA:       art.WantSHA,
		Platform:      platform,
		Preflight:     appDeps.ExtPreflight,
		BeforeReplace: beforeReplace,
		Log:           logw,
	}
	if art.UseSSH {
		openStream := appDeps.OpenRelayDownloadStream
		if openStream == nil {
			openStream = defaultOpenRelayDownloadStream
		}
		dlCfg.DownloadStream = func(dctx context.Context) (io.ReadCloser, error) {
			return openStream(dctx, relay, "download ext "+name+" "+platform)
		}
	}
	if err := selfupdate.DownloadExt(ctx, dlCfg); err != nil {
		return resolvedExtArtifact{}, false, err
	}
	return art, true, nil
}

func extSupportsSetup(ctx context.Context, binPath string) bool {
	if appDeps.ExtSupportsSetup != nil {
		return appDeps.ExtSupportsSetup(ctx, binPath)
	}
	hctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(hctx, binPath, "--help")
	cmd.Env = env.SubprocessEnv()
	winconsole.HideWindow(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil && len(out) == 0 {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.HasPrefix(fields[0], "tunn-") && fields[1] == "setup" {
			return true
		}
	}
	return false
}

func defaultRunExtSetupInteractive(ctx context.Context, binPath string, envv []string) error {
	cmd := exec.CommandContext(ctx, binPath, "setup")
	cmd.Env = envv
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func defaultRunExtSetupShell(ctx context.Context, binPath, shellVal string, envv []string, stderr io.Writer) (extSetupShellResult, error) {
	cmd := exec.CommandContext(ctx, binPath, "setup", "--shell", shellVal)
	cmd.Env = envv
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	winconsole.HideWindow(cmd)
	if err := cmd.Run(); err != nil {
		return extSetupShellResult{}, err
	}
	var res extSetupShellResult
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &res); err != nil {
		return extSetupShellResult{}, fmt.Errorf("parse %s setup output: %w", filepath.Base(binPath), err)
	}
	return res, nil
}

func runExtInstall(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("extension install", usageExtInstall, stderr)
	relayFlag := fs.String("relay", "", "tunn.sh relay address (defaults to saved relay or tunn.sh)")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: "+usageExtInstall)
		return exitUsage
	}
	name, version, err := parseExtSpec(fs.Arg(0))
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: extension install:", err)
		return exitUsage
	}
	relaySet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "relay" {
			relaySet = true
		}
	})
	relay := effectiveRelayFromPrefs(*relayFlag, relaySet)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dc := newDaemonClient(daemonSockPath())
	daemonLive := dc.probe()
	stoppedBeforeReplace := false

	art, changed, err := downloadExtensionBinary(ctx, relay, name, version, func(bctx context.Context) error {
		if daemonLive {
			if err := dc.extStop(bctx, name); err != nil {
				if isDaemonConflict(err) {
					daemonLive = false
					return nil
				}
				return err
			}
			stoppedBeforeReplace = true
		}
		return nil
	}, stderr)
	if err != nil {
		if stoppedBeforeReplace && daemonLive {
			_ = dc.extStart(context.Background(), name)
		}
		fmt.Fprintf(stderr, "tunn.sh: extension install %s: %v\n", name, err)
		return exitErr
	}

	if _, err := prefs.Update(env.DataDir(), func(p *prefs.Prefs) error {
		if p.Node.Ext == nil {
			p.Node.Ext = make(map[string]prefs.ExtPrefs)
		}
		p.Node.Ext[name] = prefs.ExtPrefs{Enabled: true}
		return nil
	}); err != nil {
		if stoppedBeforeReplace && daemonLive {
			_ = dc.extStart(context.Background(), name)
		}
		fmt.Fprintf(stderr, "tunn.sh: extension install %s: save prefs: %v\n", name, err)
		return exitErr
	}

	binPath := extBinaryPath(env.CacheDir(), name)
	interactive := false
	if appDeps.IsInteractiveTTY != nil {
		interactive = appDeps.IsInteractiveTTY()
	} else {
		interactive = isInteractiveTerminal()
	}
	if interactive && extSupportsSetup(ctx, binPath) {
		setupFn := appDeps.RunExtSetupInteractive
		if setupFn == nil {
			setupFn = defaultRunExtSetupInteractive
		}
		childEnv := extChildEnv(os.Environ(), daemonSockPath(), env.StateDir(), env.ConfigDir())
		if err := setupFn(ctx, binPath, childEnv); err != nil {
			if stoppedBeforeReplace && daemonLive {
				_ = dc.extStart(context.Background(), name)
			}
			fmt.Fprintf(stderr, "tunn.sh: extension install %s: setup: %v\n", name, err)
			return exitErr
		}
	}

	if daemonLive {
		if err := dc.extStart(ctx, name); err != nil && !isDaemonConflict(err) {
			fmt.Fprintf(stderr, "tunn.sh: extension install %s: start in daemon: %v\n", name, err)
			return exitErr
		}
	}

	if changed {
		if art.WantSHA != "" {
			fmt.Fprintf(stdout, "installed extension %s (%s…)\n", name, shortSHA(art.WantSHA))
		} else {
			fmt.Fprintf(stdout, "installed extension %s\n", name)
		}
	} else {
		fmt.Fprintf(stdout, "extension %s is already up to date and enabled\n", name)
	}
	return 0
}

func runExtUpgrade(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("extension upgrade", usageExtUpgrade, stderr)
	relayFlag := fs.String("relay", "", "tunn.sh relay address (defaults to saved relay or tunn.sh)")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() > 1 {
		fmt.Fprintln(stderr, "usage: "+usageExtUpgrade)
		return exitUsage
	}

	type target struct {
		name    string
		version string
	}
	var targets []target
	if fs.NArg() == 1 {
		name, ver, err := parseExtSpec(fs.Arg(0))
		if err != nil {
			fmt.Fprintln(stderr, "tunn.sh: extension upgrade:", err)
			return exitUsage
		}
		targets = []target{{name: name, version: ver}}
	} else {
		p, _ := prefs.Load(env.DataDir())
		for _, name := range enabledExtNames(p.Node.Ext) {
			targets = append(targets, target{name: name})
		}
		if len(targets) == 0 {
			fmt.Fprintln(stdout, "no extensions enabled")
			return 0
		}
	}

	relaySet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "relay" {
			relaySet = true
		}
	})
	relay := effectiveRelayFromPrefs(*relayFlag, relaySet)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dc := newDaemonClient(daemonSockPath())
	daemonLive := dc.probe()
	p, _ := prefs.Load(env.DataDir())

	failed := false
	for _, tgt := range targets {
		stoppedBeforeReplace := false
		art, changed, err := downloadExtensionBinary(ctx, relay, tgt.name, tgt.version, func(bctx context.Context) error {
			if daemonLive {
				if err := dc.extStop(bctx, tgt.name); err != nil {
					if isDaemonConflict(err) {
						daemonLive = false
						return nil
					}
					return err
				}
				stoppedBeforeReplace = true
			}
			return nil
		}, stderr)
		if err != nil {
			if stoppedBeforeReplace && daemonLive && p.Node.Ext[tgt.name].Enabled {
				_ = dc.extStart(context.Background(), tgt.name)
			}
			fmt.Fprintf(stderr, "tunn.sh: extension upgrade %s: %v\n", tgt.name, err)
			failed = true
			continue
		}
		if !changed {
			fmt.Fprintf(stdout, "%s: already up to date\n", tgt.name)
			continue
		}
		if daemonLive && p.Node.Ext[tgt.name].Enabled {
			if err := dc.extStart(ctx, tgt.name); err != nil && !isDaemonConflict(err) {
				fmt.Fprintf(stderr, "tunn.sh: extension upgrade %s: restart in daemon: %v\n", tgt.name, err)
				failed = true
				continue
			}
		}
		if art.WantSHA != "" {
			fmt.Fprintf(stdout, "%s: upgraded (%s…)\n", tgt.name, shortSHA(art.WantSHA))
		} else {
			fmt.Fprintf(stdout, "%s: upgraded\n", tgt.name)
		}
	}
	if failed {
		return exitErr
	}
	return 0
}

type extListEntry struct {
	Name       string `json:"name"`
	Installed  bool   `json:"installed"`
	Enabled    bool   `json:"enabled"`
	Registered bool   `json:"registered"`
	Transport  string `json:"transport,omitempty"`
	Binary     string `json:"binary,omitempty"`
}

func scanInstalledExtensions(cacheDir, goos string) map[string]string {
	out := make(map[string]string)
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return out
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name, ok := parseInstalledExtBinary(e.Name(), goos)
		if !ok {
			continue
		}
		out[name] = filepath.Join(cacheDir, e.Name())
	}
	return out
}

func parseInstalledExtBinary(filename, goos string) (string, bool) {
	if !strings.HasPrefix(filename, "tunn-") {
		return "", false
	}
	rest := strings.TrimPrefix(filename, "tunn-")
	if goos == "windows" {
		if !strings.HasSuffix(rest, ".exe") {
			return "", false
		}
		rest = strings.TrimSuffix(rest, ".exe")
	}
	if !ext.ValidName(rest) {
		return "", false
	}
	return rest, true
}

func runExtList(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("extension list", usageExtList, stderr)
	asJSON := fs.Bool("json", false, "output JSON")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: "+usageExtList)
		return exitUsage
	}

	p, _ := prefs.Load(env.DataDir())
	installed := scanInstalledExtensions(env.CacheDir(), appDeps.effectiveGOOS())

	var liveExts map[string]ext.StatusEntry
	dc := newDaemonClient(daemonSockPath())
	if raw, ok := dc.fetchStatus(); ok {
		var rep statusReport
		if json.Unmarshal(raw, &rep) == nil {
			liveExts = rep.Extensions
		}
	}

	nameSet := make(map[string]struct{})
	for n := range p.Node.Ext {
		if ext.ValidName(n) {
			nameSet[n] = struct{}{}
		}
	}
	for n := range installed {
		nameSet[n] = struct{}{}
	}
	for n := range liveExts {
		nameSet[n] = struct{}{}
	}

	names := make([]string, 0, len(nameSet))
	for n := range nameSet {
		names = append(names, n)
	}
	slices.Sort(names)

	items := make([]extListEntry, 0, len(names))
	for _, n := range names {
		bin, hasBin := installed[n]
		live, isLive := liveExts[n]
		items = append(items, extListEntry{
			Name:       n,
			Installed:  hasBin,
			Enabled:    p.Node.Ext[n].Enabled,
			Registered: isLive,
			Transport:  live.Transport,
			Binary:     bin,
		})
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(items)
		return 0
	}

	if len(items) == 0 {
		fmt.Fprintln(stdout, "no extensions installed or enabled (install with: tunn extension install <name>)")
		return 0
	}

	tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tINSTALLED\tENABLED\tSTATUS")
	for _, it := range items {
		inst := "no"
		if it.Installed {
			inst = "yes"
		}
		en := "no"
		if it.Enabled {
			en = "yes"
		}
		st := "offline"
		if it.Registered {
			if it.Transport != "" {
				st = "online (" + it.Transport + ")"
			} else {
				st = "online"
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", it.Name, inst, en, st)
	}
	_ = tw.Flush()
	return 0
}

func runExtEnable(args []string, stderr io.Writer) int {
	fs := newFlagSet("extension enable", usageExtEnable, stderr)
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: "+usageExtEnable)
		return exitUsage
	}
	name := strings.TrimSpace(fs.Arg(0))
	if !ext.ValidName(name) {
		fmt.Fprintf(stderr, "tunn.sh: extension enable: invalid extension name %q\n", name)
		return exitUsage
	}
	if !extBinaryExists(env.CacheDir(), name) {
		fmt.Fprintf(stderr, "tunn.sh: extension enable: extension %q is not installed (run `tunn extension install %s`)\n", name, name)
		return exitErr
	}
	if _, err := prefs.Update(env.DataDir(), func(p *prefs.Prefs) error {
		if p.Node.Ext == nil {
			p.Node.Ext = make(map[string]prefs.ExtPrefs)
		}
		p.Node.Ext[name] = prefs.ExtPrefs{Enabled: true}
		return nil
	}); err != nil {
		fmt.Fprintf(stderr, "tunn.sh: extension enable %s: %v\n", name, err)
		return exitErr
	}
	dc := newDaemonClient(daemonSockPath())
	if dc.probe() {
		if err := dc.extStart(context.Background(), name); err != nil && !isDaemonConflict(err) {
			fmt.Fprintf(stderr, "tunn.sh: extension enable %s: start in daemon: %v\n", name, err)
			return exitErr
		}
	}
	fmt.Fprintf(stderr, "tunn.sh: enabled extension %s\n", name)
	return 0
}

func runExtDisable(args []string, stderr io.Writer) int {
	fs := newFlagSet("extension disable", usageExtDisable, stderr)
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: "+usageExtDisable)
		return exitUsage
	}
	name := strings.TrimSpace(fs.Arg(0))
	if !ext.ValidName(name) {
		fmt.Fprintf(stderr, "tunn.sh: extension disable: invalid extension name %q\n", name)
		return exitUsage
	}
	if _, err := prefs.Update(env.DataDir(), func(p *prefs.Prefs) error {
		if p.Node.Ext != nil {
			delete(p.Node.Ext, name)
			if len(p.Node.Ext) == 0 {
				p.Node.Ext = nil
			}
		}
		return nil
	}); err != nil {
		fmt.Fprintf(stderr, "tunn.sh: extension disable %s: %v\n", name, err)
		return exitErr
	}
	dc := newDaemonClient(daemonSockPath())
	if dc.probe() {
		if err := dc.extStop(context.Background(), name); err != nil && !isDaemonConflict(err) {
			fmt.Fprintf(stderr, "tunn.sh: extension disable %s: stop in daemon: %v\n", name, err)
			return exitErr
		}
	}
	fmt.Fprintf(stderr, "tunn.sh: disabled extension %s\n", name)
	return 0
}

func runExtRemove(args []string, stderr io.Writer) int {
	fs := newFlagSet("extension remove", usageExtRemove, stderr)
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: "+usageExtRemove)
		return exitUsage
	}
	name := strings.TrimSpace(fs.Arg(0))
	if !ext.ValidName(name) {
		fmt.Fprintf(stderr, "tunn.sh: extension remove: invalid extension name %q\n", name)
		return exitUsage
	}
	if _, err := prefs.Update(env.DataDir(), func(p *prefs.Prefs) error {
		if p.Node.Ext != nil {
			delete(p.Node.Ext, name)
			if len(p.Node.Ext) == 0 {
				p.Node.Ext = nil
			}
		}
		return nil
	}); err != nil {
		fmt.Fprintf(stderr, "tunn.sh: extension remove %s: %v\n", name, err)
		return exitErr
	}
	// Stop running extension child BEFORE deleting binary (mandatory on Windows).
	dc := newDaemonClient(daemonSockPath())
	if dc.probe() {
		if err := dc.extStop(context.Background(), name); err != nil && !isDaemonConflict(err) {
			fmt.Fprintf(stderr, "tunn.sh: extension remove %s: stop in daemon: %v\n", name, err)
			return exitErr
		}
	}
	cacheDir := env.CacheDir()
	binPath := extBinaryPath(cacheDir, name)
	if err := os.Remove(binPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(stderr, "tunn.sh: extension remove %s: %v\n", name, err)
		return exitErr
	}
	selfupdate.CleanupStaleExtBackups(cacheDir, name)
	fmt.Fprintf(stderr, "tunn.sh: removed extension %s\n", name)
	return 0
}

func runExtRun(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
			fmt.Fprintln(stdout, "usage: "+usageExtRun)
			return 0
		}
		fmt.Fprintln(stderr, "usage: "+usageExtRun)
		return exitUsage
	}
	name := strings.TrimSpace(args[0])
	if !ext.ValidName(name) {
		fmt.Fprintf(stderr, "tunn.sh: extension run: invalid extension name %q\n", name)
		return exitUsage
	}
	binPath := extBinaryPath(env.CacheDir(), name)
	if !extBinaryExists(env.CacheDir(), name) {
		fmt.Fprintf(stderr, "tunn.sh: extension run: extension %q is not installed (run `tunn extension install %s`)\n", name, name)
		return exitErr
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cmd := exec.CommandContext(ctx, binPath, args[1:]...)
	cmd.Env = extChildEnv(os.Environ(), daemonSockPath(), env.StateDir(), env.ConfigDir())
	cmd.Stdin = os.Stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		var exitE *exec.ExitError
		if errors.As(err, &exitE) {
			return exitE.ExitCode()
		}
		fmt.Fprintf(stderr, "tunn.sh: extension run %s: %v\n", name, err)
		return exitErr
	}
	return 0
}

// runUpgrade implements `tunn upgrade [--relay <host[:port]>] [version]`:
// explicit core `tunn` upgrade (SemVer-ready syntax; pre-0.1 auto_update stays intact).
func runUpgrade(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("upgrade", usageUpgrade, stderr)
	relayFlag := fs.String("relay", "", "tunn.sh relay address (defaults to saved relay or tunn.sh)")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() > 1 {
		fmt.Fprintln(stderr, "usage: "+usageUpgrade)
		return exitUsage
	}
	version := ""
	if fs.NArg() == 1 {
		version = strings.TrimSpace(fs.Arg(0))
		if err := validateVersionSpec(version); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: upgrade:", err)
			return exitUsage
		}
	}
	relaySet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "relay" {
			relaySet = true
		}
	})
	relay := effectiveRelayFromPrefs(*relayFlag, relaySet)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	platform := currentPlatform()
	syncFn := appDeps.SyncRelay
	if syncFn == nil {
		syncFn = defaultSyncRelay
	}
	syncInfo, syncErr := syncFn(ctx, relay, platform)

	baseURL := strings.TrimRight(strings.TrimSpace(syncInfo.DownloadBaseURL), "/")
	if baseURL == "" && syncInfo.DownloadURL != "" {
		baseURL = baseDirFromAssetURL(syncInfo.DownloadURL)
	}
	if baseURL == "" && syncErr != nil && strings.EqualFold(strings.TrimSpace(relay), prefs.DefaultRelay) && selfupdate.AllowedURLPrefix != "" {
		baseURL = defaultOfficialReleaseBaseURL
	}

	var dlURL, wantSHA string
	var useSSH bool
	if baseURL != "" {
		if version != "" {
			baseURL = releaseBaseWithVersion(baseURL, version)
		}
		manifestURL, err := selfupdate.ManifestURLForBase(baseURL)
		if err != nil {
			fmt.Fprintln(stderr, "tunn.sh: upgrade:", err)
			return exitErr
		}
		m, err := selfupdate.FetchManifest(ctx, manifestURL, appDeps.ExtHTTPClient, nil)
		if err != nil {
			fmt.Fprintf(stderr, "tunn.sh: upgrade: fetch %s: %v\n", manifestURL, err)
			return exitErr
		}
		sum, ok := m.Clients[platform]
		if !ok || sum == "" {
			fmt.Fprintf(stderr, "tunn.sh: upgrade: platform %s not found in %s\n", platform, manifestURL)
			return exitErr
		}
		assetName := coreArtifactFilename(platform)
		if assetName == "" {
			fmt.Fprintf(stderr, "tunn.sh: upgrade: unsupported platform %s\n", platform)
			return exitErr
		}
		dlURL = baseURL + "/" + assetName
		wantSHA = sum
	} else {
		if version != "" {
			fmt.Fprintf(stderr, "tunn.sh: upgrade: pinned version %q requires an HTTPS release base URL\n", version)
			return exitErr
		}
		if syncErr != nil {
			fmt.Fprintf(stderr, "tunn.sh: upgrade: query relay %s: %v\n", relay, syncErr)
			return exitErr
		}
		if syncInfo.Build == "" {
			fmt.Fprintf(stderr, "tunn.sh: upgrade: relay %s serves no tunn binary for %s\n", relay, platform)
			return exitErr
		}
		wantSHA = syncInfo.Build
		useSSH = true
	}

	cacheDir := env.CacheDir()
	dst := filepath.Join(cacheDir, selfupdate.BinaryNameFor(appDeps.effectiveGOOS()))
	if cur, err := selfupdate.FileSHA256(dst); err == nil && strings.EqualFold(cur, wantSHA) {
		fmt.Fprintf(stdout, "tunn is already up to date (%s…)\n", shortSHA(wantSHA))
		return 0
	}

	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		fmt.Fprintln(stderr, "tunn.sh: upgrade:", err)
		return exitErr
	}
	dlCfg := selfupdate.DownloadConfig{
		URL:        dlURL,
		HTTPClient: appDeps.ExtHTTPClient,
		CacheDir:   cacheDir,
		WantSHA:    wantSHA,
		Platform:   platform,
		Preflight:  appDeps.ExtPreflight,
		Log:        stderr,
	}
	if useSSH {
		openStream := appDeps.OpenRelayDownloadStream
		if openStream == nil {
			openStream = defaultOpenRelayDownloadStream
		}
		dlCfg.DownloadStream = func(dctx context.Context) (io.ReadCloser, error) {
			return openStream(dctx, relay, "download "+platform)
		}
	}
	if err := selfupdate.Download(ctx, dlCfg); err != nil {
		fmt.Fprintln(stderr, "tunn.sh: upgrade:", err)
		return exitErr
	}
	fmt.Fprintf(stdout, "upgraded tunn (%s…)\n", shortSHA(wantSHA))
	return 0
}

func coreArtifactFilename(platform string) string {
	goos, goarch, ok := strings.Cut(platform, "/")
	if !ok {
		return ""
	}
	switch goos {
	case "linux", "darwin":
		return "tunn-" + goos + "-" + goarch
	case "windows":
		return "tunn-windows-" + goarch + ".exe"
	default:
		return ""
	}
}
