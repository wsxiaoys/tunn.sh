//go:build unix

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/env"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/pkg/ext"
)

func genExtTestSigner(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	priv, err := ssh.GenerateCompositeKey(ssh.KeyAlgoMLDSA44Ed25519)
	if err != nil {
		t.Fatalf("GenerateCompositeKey: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("NewSignerFromKey: %v", err)
	}
	return signer, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
}

func sha256HexBytes(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func setupSignedExtReleaseServer(
	t *testing.T,
	extName string,
	extPayloads map[string][]byte, // tag -> bytes
	corePayloads map[string][]byte, // tag -> bytes
) (srv *httptest.Server, pubKeys string) {
	t.Helper()
	signer, pub := genExtTestSigner(t)
	platform := runtime.GOOS + "/" + runtime.GOARCH
	extAsset, ok := selfupdate.ExtArtifactFilename(extName, platform)
	if !ok {
		t.Fatalf("ExtArtifactFilename(%s, %s) failed", extName, platform)
	}
	coreAsset := coreArtifactFilename(platform)

	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Path shape: /releases/<tag>/<asset>
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if len(parts) != 3 || parts[0] != "releases" {
			http.NotFound(w, r)
			return
		}
		tag, file := parts[1], parts[2]
		switch file {
		case selfupdate.ManifestFilename:
			extBody, hasExt := extPayloads[tag]
			coreBody, hasCore := corePayloads[tag]
			if !hasExt && !hasCore {
				http.NotFound(w, r)
				return
			}
			clientSHA := strings.Repeat("0", 64)
			if hasCore {
				clientSHA = sha256HexBytes(coreBody)
			}
			manifest := selfupdate.Manifest{
				V:         selfupdate.ManifestVersion,
				ReleaseTS: 1767350000,
				Clients: map[string]string{
					platform: clientSHA,
				},
			}
			if hasExt {
				manifest.Extensions = map[string]map[string]string{
					extName: {
						platform: sha256HexBytes(extBody),
					},
				}
			}
			m, err := selfupdate.SignManifest(manifest, signer)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(m)
		case extAsset:
			body, ok := extPayloads[tag]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(body)
		case coreAsset:
			body, ok := corePayloads[tag]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, pub
}

func withSelfupdateReleaseOverrides(t *testing.T, prefix, pubKeys string) {
	t.Helper()
	origPrefix := selfupdate.AllowedURLPrefix
	origKeys := selfupdate.ReleasePubKeys
	selfupdate.AllowedURLPrefix = prefix
	selfupdate.ReleasePubKeys = pubKeys
	t.Cleanup(func() {
		selfupdate.AllowedURLPrefix = origPrefix
		selfupdate.ReleasePubKeys = origKeys
	})
}

func TestExtCLIInstallUpgradeListEnableDisableRemoveRun(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	v1Bin := []byte("#!/bin/sh\nif [ \"$1\" = \"version\" ]; then echo \"widget v1\"; exit 0; fi\nif [ \"$1\" = \"--help\" ]; then echo \"  tunn-widget setup\"; exit 0; fi\nif [ \"$1\" = \"echo\" ]; then echo \"v1:$2:$TUNN_STATE\"; exit 0; fi\nexit 0\n")
	v2Bin := []byte("#!/bin/sh\nif [ \"$1\" = \"version\" ]; then echo \"widget v2\"; exit 0; fi\nif [ \"$1\" = \"echo\" ]; then echo \"v2:$2\"; exit 0; fi\nexit 0\n")
	coreV2 := []byte("#!/bin/sh\necho \"tunn v2\"\n")

	var activeTag atomic.Value
	activeTag.Store("prod")

	srv, pubKeys := setupSignedExtReleaseServer(t, "widget", map[string][]byte{
		"prod":   v1Bin,
		"v0.2.0": v2Bin,
	}, map[string][]byte{
		"prod":   coreV2,
		"v0.2.0": coreV2,
	})
	withSelfupdateReleaseOverrides(t, srv.URL+"/releases/", pubKeys)

	appDeps.ExtHTTPClient = srv.Client()
	appDeps.SyncRelay = func(_ context.Context, _, _ string) (relaySyncInfo, error) {
		return relaySyncInfo{
			DownloadBaseURL: srv.URL + "/releases/" + activeTag.Load().(string),
		}, nil
	}
	var setupInteractiveCalled atomic.Int32
	appDeps.IsInteractiveTTY = func() bool { return true }
	appDeps.RunExtSetupInteractive = func(_ context.Context, binPath string, _ []string) error {
		setupInteractiveCalled.Add(1)
		if filepath.Base(binPath) != "tunn-widget" {
			return errors.New("unexpected binPath " + binPath)
		}
		return nil
	}

	// Start a live unified daemon so install/upgrade/disable/enable/remove exercise live control routes.
	p0 := prefs.Default()
	p0.Node.Enabled = true
	if err := prefs.Save(env.DataDir(), p0); err != nil {
		t.Fatal(err)
	}

	var (
		procMu       sync.Mutex
		startEvents  []string
		stopEvents   []string
		runningProcs = map[string]*fakeExtProc{}
	)

	appDeps.Daemon.FetchRoomInfo = func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil }
	appDeps.Daemon.RunNode = func(ctx context.Context, _ node.Config) error {
		<-ctx.Done()
		return nil
	}
	appDeps.Daemon.ExtStart = func(_ context.Context, name, binPath string, _ []string, _, _ io.Writer, _ time.Duration) (extProcess, error) {
		procMu.Lock()
		defer procMu.Unlock()
		fp := newFakeExtProc(func() {
			procMu.Lock()
			stopEvents = append(stopEvents, name)
			procMu.Unlock()
		})
		runningProcs[name] = fp
		startEvents = append(startEvents, name+":"+filepath.Base(binPath))
		return fp, nil
	}

	readyCh := make(chan struct{}, 1)
	dCtx, dCancel := context.WithCancel(context.Background())
	defer dCancel()
	dDone := make(chan int, 1)
	go func() {
		dDone <- runUnifiedDaemon(dCtx, daemonSupervisorConfig{
			Mode:        daemonModeUnified,
			NoPanel:     true,
			SkipLogFile: true,
			OnReady: func(string, string) {
				readyCh <- struct{}{}
			},
		}, io.Discard)
	}()
	select {
	case <-readyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not become ready")
	}

	// 1. `tunn extension install widget` downloads, verifies, preflights, enables, runs setup, and starts in daemon.
	var out, errb strings.Builder
	if code := run([]string{"extension", "install", "widget"}, &out, &errb); code != 0 {
		t.Fatalf("ext install widget = %d, stdout=%q stderr=%q", code, out.String(), errb.String())
	}
	if setupInteractiveCalled.Load() != 1 {
		t.Errorf("interactive setup called %d times, want 1", setupInteractiveCalled.Load())
	}
	loaded, err := prefs.Load(env.DataDir())
	if err != nil || !loaded.Node.Ext["widget"].Enabled {
		t.Fatalf("prefs.Node.Ext[widget] = %+v (err=%v), want Enabled=true", loaded.Node.Ext["widget"], err)
	}
	waitUntil(t, 2*time.Second, "widget started in daemon", func() bool {
		procMu.Lock()
		defer procMu.Unlock()
		return len(startEvents) == 1
	})

	// 2. `tunn extension run widget echo hi` executes `$TUNN_CACHE/tunn-widget` with args and TUNN_STATE.
	out.Reset()
	errb.Reset()
	if code := run([]string{"extension", "run", "widget", "echo", "hi"}, &out, &errb); code != 0 {
		t.Fatalf("ext run widget = %d, stderr=%q", code, errb.String())
	}
	if want := "v1:hi:" + env.StateDir(); strings.TrimSpace(out.String()) != want {
		t.Errorf("ext run output = %q, want %q", strings.TrimSpace(out.String()), want)
	}

	// 3. `tunn extension list --json` reports installed + enabled + live registration when connected.
	regReady := make(chan struct{}, 1)
	extClient := ext.NewClient(ext.ClientConfig{
		Name:        "widget",
		SocketPath:  daemonSockPath(),
		Transport:   ext.TransportHTTP,
		OnConnected: func() { regReady <- struct{}{} },
	})
	regCtx, regCancel := context.WithCancel(context.Background())
	defer regCancel()
	go func() { _ = extClient.ConnectOnce(regCtx) }()
	select {
	case <-regReady:
	case <-time.After(2 * time.Second):
		t.Fatal("widget did not register on daemon.sock")
	}

	out.Reset()
	errb.Reset()
	if code := run([]string{"extension", "list", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("ext list --json = %d, stderr=%q", code, errb.String())
	}
	var entries []extListEntry
	if err := json.Unmarshal([]byte(out.String()), &entries); err != nil {
		t.Fatalf("unmarshal ext list: %v (%s)", err, out.String())
	}
	if len(entries) != 1 || entries[0].Name != "widget" || !entries[0].Installed || !entries[0].Enabled || !entries[0].Registered {
		t.Fatalf("ext list = %+v, want widget installed+enabled+registered", entries)
	}
	regCancel()

	// 4. `tunn extension upgrade widget@v0.2.0` stops old child BEFORE replace and restarts ONLY widget.
	out.Reset()
	errb.Reset()
	if code := run([]string{"extension", "upgrade", "widget@v0.2.0"}, &out, &errb); code != 0 {
		t.Fatalf("ext upgrade widget@v0.2.0 = %d, stdout=%q stderr=%q", code, out.String(), errb.String())
	}
	waitUntil(t, 2*time.Second, "widget stopped and restarted on upgrade", func() bool {
		procMu.Lock()
		defer procMu.Unlock()
		return len(stopEvents) >= 1 && len(startEvents) >= 2
	})
	out.Reset()
	errb.Reset()
	if code := run([]string{"extension", "run", "widget", "echo", "ok"}, &out, &errb); code != 0 {
		t.Fatalf("ext run after upgrade = %d, stderr=%q", code, errb.String())
	}
	if strings.TrimSpace(out.String()) != "v2:ok" {
		t.Errorf("upgraded ext run = %q, want v2:ok", strings.TrimSpace(out.String()))
	}

	// 5. `tunn extension disable widget` clears prefs and stops child in daemon.
	errb.Reset()
	if code := run([]string{"extension", "disable", "widget"}, &out, &errb); code != 0 {
		t.Fatalf("ext disable widget = %d, stderr=%q", code, errb.String())
	}
	loaded, _ = prefs.Load(env.DataDir())
	if loaded.Node.Ext["widget"].Enabled {
		t.Fatal("widget still enabled in prefs after disable")
	}
	waitUntil(t, 2*time.Second, "widget stopped on disable", func() bool {
		procMu.Lock()
		defer procMu.Unlock()
		return len(stopEvents) >= 2
	})

	// 6. `tunn extension enable widget` re-enables and starts child in daemon.
	errb.Reset()
	if code := run([]string{"extension", "enable", "widget"}, &out, &errb); code != 0 {
		t.Fatalf("ext enable widget = %d, stderr=%q", code, errb.String())
	}
	waitUntil(t, 2*time.Second, "widget restarted on enable", func() bool {
		procMu.Lock()
		defer procMu.Unlock()
		return len(startEvents) >= 3
	})

	// 7. `tunn extension remove widget` stops child and deletes binary from $TUNN_CACHE.
	errb.Reset()
	if code := run([]string{"extension", "remove", "widget"}, &out, &errb); code != 0 {
		t.Fatalf("ext remove widget = %d, stderr=%q", code, errb.String())
	}
	if extBinaryExists(env.CacheDir(), "widget") {
		t.Fatal("tunn-widget binary still exists after remove")
	}

	// 8. `tunn upgrade v0.2.0` upgrades core $TUNN_CACHE/tunn explicitly.
	out.Reset()
	errb.Reset()
	if code := run([]string{"upgrade", "v0.2.0"}, &out, &errb); code != 0 {
		t.Fatalf("tunn upgrade v0.2.0 = %d, stdout=%q stderr=%q", code, out.String(), errb.String())
	}
	coreBytes, err := os.ReadFile(filepath.Join(env.CacheDir(), selfupdate.BinaryName()))
	if err != nil || !bytes.Equal(coreBytes, coreV2) {
		t.Fatalf("core binary after upgrade = %q (err=%v), want %q", coreBytes, err, coreV2)
	}
	// Running again is an already-up-to-date no-op.
	out.Reset()
	errb.Reset()
	if code := run([]string{"upgrade", "v0.2.0"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "already up to date") {
		t.Fatalf("second tunn upgrade = (%d, %q, %q), want already up to date", code, out.String(), errb.String())
	}

	dCancel()
	<-dDone
}

func TestLogsExtFilterLiveAndOffline(t *testing.T) {
	_, stateDir := statusEnv(t)
	withAppDeps(t)

	// Clean break: legacy `tunn ext` subcommand and `tunn logs --ext` flag are rejected.
	var out, errb strings.Builder
	if code := run([]string{"ext", "list"}, &out, &errb); code != exitUsage {
		t.Fatalf("legacy `tunn ext list` = %d, want %d", code, exitUsage)
	}
	if code := run([]string{"logs", "--ext", "app"}, &out, &errb); code != exitUsage {
		t.Fatalf("legacy `tunn logs --ext app` = %d, want %d", code, exitUsage)
	}

	// Invalid extension name & mutual exclusivity return exitUsage.
	if code := run([]string{"logs", "--extension", "BAD_NAME"}, &out, &errb); code != exitUsage {
		t.Fatalf("logs --extension BAD_NAME = %d, want %d", code, exitUsage)
	}
	if code := run([]string{"logs", "--node", "--extension", "app"}, &out, &errb); code != exitUsage {
		t.Fatalf("logs --node --extension app = %d, want %d", code, exitUsage)
	}

	// Offline daemon.log filtering.
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logData := "[node] node connected\n[ext:app] app started\n[ext:chat] chat hello\n[ext:app] app ready\n"
	if err := os.WriteFile(filepath.Join(stateDir, "daemon.log"), []byte(logData), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"logs", "--extension", "app"}, &out, &errb); code != 0 {
		t.Fatalf("offline logs --extension app = %d, stderr=%q", code, errb.String())
	}
	got := out.String()
	if !strings.Contains(got, "[ext:app] app started") || !strings.Contains(got, "[ext:app] app ready") {
		t.Errorf("offline logs missing ext:app lines:\n%s", got)
	}
	if strings.Contains(got, "[node]") || strings.Contains(got, "[ext:chat]") {
		t.Errorf("offline logs leaked other sources:\n%s", got)
	}

	// Live daemon logRing filtering via GET /v1/logs?source=ext:app.
	p0 := prefs.Default()
	p0.Node.Enabled = true
	p0.Node.Ext = map[string]prefs.ExtPrefs{"app": {Enabled: true}}
	if err := prefs.Save(env.DataDir(), p0); err != nil {
		t.Fatal(err)
	}
	appDeps.Daemon.FetchRoomInfo = func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil }
	appDeps.Daemon.RunNode = func(ctx context.Context, cfg node.Config) error {
		_, _ = io.WriteString(cfg.Log, "live node line\n")
		<-ctx.Done()
		return nil
	}
	appLogged := make(chan struct{}, 1)
	appDeps.Daemon.ExtStart = func(_ context.Context, name, _ string, _ []string, stdout, _ io.Writer, _ time.Duration) (extProcess, error) {
		_, _ = io.WriteString(stdout, "hello from "+name+"\n")
		select {
		case appLogged <- struct{}{}:
		default:
		}
		return newFakeExtProc(nil), nil
	}

	readyCh := make(chan struct{}, 1)
	dCtx, dCancel := context.WithCancel(context.Background())
	defer dCancel()
	dDone := make(chan int, 1)
	go func() {
		dDone <- runUnifiedDaemon(dCtx, daemonSupervisorConfig{
			Mode:        daemonModeUnified,
			NoPanel:     true,
			SkipLogFile: true,
			OnReady: func(string, string) {
				readyCh <- struct{}{}
			},
		}, io.Discard)
	}()
	<-readyCh
	<-appLogged

	out.Reset()
	errb.Reset()
	if code := run([]string{"logs", "--extension", "app"}, &out, &errb); code != 0 {
		t.Fatalf("live logs --extension app = %d, stderr=%q", code, errb.String())
	}
	if !strings.Contains(out.String(), "[ext:app] hello from app") || strings.Contains(out.String(), "live node line") {
		t.Fatalf("live logs --extension app = %q", out.String())
	}
	dCancel()
	<-dDone
}

func TestConnectOptInAppExtZeroExtFlagsAndShellDelegation(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	// 1. ZERO --ext or --no-ext flags allowed on `tunn connect`.
	for _, flagArg := range []string{"--ext", "--ext=app", "--no-ext"} {
		var out, errb strings.Builder
		if code := run([]string{"connect", flagArg}, &out, &errb); code != exitUsage {
			t.Fatalf("connect %s exit = %d, want %d (stderr=%q)", flagArg, code, exitUsage, errb.String())
		}
	}

	// Setup common connect stubs.
	appDeps.SelfEnrollNode = func(context.Context, node.Config, node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
		return node.EnrollResult{}, false, nil
	}
	appDeps.InstallDaemon = func(_ node.Config, _ string) (node.InstallResult, error) {
		return node.InstallResult{Path: "/tmp/tunn.unit"}, nil
	}

	var syncCalls atomic.Int32
	appDeps.SyncRelay = func(context.Context, string, string) (relaySyncInfo, error) {
		syncCalls.Add(1)
		return relaySyncInfo{}, errors.New("no app artifact")
	}

	// 2. Non-interactive `tunn connect` installs pure tunn only (zero extension download).
	appDeps.ChooseSetup = func(initial prefs.Prefs, ctx setupContext) (prefs.Prefs, bool, bool, error) {
		if !ctx.OfferAppExt {
			t.Error("connect must pass OfferAppExt=true to ChooseSetup")
		}
		return initial, false, false, nil
	}
	var out, errb strings.Builder
	if code := run([]string{"connect", "--shell", "zsh"}, &out, &errb); code != 0 {
		t.Fatalf("non-interactive connect = %d, stderr=%q", code, errb.String())
	}
	if syncCalls.Load() != 0 {
		t.Errorf("non-interactive connect called SyncRelay %d times, want 0", syncCalls.Load())
	}
	p, _ := prefs.Load(env.DataDir())
	if p.Node.Ext["app"].Enabled || p.Node.Shell != "zsh" {
		t.Fatalf("non-interactive prefs = %+v, want app disabled and shell=zsh", p.Node)
	}

	// 3. Interactive `tunn connect` with `app` checked when relay lacks `tunn-app` -> warns cleanly, does NOT fail.
	appDeps.ChooseSetup = func(initial prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
		chosen := initial.Clone()
		chosen.Node.Ext = map[string]prefs.ExtPrefs{"app": {Enabled: true}}
		return chosen, true, false, nil
	}
	errb.Reset()
	if code := run([]string{"connect"}, &out, &errb); code != 0 {
		t.Fatalf("interactive connect w/ missing app artifact = %d, stderr=%q", code, errb.String())
	}
	if !strings.Contains(errb.String(), "warning: tunn-app extension unavailable") {
		t.Errorf("expected warning for missing tunn-app, got stderr=%q", errb.String())
	}
	p, _ = prefs.Load(env.DataDir())
	if p.Node.Ext["app"].Enabled {
		t.Error("app should not remain enabled when download failed and binary is absent")
	}

	// 4. Interactive `tunn connect` with `app` checked and valid signed release -> installs binary, enables app, runs setup.
	appBin := []byte("#!/bin/sh\nif [ \"$1\" = \"version\" ]; then echo \"tunn-app test\"; exit 0; fi\nexit 0\n")
	srv, pubKeys := setupSignedExtReleaseServer(t, "app", map[string][]byte{"prod": appBin}, nil)
	withSelfupdateReleaseOverrides(t, srv.URL+"/releases/", pubKeys)
	appDeps.ExtHTTPClient = srv.Client()
	appDeps.SyncRelay = func(context.Context, string, string) (relaySyncInfo, error) {
		return relaySyncInfo{DownloadBaseURL: srv.URL + "/releases/prod"}, nil
	}
	var setupInteractiveCount atomic.Int32
	appDeps.RunExtSetupInteractive = func(context.Context, string, []string) error {
		setupInteractiveCount.Add(1)
		return nil
	}
	errb.Reset()
	if code := run([]string{"connect"}, &out, &errb); code != 0 {
		t.Fatalf("interactive connect w/ app = %d, stderr=%q", code, errb.String())
	}
	if !extBinaryExists(env.CacheDir(), "app") {
		t.Fatal("tunn-app binary not installed")
	}
	if setupInteractiveCount.Load() != 1 {
		t.Errorf("tunn-app interactive setup called %d times, want 1", setupInteractiveCount.Load())
	}
	p, _ = prefs.Load(env.DataDir())
	if !p.Node.Ext["app"].Enabled {
		t.Fatal("prefs.Node.Ext[app].Enabled = false, want true")
	}

	// 5. `tunn connect --shell <val>` when app installed & enabled:
	//    (a) claimed by tunn-app -> prefs.Node.Shell stays empty.
	appDeps.ChooseSetup = func(initial prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
		return initial, false, false, nil
	}
	appDeps.RunExtSetupShell = func(_ context.Context, _, shellVal string, _ []string, _ io.Writer) (extSetupShellResult, error) {
		if shellVal == "hc" {
			return extSetupShellResult{Claimed: true, Muxer: "hc", Shell: "hc"}, nil
		}
		return extSetupShellResult{Claimed: false}, nil
	}
	errb.Reset()
	if code := run([]string{"connect", "--shell", "hc"}, &out, &errb); code != 0 {
		t.Fatalf("connect --shell hc = %d, stderr=%q", code, errb.String())
	}
	p, _ = prefs.Load(env.DataDir())
	if p.Node.Shell != "" {
		t.Errorf("prefs.Node.Shell = %q when tunn-app claimed muxer, want empty", p.Node.Shell)
	}
	//    (b) unclaimed bare shell -> persisted into prefs.Node.Shell.
	errb.Reset()
	if code := run([]string{"connect", "--shell", "/bin/fish"}, &out, &errb); code != 0 {
		t.Fatalf("connect --shell /bin/fish = %d, stderr=%q", code, errb.String())
	}
	p, _ = prefs.Load(env.DataDir())
	if p.Node.Shell != "/bin/fish" {
		t.Errorf("prefs.Node.Shell = %q when unclaimed, want /bin/fish", p.Node.Shell)
	}
}

func TestDisconnectPreservesNodeExtAndShutsDownNodeOnlyDaemon(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	p0 := prefs.Default()
	p0.Node.Enabled = true
	p0.Node.Ext = map[string]prefs.ExtPrefs{"app": {Enabled: true}}
	if err := prefs.Save(env.DataDir(), p0); err != nil {
		t.Fatal(err)
	}

	var extStarted, extStopped atomic.Int32
	appDeps.Daemon.FetchRoomInfo = func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil }
	appDeps.Daemon.RunNode = func(ctx context.Context, _ node.Config) error {
		<-ctx.Done()
		return nil
	}
	appDeps.Daemon.ExtStart = func(_ context.Context, _, _ string, _ []string, _, _ io.Writer, _ time.Duration) (extProcess, error) {
		extStarted.Add(1)
		return newFakeExtProc(func() { extStopped.Add(1) }), nil
	}
	appDeps.DisconnectNode = func(node.Config) ([]string, error) {
		return []string{"removed service"}, nil
	}

	readyCh := make(chan struct{}, 1)
	dCtx, dCancel := context.WithCancel(context.Background())
	defer dCancel()
	dDone := make(chan int, 1)
	go func() {
		dDone <- runUnifiedDaemon(dCtx, daemonSupervisorConfig{
			Mode:        daemonModeUnified,
			NoPanel:     true,
			SkipLogFile: true,
			OnReady: func(string, string) {
				readyCh <- struct{}{}
			},
		}, io.Discard)
	}()
	<-readyCh
	waitUntil(t, 2*time.Second, "ext child started", func() bool { return extStarted.Load() == 1 })

	var out, errb strings.Builder
	if code := run([]string{"disconnect"}, &out, &errb); code != 0 {
		t.Fatalf("tunn disconnect = %d, stderr=%q", code, errb.String())
	}
	select {
	case <-dDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Node-only daemon with Node.Ext[app].Enabled=true did not shut down on disconnect")
	}
	if extStopped.Load() != 1 {
		t.Errorf("ext child stopped %d times, want 1", extStopped.Load())
	}
	after, err := prefs.Load(env.DataDir())
	if err != nil {
		t.Fatal(err)
	}
	if after.Node.Enabled {
		t.Error("prefs.Node.Enabled = true after disconnect, want false")
	}
	if !after.Node.Ext["app"].Enabled {
		t.Error("prefs.Node.Ext[app].Enabled was lost on disconnect, want preserved=true")
	}
}

type fakeExtProc struct {
	stopOnce sync.Once
	done     chan struct{}
	onStop   func()
	waitErr  error
}

func newFakeExtProc(onStop func()) *fakeExtProc {
	return &fakeExtProc{
		done:   make(chan struct{}),
		onStop: onStop,
	}
}

func (f *fakeExtProc) Wait() error {
	<-f.done
	return f.waitErr
}

func (f *fakeExtProc) Stop(time.Duration) error {
	f.stopOnce.Do(func() {
		if f.onStop != nil {
			f.onStop()
		}
		close(f.done)
	})
	return nil
}

func (f *fakeExtProc) exitWith(err error) {
	f.stopOnce.Do(func() {
		f.waitErr = err
		close(f.done)
	})
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", desc)
		case <-ticker.C:
			if cond() {
				return
			}
		}
	}
}

