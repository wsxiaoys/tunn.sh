package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/pkg/ext"
)

const defaultExtQuietCheck = 30 * time.Second

// errExtAutoUpgradeAborted is returned by BeforeReplace when prefs or Node
// liveness changed while waiting for idle (e.g. `tunn disconnect` or
// `tunn extension disable|remove`), discarding the staged download without touching
// the on-disk binary or restarting the extension child.
var errExtAutoUpgradeAborted = errors.New("ext auto-upgrade aborted: node or extension no longer active")

// extAutoUpdater implements pre-0.1 automatic extension upgrades triggered on
// TypeWelcome while prefs.AutoUpdate == true.
//
// For each enabled extension with a newer SHA-256 in signed manifest.json:
//  1. Download + verify signature & SHA-256 + run `<tmp> version` preflight.
//  2. Wait until innerServer.idle() reports quiet (so active /_shell sessions
//     are never interrupted mid-keystroke).
//  3. Stop ONLY that extension child (waiting for Wait() to finish — mandatory
//     on Windows before ReplaceFile).
//  4. Atomically swap `$TUNN_CACHE/tunn-<name>[.exe]`.
//  5. Restart ONLY that extension child (zero SSH/SOCKS5/Exit interruption).
type extAutoUpdater struct {
	ctx         context.Context
	extSup      *extSupervisor
	nodeRunning func() bool
	cacheDir    func() string
	dataDir     func() string
	goos        string
	platform    string
	httpClient  *http.Client
	preflight   func(context.Context, string) error
	quietCheck  time.Duration
	logw        io.Writer

	idleWake chan struct{}

	mu       sync.Mutex
	inFlight bool
}

func newExtAutoUpdater(
	ctx context.Context,
	extSup *extSupervisor,
	nodeRunning func() bool,
	httpClient *http.Client,
	quietCheck time.Duration,
	logw io.Writer,
) *extAutoUpdater {
	if quietCheck <= 0 {
		quietCheck = defaultExtQuietCheck
	}
	if logw == nil {
		logw = io.Discard
	}
	return &extAutoUpdater{
		ctx:         ctx,
		extSup:      extSup,
		nodeRunning: nodeRunning,
		cacheDir:    env.CacheDir,
		dataDir:     env.DataDir,
		goos:        appDeps.effectiveGOOS(),
		platform:    runtime.GOOS + "/" + runtime.GOARCH,
		httpClient:  httpClient,
		quietCheck:  quietCheck,
		logw:        logw,
		idleWake:    make(chan struct{}, 1),
	}
}

// NotifyIdle wakes any pending extension auto-upgrade waiting for innerServer.idle().
func (u *extAutoUpdater) NotifyIdle() {
	if u == nil {
		return
	}
	select {
	case u.idleWake <- struct{}{}:
	default:
	}
}

func (u *extAutoUpdater) isNodeRunning() bool {
	return u.nodeRunning == nil || u.nodeRunning()
}

func (u *extAutoUpdater) shouldKeepActive(p prefs.Prefs, name string) bool {
	return p.Node.Enabled && p.Node.Ext[name].Enabled && u.isNodeRunning()
}

// OnWelcome triggers a background manifest.json check for enabled extensions
// when prefs.AutoUpdate is enabled and the relay advertised a DownloadURL.
func (u *extAutoUpdater) OnWelcome(info node.WelcomeInfo) {
	if u == nil || u.extSup == nil || strings.TrimSpace(info.DownloadURL) == "" {
		return
	}
	if !env.Bool("TUNN_SYNC", true) {
		return
	}
	if u.ctx.Err() != nil || !u.isNodeRunning() {
		return
	}
	p, _ := prefs.Load(u.dataDir())
	if !p.AutoUpdate || !p.Node.Enabled {
		return
	}
	enabled := enabledExtNames(p.Node.Ext)
	if len(enabled) == 0 {
		return
	}
	manifestURL, err := selfupdate.ManifestURLFor(info.DownloadURL)
	if err != nil {
		return
	}

	u.mu.Lock()
	if u.inFlight {
		u.mu.Unlock()
		return
	}
	u.inFlight = true
	u.mu.Unlock()

	go func() {
		defer func() {
			u.mu.Lock()
			u.inFlight = false
			u.mu.Unlock()
		}()
		u.checkAndUpgrade(manifestURL, info)
	}()
}