func TestExtCLIIgnoresForegroundDaemon409Conflict(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	v1Bin := []byte("#!/bin/sh\nif [ \"$1\" = \"version\" ]; then echo \"widget v1\"; exit 0; fi\nexit 0\n")
	v2Bin := []byte("#!/bin/sh\nif [ \"$1\" = \"version\" ]; then echo \"widget v2\"; exit 0; fi\nexit 0\n")

	srv, pubKeys := setupSignedExtReleaseServer(t, "widget", map[string][]byte{
		"prod":   v1Bin,
		"v0.2.0": v2Bin,
	}, nil)
	withSelfupdateReleaseOverrides(t, srv.URL+"/releases/", pubKeys)

	appDeps.ExtHTTPClient = srv.Client()
	appDeps.IsInteractiveTTY = func() bool { return false }
	appDeps.SyncRelay = func(_ context.Context, _, _ string) (relaySyncInfo, error) {
		return relaySyncInfo{DownloadBaseURL: srv.URL + "/releases/prod"}, nil
	}

	// Start a foreground (`tunn connect -f`) daemon listening on daemon.sock,
	// whose `/v1/ext/{name}/{start,stop,restart}` routes return 409 Conflict.
	readyCh := make(chan string, 1)
	dCtx, dCancel := context.WithCancel(context.Background())
	defer dCancel()
	dDone := make(chan int, 1)
	go func() {
		dDone <- runUnifiedDaemon(dCtx, daemonSupervisorConfig{
			Mode:        daemonModeForegroundNode,
			NoPanel:     true,
			SkipLogFile: true,
			OnReady: func(_, sockPath string) {
				readyCh <- sockPath
			},
			Deps: daemonDeps{
				FetchRoomInfo: func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil },
				RunNode: func(ctx context.Context, _ node.Config) error {
					<-ctx.Done()
					return nil
				},
			},
		}, io.Discard)
	}()
	sockPath := <-readyCh

	dc := newDaemonClient(sockPath)
	if !dc.probe() {
		t.Fatal("expected foreground daemon to answer on daemon.sock")
	}
	if err := dc.extStart(context.Background(), "widget"); !isDaemonConflict(err) {
		t.Fatalf("expected 409 daemonHTTPError from foreground daemon, got %v", err)
	}

	var out, errb strings.Builder
	if code := run([]string{"extension", "install", "widget"}, &out, &errb); code != 0 {
		t.Fatalf("ext install under -f daemon = %d, stderr=%q", code, errb.String())
	}
	if code := run([]string{"extension", "upgrade", "widget@v0.2.0"}, &out, &errb); code != 0 {
		t.Fatalf("ext upgrade under -f daemon = %d, stderr=%q", code, errb.String())
	}
	if code := run([]string{"extension", "disable", "widget"}, &out, &errb); code != 0 {
		t.Fatalf("ext disable under -f daemon = %d, stderr=%q", code, errb.String())
	}
	if code := run([]string{"extension", "enable", "widget"}, &out, &errb); code != 0 {
		t.Fatalf("ext enable under -f daemon = %d, stderr=%q", code, errb.String())
	}
	if code := run([]string{"extension", "remove", "widget"}, &out, &errb); code != 0 {
		t.Fatalf("ext remove under -f daemon = %d, stderr=%q", code, errb.String())
	}
	if extBinaryExists(env.CacheDir(), "widget") {
		t.Error("widget binary still exists after ext remove under -f daemon")
	}

	dCancel()
	<-dDone
}

func TestExtInstallRestartsStoppedChildWhenSetupFails(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	v1Bin := []byte("#!/bin/sh\nif [ \"$1\" = \"version\" ]; then echo \"widget v1\"; exit 0; fi\nexit 0\n")
	v2Bin := []byte("#!/bin/sh\nif [ \"$1\" = \"version\" ]; then echo \"widget v2\"; exit 0; fi\nif [ \"$1\" = \"--help\" ]; then echo \"  tunn-widget setup\"; exit 0; fi\nexit 0\n")

	if err := os.MkdirAll(env.CacheDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extBinaryPath(env.CacheDir(), "widget"), v1Bin, 0o755); err != nil {
		t.Fatal(err)
	}

	p0 := prefs.Default()
	p0.Node.Enabled = true
	p0.Node.Ext = map[string]prefs.ExtPrefs{"widget": {Enabled: true}}
	if err := prefs.Save(env.DataDir(), p0); err != nil {
		t.Fatal(err)
	}

	srv, pubKeys := setupSignedExtReleaseServer(t, "widget", map[string][]byte{"prod": v2Bin}, nil)
	withSelfupdateReleaseOverrides(t, srv.URL+"/releases/", pubKeys)

	appDeps.ExtHTTPClient = srv.Client()
	appDeps.IsInteractiveTTY = func() bool { return true }
	appDeps.RunExtSetupInteractive = func(context.Context, string, []string) error {
		return errors.New("user cancelled setup")
	}
	appDeps.SyncRelay = func(_ context.Context, _, _ string) (relaySyncInfo, error) {
		return relaySyncInfo{DownloadBaseURL: srv.URL + "/releases/prod"}, nil
	}

	var extStarts, extStops atomic.Int32
	readyCh := make(chan struct{}, 1)
	dCtx, dCancel := context.WithCancel(context.Background())
	defer dCancel()
	dDone := make(chan int, 1)
	go func() {
		dDone <- runUnifiedDaemon(dCtx, daemonSupervisorConfig{
			Mode:        daemonModeUnified,
			NoPanel:     true,
			SkipLogFile: true,
			OnReady: func(string, string) {
				readyCh <- struct{}{}
			},
			Deps: daemonDeps{
				FetchRoomInfo: func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil },
				RunNode: func(ctx context.Context, _ node.Config) error {
					<-ctx.Done()
					return nil
				},
				ExtStart: func(_ context.Context, _, _ string, _ []string, _, _ io.Writer, _ time.Duration) (extProcess, error) {
					extStarts.Add(1)
					return newFakeExtProc(func() { extStops.Add(1) }), nil
				},
			},
		}, io.Discard)
	}()
	<-readyCh
	waitUntil(t, 2*time.Second, "initial widget start", func() bool { return extStarts.Load() == 1 })

	var out, errb strings.Builder
	code := run([]string{"extension", "install", "widget"}, &out, &errb)
	if code != exitErr {
		t.Fatalf("ext install with failing setup = %d, want %d", code, exitErr)
	}
	waitUntil(t, 2*time.Second, "widget restarted after setup failure", func() bool {
		return extStops.Load() == 1 && extStarts.Load() == 2
	})

	dCancel()
	<-dDone
}

func TestExtSupportsSetupTightMatching(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	withSetup := filepath.Join(dir, "tunn-app")
	if err := os.WriteFile(withSetup, []byte("#!/bin/sh\necho \"usage:\"\necho \"  tunn-app setup [--shell <cmd>]   configure muxer\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	withoutSetup := filepath.Join(dir, "tunn-other")
	if err := os.WriteFile(withoutSetup, []byte("#!/bin/sh\necho \"usage:\"\necho \"  tunn-other [--foo]   configure initial setup options\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	if !extSupportsSetup(context.Background(), withSetup) {
		t.Error("extSupportsSetup(withSetup) = false, want true")
	}
	if extSupportsSetup(context.Background(), withoutSetup) {
		t.Error("extSupportsSetup(withoutSetup) = true, want false (flag description mentioning setup must not match)")
	}
}