func enabledExtNames(extMap map[string]prefs.ExtPrefs) []string {
	if len(extMap) == 0 {
		return nil
	}
	var names []string
	for name, ep := range extMap {
		if ep.Enabled && ext.ValidName(name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

func siblingAssetURL(rawURL, filename string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	idx := strings.LastIndex(u.Path, "/")
	if idx < 0 {
		return "", fmt.Errorf("cannot derive sibling asset URL from %q", rawURL)
	}
	u.Path = u.Path[:idx+1] + filename
	u.RawPath = ""
	return u.String(), nil
}

func (u *extAutoUpdater) checkAndUpgrade(manifestURL string, info node.WelcomeInfo) {
	m, err := selfupdate.FetchManifest(u.ctx, manifestURL, u.httpClient, nil)
	if err != nil {
		if u.ctx.Err() == nil {
			fmt.Fprintf(u.logw, "ext auto-upgrade: fetch %s: %v\n", manifestURL, err)
		}
		return
	}

	p, _ := prefs.Load(u.dataDir())
	if !p.AutoUpdate || !p.Node.Enabled || !u.isNodeRunning() {
		return
	}
	enabled := enabledExtNames(p.Node.Ext)
	cacheDir := u.cacheDir()

	for _, name := range enabled {
		if u.ctx.Err() != nil {
			return
		}
		plats, ok := m.Extensions[name]
		if !ok {
			continue
		}
		wantSHA, ok := plats[u.platform]
		if !ok || wantSHA == "" {
			continue
		}
		fn, ok := selfupdate.ExtArtifactFilename(name, u.platform)
		if !ok {
			continue
		}
		dst := filepath.Join(cacheDir, selfupdate.ExtBinaryNameFor(name, u.goos))
		if curSHA, err := selfupdate.FileSHA256(dst); err == nil && strings.EqualFold(curSHA, wantSHA) {
			continue
		}

		binURL, err := siblingAssetURL(info.DownloadURL, fn)
		if err != nil {
			fmt.Fprintf(u.logw, "ext auto-upgrade %s: %v\n", name, err)
			continue
		}

		stoppedChild := false
		dlErr := selfupdate.DownloadExt(u.ctx, selfupdate.ExtDownloadConfig{
			Name:       name,
			URL:        binURL,
			HTTPClient: u.httpClient,
			CacheDir:   cacheDir,
			WantSHA:    wantSHA,
			Platform:   u.platform,
			Preflight:  u.preflight,
			Log:        u.logw,
			BeforeReplace: func(bctx context.Context) error {
				if err := u.waitIdle(bctx, info.IsIdle); err != nil {
					return err
				}
				latest, _ := prefs.Load(u.dataDir())
				if !latest.AutoUpdate || !u.shouldKeepActive(latest, name) {
					return errExtAutoUpgradeAborted
				}
				u.extSup.Stop(name)
				stoppedChild = true
				return nil
			},
		})
		if dlErr != nil {
			if !errors.Is(dlErr, errExtAutoUpgradeAborted) && u.ctx.Err() == nil {
				fmt.Fprintf(u.logw, "ext auto-upgrade %s failed: %v\n", name, dlErr)
			}
			if stoppedChild && u.ctx.Err() == nil {
				latest, _ := prefs.Load(u.dataDir())
				if u.shouldKeepActive(latest, name) {
					_ = u.extSup.Start(name)
				}
			}
			continue
		}
		// Re-check prefs and Node liveness in case Node stopped or the
		// extension was disabled/removed while we waited or swapped.
		latest, _ := prefs.Load(u.dataDir())
		if u.shouldKeepActive(latest, name) && u.ctx.Err() == nil {
			_ = u.extSup.Start(name)
		}
		fmt.Fprintf(u.logw, "ext auto-upgrade %s: upgraded to %s…\n", name, shortSHA(wantSHA))
	}
}

func (u *extAutoUpdater) waitIdle(ctx context.Context, isIdle func() bool) error {
	if !u.isNodeRunning() {
		return errExtAutoUpgradeAborted
	}
	if isIdle == nil || isIdle() {
		return nil
	}
	ticker := time.NewTicker(u.quietCheck)
	defer ticker.Stop()
	for {
		if !u.isNodeRunning() {
			return errExtAutoUpgradeAborted
		}
		if isIdle() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-u.idleWake:
		case <-ticker.C:
		}
	}
}

func shortSHA(sum string) string {
	if len(sum) > 12 {
		return sum[:12]
	}
	return sum
}
